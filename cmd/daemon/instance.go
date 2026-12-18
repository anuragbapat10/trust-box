package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	pb "github.com/anuragbapat10/trust-box.git/internal/gen/trustbox/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type runningInstance struct {
	cmd        *exec.Cmd
	logFile    *os.File
	socketPath string
	exited     chan struct{}
}

type InstanceServer struct {
	logger *slog.Logger
	mu     sync.Mutex
	procs  map[string]runningInstance
}

func NewInstanceServer(logger *slog.Logger) *InstanceServer {
	return &InstanceServer{
		logger: logger,
		procs:  make(map[string]runningInstance),
	}
}

func socketPath(id string) string {
	return fmt.Sprintf("/tmp/firecracker-%s.socket", id)
}

// newFirecrackerCmd builds the Firecracker process command. It is a
// package-level variable so tests can substitute a fake Firecracker.
var newFirecrackerCmd = func(sockPath string) *exec.Cmd {
	return exec.Command("/usr/local/bin/firecracker", "--api-sock", sockPath)
}

// teardownGracePeriod is how long teardown waits after SIGTERM before
// escalating to SIGKILL. A package-level variable so tests can shorten it.
var teardownGracePeriod = 5 * time.Second

func (s *InstanceServer) startup(ctx context.Context, id string) (*pb.NodeInstance, error) {
	if id == "" {
		return nil, fmt.Errorf("instance id cannot be empty")
	}

	// Define socket path
	socketPath := socketPath(id)
	_ = os.Remove(socketPath)

	bootStart := time.Now()

	// Setup Firecracker Process
	cmd := newFirecrackerCmd(socketPath)
	cmd.Stdin = os.Stdin

	// Define log file
	logPath := fmt.Sprintf("/tmp/trust-box/firecracker-%s.log", id)
	_ = os.MkdirAll(filepath.Dir(logPath), 0o755)
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, fmt.Errorf("failed to open firecracker log: %w", err)
	}
	cmd.Stdout = logFile
	cmd.Stderr = logFile

	// Define exited channel
	exited := make(chan struct{})

	fail := func() {
		_ = cmd.Process.Kill()
	}

	s.mu.Lock()
	s.procs[id] = runningInstance{
		cmd:        cmd,
		logFile:    logFile,
		socketPath: socketPath,
		exited:     exited,
	}
	s.mu.Unlock()

	// 1. Spawn Firecracker Process
	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		close(exited)
		s.mu.Lock()
		delete(s.procs, id)
		s.mu.Unlock()
		return nil, fmt.Errorf("failed to start firecracker: %w", err)
	}

	// Reap and cleanup unexpectedly exited vm process
	go func(id string, sockPath string, logFile *os.File) {
		ctx := context.WithoutCancel(ctx)
		if err := cmd.Wait(); err != nil {
			s.logger.ErrorContext(ctx, "Firecracker process exited with error", slog.String("id", id), slog.String("error", err.Error()))
		}

		// Cleanup logic
		_ = os.Remove(sockPath)
		_ = logFile.Close()
		close(exited)

		s.mu.Lock()
		if _, ok := s.procs[id]; ok {
			delete(s.procs, id)
			s.mu.Unlock()
			s.logger.InfoContext(ctx, "Firecracker process exited unexpectedly", slog.String("id", id))
		} else {
			s.mu.Unlock()
			s.logger.InfoContext(ctx, "Firecracker process was torn down", slog.String("id", id))
		}
	}(id, socketPath, logFile)

	// Wait for the Unix socket to appear
	socketReady := false
	for range 30 {
		if _, err := os.Stat(socketPath); err == nil {
			socketReady = true
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !socketReady {
		fail()
		return nil, fmt.Errorf("firecracker socket %s did not appear in time", socketPath)
	}

	// Configure HTTP client to talk over Unix socket
	httpClient := &http.Client{
		Transport: &http.Transport{
			DialContext: func(_ context.Context, _, _ string) (net.Conn, error) {
				return net.Dial("unix", socketPath)
			},
		},
	}

	base := "http://localhost"

	// 2. Configure Machine
	s.logger.InfoContext(ctx, "configuring machine", slog.String("id", id))
	if err := putJSON(httpClient, base+"/machine-config", map[string]any{
		"vcpu_count":   1,
		"mem_size_mib": 256,
	}); err != nil {
		fail()
		return nil, fmt.Errorf("failed to configure machine: %w", err)
	}

	// 3. Configure Boot Source (kernel)
	imgwd := "/var/lib/firecracker/images/"
	s.logger.InfoContext(ctx, "configuring boot source", slog.String("id", id))
	if err := putJSON(httpClient, base+"/boot-source", map[string]any{
		"kernel_image_path": filepath.Join(imgwd, "vmlinux"),
		"boot_args":         "console=ttyS0 reboot=k panic=1 pci=off",
	}); err != nil {
		fail()
		return nil, fmt.Errorf("failed to configure boot source: %w", err)
	}

	// 4. Configure Root Filesystem Drive
	s.logger.InfoContext(ctx, "configuring rootfs", slog.String("id", id))
	if err := putJSON(httpClient, base+"/drives/rootfs", map[string]any{
		"drive_id":       "rootfs",
		"path_on_host":   filepath.Join(imgwd, "rootfs.ext4"),
		"is_root_device": true,
		"is_read_only":   false,
	}); err != nil {
		fail()
		return nil, fmt.Errorf("failed to configure rootfs: %w", err)
	}

	// 5. Start Instance
	s.logger.InfoContext(ctx, "starting microVM instance", slog.String("id", id))
	if err := putJSON(httpClient, base+"/actions", map[string]string{
		"action_type": "InstanceStart",
	}); err != nil {
		fail()
		return nil, fmt.Errorf("failed to start instance: %w", err)
	}

	s.logger.InfoContext(ctx, "microVM successfully booted", slog.String("id", id), slog.Duration("cold_boot", time.Since(bootStart)))

	return &pb.NodeInstance{
		Id:         id,
		State:      pb.NodeState_RUNNING,
		CreateTime: timestamppb.Now(),
	}, nil
}

func (s *InstanceServer) teardown(ctx context.Context, id string) error {
	if id == "" {
		return fmt.Errorf("instance id cannot be empty")
	}

	s.mu.Lock()
	if ri, ok := s.procs[id]; ok {
		delete(s.procs, id)
		s.mu.Unlock()

		if ri.cmd != nil && ri.cmd.Process != nil {
			_ = ri.cmd.Process.Signal(syscall.SIGTERM)

			select {
			case <-ri.exited:
				s.logger.InfoContext(ctx, "firecracker exited after SIGTERM", slog.String("id", id))
			case <-time.After(teardownGracePeriod):
				s.logger.WarnContext(ctx, "firecracker did not exit after SIGTERM; killing", slog.String("id", id))
				_ = ri.cmd.Process.Kill()
				<-ri.exited
				s.logger.InfoContext(ctx, "firecracker exited after SIGKILL", slog.String("id", id))
			}
		}

	} else {
		s.mu.Unlock()
		s.logger.InfoContext(ctx, "instance not running; checking for stale socket", slog.String("id", id))
		sockPath := socketPath(id)
		if err := os.Remove(sockPath); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("failed to remove socket %s: %w", sockPath, err)
		}

	}

	s.logger.InfoContext(ctx, "microVM torn down", slog.String("id", id))
	return nil
}

func putJSON(client *http.Client, url string, payload any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}

	req, err := http.NewRequest(http.MethodPut, url, bytes.NewReader(data))
	if err != nil {
		return err
	}

	// Firecracker expects application/json
	req.Header.Set("Content-Type", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("HTTP request failed to %s: %w", url, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusOK {
		return fmt.Errorf("API returned status %d for %s", resp.StatusCode, url)
	}

	return nil
}
