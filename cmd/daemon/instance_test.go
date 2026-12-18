package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"testing"
	"time"

	"go.uber.org/goleak"
)

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// TestInstanceServer_Teardown_NoActiveVM_RemovesStaleSocket verifies that
// teardown on an unknown (never started, or already cleaned up) instance is
// idempotent and removes any stale socket file left on disk.
func TestInstanceServer_Teardown_NoActiveVM_RemovesStaleSocket(t *testing.T) {
	s := NewInstanceServer(discardLogger())

	id := "nonexistent-test-vm"
	sockPath := socketPath(id)

	if err := os.WriteFile(sockPath, []byte("stale"), 0o644); err != nil {
		t.Fatalf("create stale socket: %v", err)
	}
	defer os.Remove(sockPath)

	ctx := context.Background()
	if err := s.teardown(ctx, id); err != nil {
		t.Fatalf("teardown failed: %v", err)
	}
	if _, err := os.Stat(sockPath); !os.IsNotExist(err) {
		t.Errorf("expected stale socket %s to be removed, got stat err %v", sockPath, err)
	}

	// Idempotent: a second teardown with no socket present also succeeds.
	if err := s.teardown(ctx, id); err != nil {
		t.Fatalf("second teardown failed: %v", err)
	}
}

// --- Fake Firecracker process -------------------------------------------

const fakeFirecrackerEnv = "TRUSTBOX_FAKE_FIRECRACKER_HELPER"

// fakeIgnoreSIGTERMEnv, when set in the helper process, makes the fake
// Firecracker ignore SIGTERM so teardown's SIGKILL fallback is exercised.
const fakeIgnoreSIGTERMEnv = "TRUSTBOX_FAKE_FIRECRACKER_IGNORE_SIGTERM"

// TestHelperFirecrackerProcess is not a real test: when the test binary is
// re-executed as a child process (see fakeFirecrackerCmd), it impersonates
// Firecracker by binding the --api-sock unix socket and answering the
// configure PUTs with 204 No Content, then blocks until killed.
func TestHelperFirecrackerProcess(t *testing.T) {
	if os.Getenv(fakeFirecrackerEnv) != "1" {
		return
	}
	if os.Getenv(fakeIgnoreSIGTERMEnv) == "1" {
		signal.Ignore(syscall.SIGTERM)
	}

	var sockPath string
	args := os.Args
	for i, arg := range args {
		if arg == "--api-sock" && i+1 < len(args) {
			sockPath = args[i+1]
		}
	}
	if sockPath == "" {
		os.Exit(2)
	}

	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		os.Exit(2)
	}
	defer ln.Close()

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusNoContent)
	})
	if err := http.Serve(ln, handler); err != nil {
		os.Exit(1)
	}
}

func fakeFirecrackerCmd(sockPath string) *exec.Cmd {
	return fakeFirecrackerCmdVariant(sockPath, false)
}

func fakeFirecrackerCmdIgnoringSIGTERM(sockPath string) *exec.Cmd {
	return fakeFirecrackerCmdVariant(sockPath, true)
}

func fakeFirecrackerCmdVariant(sockPath string, ignoreSIGTERM bool) *exec.Cmd {
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperFirecrackerProcess$", "--", "--api-sock", sockPath)
	cmd.Env = append(os.Environ(), fakeFirecrackerEnv+"=1")
	if ignoreSIGTERM {
		cmd.Env = append(cmd.Env, fakeIgnoreSIGTERMEnv+"=1")
	}
	return cmd
}

func installFakeFirecracker(t *testing.T) {
	t.Helper()
	orig := newFirecrackerCmd
	newFirecrackerCmd = fakeFirecrackerCmd
	t.Cleanup(func() { newFirecrackerCmd = orig })
}

func installFakeFirecrackerIgnoringSIGTERM(t *testing.T) {
	t.Helper()
	orig := newFirecrackerCmd
	newFirecrackerCmd = fakeFirecrackerCmdIgnoringSIGTERM
	t.Cleanup(func() { newFirecrackerCmd = orig })
}

