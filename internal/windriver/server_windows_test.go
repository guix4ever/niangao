//go:build windows

package windriver

import (
	"bufio"
	"encoding/json"
	"runtime"
	"testing"
	"unsafe"

	"github.com/guix4ever/niangao/internal/protocol"
)

func TestWin32InputStructAlignmentAndInProcessServer(t *testing.T) {
	if runtime.GOARCH == "amd64" || runtime.GOARCH == "arm64" {
		if got := unsafe.Sizeof(winINPUT{}); got != 40 {
			t.Fatalf("expected 64-bit Win32 INPUT struct size 40 bytes, got %d", got)
		}
	}

	conn, stopFn, err := StartInProcess(Options{
		Headless:        true,
		SyntheticFrames: true,
		DryRun:          true,
	})
	if err != nil {
		t.Fatalf("StartInProcess: %v", err)
	}
	defer stopFn()

	rd := bufio.NewReader(conn)
	line, err := rd.ReadBytes('\n')
	if err != nil {
		t.Fatalf("read hello: %v", err)
	}
	var hello protocol.DriverEvent
	if err := json.Unmarshal(line, &hello); err != nil || hello.Platform != "windows" {
		t.Fatalf("unexpected hello: %s", string(line))
	}
}
