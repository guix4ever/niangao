//go:build windows

package ipc

import (
	"context"

	"github.com/guix4ever/niangao/internal/windriver"
)

// SpawnAndConnect starts the in-process zero-dependency Windows native driver over an in-memory net.Pipe().
func SpawnAndConnect(ctx context.Context, opts LaunchOptions) (*Client, error) {
	conn, stopFn, err := windriver.StartInProcess(windriver.Options{
		Headless:        opts.Headless,
		SyntheticFrames: opts.SyntheticFrames,
		DryRun:          opts.DryRun,
	})
	if err != nil {
		return nil, err
	}
	return newConnectedClient(conn, "", nil, stopFn)
}