// --- Polling / capture helpers ------------------------------------------

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

type capturedInstance struct {
	pid int
}

// captureInstance snapshots the child's PID before the test kills it, so
// cleanup (including zombie reaping) can be verified after the procs entry
// is gone. The log file itself is deliberately not captured: reading its
// state would race the reaper goroutine's Close.
func captureInstance(t *testing.T, s *InstanceServer, id string) capturedInstance {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	ri, ok := s.procs[id]
	if !ok {
		t.Fatalf("instance %q not registered in procs after startup", id)
	}
	return capturedInstance{pid: ri.cmd.Process.Pid}
}

// assertCleanedUp polls until every trace of the instance is gone: procs
// entry, socket file, and child process (no zombie). Log FD closure is
// verified separately by comparing /proc/self/fd counts against a baseline
// (assertFDsBackToBaseline), since the reaper owns the log file handle.
func assertCleanedUp(t *testing.T, s *InstanceServer, id string, cap capturedInstance) {
	t.Helper()
	waitFor(t, "procs entry removed", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		_, ok := s.procs[id]
		return !ok
	})
	waitFor(t, "socket file removed", func() bool {
		_, err := os.Stat(socketPath(id))
		return os.IsNotExist(err)
	})
	waitFor(t, "child process gone (no zombie)", func() bool {
		_, err := os.Stat(fmt.Sprintf("/proc/%d", cap.pid))
		return os.IsNotExist(err)
	})
}

// assertFDsBackToBaseline polls until the process-wide open FD count
// returns to the baseline captured before the instance was started.
func assertFDsBackToBaseline(t *testing.T, baseline int) {
	t.Helper()
	waitFor(t, "open FD count to return to baseline", func() bool {
		return countOpenFDs(t) <= baseline
	})
}

func countOpenFDs(t *testing.T) int {
	t.Helper()
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatalf("read /proc/self/fd: %v", err)
	}
	return len(entries)
}

// cleanupInstanceFiles registers best-effort cleanup for a started instance:
// kill any surviving child and remove its socket/log files.
func cleanupInstanceFiles(t *testing.T, s *InstanceServer, id string) {
	t.Helper()
	t.Cleanup(func() {
		s.mu.Lock()
		ri, ok := s.procs[id]
		s.mu.Unlock()
		if ok && ri.cmd != nil && ri.cmd.Process != nil {
			_ = ri.cmd.Process.Kill()
			_ = s.teardown(context.Background(), id)
		}
		_ = os.Remove(socketPath(id))
		_ = os.Remove(fmt.Sprintf("/tmp/trust-box/firecracker-%s.log", id))
	})
}

func startFakeInstance(t *testing.T, s *InstanceServer, id string) capturedInstance {
	t.Helper()
	cleanupInstanceFiles(t, s, id)
	if _, err := s.startup(context.Background(), id); err != nil {
		t.Fatalf("startup failed: %v", err)
	}
	return captureInstance(t, s, id)
}

func kill9(t *testing.T, pid int) {
	t.Helper()
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatalf("kill -9 pid %d: %v", pid, err)
	}
}

// --- Component tests: daemon + fake Firecracker process ------------------

// TestInstanceServer_UnexpectedExit_CleansUp kills the Firecracker process
// externally (simulating OOM-kill/crash) and verifies the reaper goroutine
// reaps it and cleans up with no teardown RPC involved.
func TestInstanceServer_UnexpectedExit_CleansUp(t *testing.T) {
	defer goleak.VerifyNone(t)
	installFakeFirecracker(t)

	s := NewInstanceServer(discardLogger())
	id := "test-unexpected-exit"
	baselineFDs := countOpenFDs(t)
	cap := startFakeInstance(t, s, id)

	kill9(t, cap.pid)
	assertCleanedUp(t, s, id, cap)
	assertFDsBackToBaseline(t, baselineFDs)
}

