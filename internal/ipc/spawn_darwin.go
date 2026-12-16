//go:build !windows

package ipc

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"time"
)

// SpawnAndConnect starts the Swift niangao-driver daemon (if DriverBinaryPath is non-empty) and connects over UDS.
func SpawnAndConnect(ctx context.Context, opts LaunchOptions) (*Client, error) {
	if opts.SocketPath == "" {
		opts.SocketPath = fmt.Sprintf("/tmp/niangao-driver-%d.sock", os.Getpid())
	}

	var cmd *exec.Cmd
	if opts.DriverBinaryPath != "" {
		_ = os.Remove(opts.SocketPath)
		args := []string{"--socket", opts.SocketPath}
		if opts.Headless {
			args = append(args, "--headless")
		}
		if opts.SyntheticFrames {
			args = append(args, "--synthetic-frames")
		}
		if opts.DryRun {
			args = append(args, "--dry-run")
		}
		cmd = exec.Command(opts.DriverBinaryPath, args...)
		cmd.Stderr = os.Stderr
		if err := cmd.Start(); err != nil {
			return nil, fmt.Errorf("failed to start swift driver %q: %w", opts.DriverBinaryPath, err)
		}
	}

	deadline := time.Now().Add(4 * time.Second)
	var conn net.Conn
	var dialErr error
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			if cmd != nil && cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
			return nil, ctx.Err()
		default:
		}
		conn, dialErr = net.DialTimeout("unix", opts.SocketPath, 300*time.Millisecond)
		if dialErr == nil {
			break
		}
		time.Sleep(40 * time.Millisecond)
	}
	if conn == nil {
		if cmd != nil && cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		return nil, fmt.Errorf("failed to connect to driver UDS %s: %w", opts.SocketPath, dialErr)
	}

	return newConnectedClient(conn, opts.SocketPath, cmd, nil)
}
