package ipc

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"time"

	"github.com/guix4ever/niangao/internal/protocol"
)

// Client manages the NDJSON stream connection to the native OS driver
// (Unix Domain Socket to Swift driver on macOS; in-process net.Pipe() to Win32 driver on Windows).
type Client struct {
	socketPath string
	conn       net.Conn
	subproc    *exec.Cmd
	onClose    func()

	writeMu sync.Mutex
	reqSeq  atomic.Uint64

	pendingMu sync.Mutex
	pending   map[string]chan protocol.DriverEvent

	helloMu    sync.RWMutex
	hello      protocol.DriverEvent
	lastFrameW int
	lastFrameH int

	// Frames holds a 1-slot ring buffer (drop-oldest) so streaming never accumulates stale video lag.
	Frames         chan protocol.DriverEvent
	Audio          chan protocol.DriverEvent
	Preempted      chan protocol.DriverEvent
	UserGoals      chan string
	ConfirmReplies chan protocol.DriverEvent
	DriverErrs     chan string

	closed atomic.Bool
}

type LaunchOptions struct {
	DriverBinaryPath string
	SocketPath       string
	Headless         bool
	SyntheticFrames  bool
	DryRun           bool
}

func newConnectedClient(conn net.Conn, socketPath string, subproc *exec.Cmd, onClose func()) (*Client, error) {
	c := &Client{
		socketPath:     socketPath,
		conn:           conn,
		subproc:        subproc,
		onClose:        onClose,
		pending:        make(map[string]chan protocol.DriverEvent),
		Frames:         make(chan protocol.DriverEvent, 1),
		Audio:          make(chan protocol.DriverEvent, 16),
		Preempted:      make(chan protocol.DriverEvent, 8),
		UserGoals:      make(chan string, 8),
		ConfirmReplies: make(chan protocol.DriverEvent, 8),
		DriverErrs:     make(chan string, 8),
	}

	helloReady := make(chan struct{})
	go c.readLoop(helloReady)

	select {
	case <-helloReady:
	case <-time.After(2 * time.Second):
	}
	return c, nil
}

func (c *Client) HelloSnapshot() protocol.DriverEvent {
	c.helloMu.RLock()
	defer c.helloMu.RUnlock()
	return c.hello
}

func (c *Client) LatestFrameDimensions() (frameW, frameH int) {
	c.helloMu.RLock()
	defer c.helloMu.RUnlock()
	return c.lastFrameW, c.lastFrameH
}

func (c *Client) ScreenGeometry() (width, height int, scale float64, perms *protocol.PermissionStatus) {
	c.helloMu.RLock()
	defer c.helloMu.RUnlock()
	w, h := c.hello.ScreenW, c.hello.ScreenH
	if w <= 0 {
		w = 1440
	}
	if h <= 0 {
		h = 900
	}
	sc := c.hello.ScaleFactor
	if sc <= 0 {
		sc = 1.0
	}
	return w, h, sc, c.hello.Permissions
}

func (c *Client) readLoop(helloReady chan struct{}) {
	var helloOnce sync.Once
	reader := bufio.NewReaderSize(c.conn, 4*1024*1024) // 4MB buffer for base64 JPEG frames

	for {
		line, err := reader.ReadBytes('\n')
		if err != nil {
			if !c.closed.Load() && !errors.Is(err, io.EOF) {
				select {
				case c.DriverErrs <- fmt.Sprintf("driver IPC read error: %v", err):
				default:
				}
			}
			return
		}
		if len(line) <= 1 {
			continue
		}

		var ev protocol.DriverEvent
		if err := json.Unmarshal(line, &ev); err != nil {
			continue
		}

		switch ev.Type {
		case "hello":
			c.helloMu.Lock()
			c.hello = ev
			c.helloMu.Unlock()
			helloOnce.Do(func() { close(helloReady) })

		case "frame":
			if ev.FrameW > 0 && ev.FrameH > 0 {
				c.helloMu.Lock()
				c.lastFrameW = ev.FrameW
				c.lastFrameH = ev.FrameH
				c.helloMu.Unlock()
			}
			// Drop-oldest 1-slot buffer: always keep the freshest screen frame!
			select {
			case c.Frames <- ev:
			default:
				select {
				case <-c.Frames:
				default:
				}
				select {
				case c.Frames <- ev:
				default:
				}
			}

		case "audio_chunk":
			select {
			case c.Audio <- ev:
			default:
			}

		case "preempted":
			select {
			case c.Preempted <- ev:
			default:
			}

		case "user_goal":
			if ev.Text != "" {
				select {
				case c.UserGoals <- ev.Text:
				default:
				}
			}

		case "confirm_reply":
			select {
			case c.ConfirmReplies <- ev:
			default:
			}

		case "action_result", "pong":
			if ev.PrivacyScope != "" {
				c.helloMu.Lock()
				if ev.PrivacyScope == "none" {
					c.hello.PrivacyScope = ""
				} else {
					c.hello.PrivacyScope = ev.PrivacyScope
				}
				c.helloMu.Unlock()
			}
			if ev.ReqID != "" {
				c.pendingMu.Lock()
				ch, ok := c.pending[ev.ReqID]
				if ok {
					delete(c.pending, ev.ReqID)
				}
				c.pendingMu.Unlock()
				if ok {
					ch <- ev
				}
			}

		case "error":
			select {
			case c.DriverErrs <- ev.Error:
			default:
			}
		}
	}
}