// TestInstanceServer_Teardown_RunningInstance verifies voluntary teardown
// of a healthy instance (SIGTERM path) cleans up all resources.
func TestInstanceServer_Teardown_RunningInstance(t *testing.T) {
	defer goleak.VerifyNone(t)
	installFakeFirecracker(t)

	s := NewInstanceServer(discardLogger())
	id := "test-healthy-teardown"
	baselineFDs := countOpenFDs(t)
	cap := startFakeInstance(t, s, id)

	if err := s.teardown(context.Background(), id); err != nil {
		t.Fatalf("teardown failed: %v", err)
	}
	assertCleanedUp(t, s, id, cap)
	assertFDsBackToBaseline(t, baselineFDs)
}

// TestInstanceServer_Teardown_AfterUnexpectedExit verifies teardown invoked
// after an unexpected exit (instance already cleaned up by the reaper) is
// idempotent and succeeds.
func TestInstanceServer_Teardown_AfterUnexpectedExit(t *testing.T) {
	defer goleak.VerifyNone(t)
	installFakeFirecracker(t)

	s := NewInstanceServer(discardLogger())
	id := "test-after-unexpected-exit"
	baselineFDs := countOpenFDs(t)
	cap := startFakeInstance(t, s, id)

	kill9(t, cap.pid)
	assertCleanedUp(t, s, id, cap)
	assertFDsBackToBaseline(t, baselineFDs)

	if err := s.teardown(context.Background(), id); err != nil {
		t.Fatalf("teardown after unexpected exit failed: %v", err)
	}
}

// TestInstanceServer_RepeatedKillCycles_NoLeaks runs repeated
// create -> kill cycles and verifies no goroutines (goleak) or file
// descriptors accumulate across cycles.
func TestInstanceServer_RepeatedKillCycles_NoLeaks(t *testing.T) {
	defer goleak.VerifyNone(t)
	installFakeFirecracker(t)

	s := NewInstanceServer(discardLogger())
	id := "test-leak-cycles"
	baselineFDs := countOpenFDs(t)

	for range 3 {
		cap := startFakeInstance(t, s, id)
		kill9(t, cap.pid)
		assertCleanedUp(t, s, id, cap)
	}

	assertFDsBackToBaseline(t, baselineFDs)
}

// TestInstanceServer_Teardown_SIGTERMRefusing_EscalatesToSIGKILL verifies
// the teardown fallback: when the process ignores SIGTERM, teardown waits
// out the grace period, escalates to SIGKILL, and still cleans up fully.
// The fake ignores SIGTERM; real Firecracker honors it, so this branch is
// only reachable with a fake.
func TestInstanceServer_Teardown_SIGTERMRefusing_EscalatesToSIGKILL(t *testing.T) {
	defer goleak.VerifyNone(t)
	installFakeFirecrackerIgnoringSIGTERM(t)

	origGrace := teardownGracePeriod
	teardownGracePeriod = 200 * time.Millisecond
	t.Cleanup(func() { teardownGracePeriod = origGrace })

	s := NewInstanceServer(discardLogger())
	id := "test-sigterm-refusing"
	baselineFDs := countOpenFDs(t)
	cap := startFakeInstance(t, s, id)

	// The fake ignores SIGTERM, so teardown can only succeed by escalating
	// to SIGKILL after the grace period. Assert that escalation actually
	// waited (elapsed >= grace) without taking the production 5s.
	start := time.Now()
	if err := s.teardown(context.Background(), id); err != nil {
		t.Fatalf("teardown of SIGTERM-refusing instance failed: %v", err)
	}
	if elapsed := time.Since(start); elapsed < teardownGracePeriod {
		t.Errorf("teardown returned after %v, before grace period %v elapsed; SIGKILL fallback may not have engaged", elapsed, teardownGracePeriod)
	}

	assertCleanedUp(t, s, id, cap)
	assertFDsBackToBaseline(t, baselineFDs)
}