func (c *Client) Call(ctx context.Context, cmd protocol.DriverCommand) (protocol.DriverEvent, error) {
	reqID := fmt.Sprintf("req-%d", c.reqSeq.Add(1))
	cmd.ReqID = reqID

	respCh := make(chan protocol.DriverEvent, 1)
	c.pendingMu.Lock()
	c.pending[reqID] = respCh
	c.pendingMu.Unlock()

	defer func() {
		c.pendingMu.Lock()
		delete(c.pending, reqID)
		c.pendingMu.Unlock()
	}()

	payload, err := json.Marshal(cmd)
	if err != nil {
		return protocol.DriverEvent{}, err
	}
	payload = append(payload, '\n')

	c.writeMu.Lock()
	_, err = c.conn.Write(payload)
	c.writeMu.Unlock()
	if err != nil {
		return protocol.DriverEvent{}, err
	}

	select {
	case ev := <-respCh:
		if ev.OK != nil && !*ev.OK {
			return ev, fmt.Errorf("driver error: %s", ev.Error)
		}
		return ev, nil
	case <-ctx.Done():
		return protocol.DriverEvent{}, ctx.Err()
	}
}

func (c *Client) Configure(ctx context.Context, cfg protocol.DriverConfigSpec) error {
	_, err := c.Call(ctx, protocol.DriverCommand{
		Cmd:    "configure",
		Config: &cfg,
	})
	return err
}

func (c *Client) ListWindows(ctx context.Context) ([]protocol.WindowInfo, error) {
	ev, err := c.Call(ctx, protocol.DriverCommand{Cmd: "list_windows"})
	if err != nil {
		return nil, err
	}
	return ev.Windows, nil
}

func (c *Client) EmergencyStop(ctx context.Context) error {
	_, err := c.Call(ctx, protocol.DriverCommand{Cmd: "emergency_stop"})
	return err
}

func (c *Client) Annotate(ctx context.Context, anns []protocol.AnnotationSpec) error {
	_, err := c.Call(ctx, protocol.DriverCommand{
		Cmd:         "annotate",
		Annotations: anns,
	})
	return err
}

func (c *Client) ClearAnnotations(ctx context.Context) error {
	_, err := c.Call(ctx, protocol.DriverCommand{Cmd: "clear_annotations"})
	return err
}

func (c *Client) UpdateHUD(ctx context.Context, text, state string) error {
	_, err := c.Call(ctx, protocol.DriverCommand{
		Cmd:      "status_hud",
		HUDText:  text,
		HUDState: state,
	})
	return err
}

func (c *Client) ResumeControl(ctx context.Context) error {
	_, err := c.Call(ctx, protocol.DriverCommand{Cmd: "resume_control"})
	return err
}

func (c *Client) ExecuteAction(ctx context.Context, act protocol.GUIActionSpec) (protocol.DriverEvent, error) {
	return c.Call(ctx, protocol.DriverCommand{
		Cmd:    "execute",
		Action: &act,
	})
}

func (c *Client) MoveVirtualCursor(ctx context.Context, vc protocol.VirtualCursorSpec) (protocol.DriverEvent, error) {
	return c.Call(ctx, protocol.DriverCommand{
		Cmd:           "virtual_cursor",
		VirtualCursor: &vc,
	})
}

func (c *Client) ProbeAXAtPoint(ctx context.Context, x, y float64) (*protocol.AXHitInfo, error) {
	ev, err := c.Call(ctx, protocol.DriverCommand{
		Cmd: "ax_probe",
		Action: &protocol.GUIActionSpec{
			Kind:       "move",
			X:          &x,
			Y:          &y,
			CoordSpace: "logical",
		},
	})
	if err != nil {
		return nil, err
	}
	return ev.AXHit, nil
}

func (c *Client) CropROI(ctx context.Context, req protocol.ROICropRequest) (*protocol.ROICropResult, error) {
	ev, err := c.Call(ctx, protocol.DriverCommand{
		Cmd: "crop_roi",
		ROI: &req,
	})
	if err != nil {
		return nil, err
	}
	return ev.ROICrop, nil
}

func (c *Client) PromptConfirm(ctx context.Context, spec protocol.ConfirmPromptSpec) error {
	_, err := c.Call(ctx, protocol.DriverCommand{
		Cmd:           "prompt_confirm",
		ConfirmPrompt: &spec,
	})
	return err
}

func (c *Client) CancelConfirm(ctx context.Context) error {
	_, err := c.Call(ctx, protocol.DriverCommand{Cmd: "cancel_confirm"})
	return err
}

func (c *Client) ToggleLauncher(ctx context.Context) error {
	_, err := c.Call(ctx, protocol.DriverCommand{Cmd: "toggle_launcher"})
	return err
}

func (c *Client) ListElements(ctx context.Context) ([]protocol.IndexedUIElement, error) {
	ev, err := c.Call(ctx, protocol.DriverCommand{Cmd: "list_elements"})
	if err != nil {
		return nil, err
	}
	return ev.UIElements, nil
}

func (c *Client) LocateTextOCR(ctx context.Context, query string) ([]protocol.OCRTextMatch, error) {
	ev, err := c.Call(ctx, protocol.DriverCommand{
		Cmd:      "ocr_locate",
		OCRQuery: query,
	})
	if err != nil {
		return nil, err
	}
	return ev.OCRMatches, nil
}

func (c *Client) Close() error {
	if !c.closed.CompareAndSwap(false, true) {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	_, _ = c.Call(ctx, protocol.DriverCommand{Cmd: "shutdown"})
	cancel()

	err := c.conn.Close()
	if c.onClose != nil {
		c.onClose()
	}
	if c.subproc != nil && c.subproc.Process != nil {
		done := make(chan struct{})
		go func() {
			_ = c.subproc.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(600 * time.Millisecond):
			_ = c.subproc.Process.Kill()
		}
	}
	if c.socketPath != "" {
		_ = os.Remove(c.socketPath)
	}
	return err
}
