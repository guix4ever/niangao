//go:build windows

package windriver

import (
	"bufio"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/draw"
	"math"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/guix4ever/niangao/internal/imggrid"
	"github.com/guix4ever/niangao/internal/protocol"
)

type Options struct {
	Headless        bool
	SyntheticFrames bool
	DryRun          bool
}

type Server struct {
	conn      net.Conn
	opts      Options
	writeMu   sync.Mutex
	closed    atomic.Bool
	stopCh    chan struct{}

	cfgMu           sync.RWMutex
	fps             int
	diffThreshold   float64
	jpegQuality     int
	maxDimension    int
	heartbeat       time.Duration
	drawGrid        bool
	privacyApp      string
	privacyWindowID uint32

	frameMu   sync.Mutex
	latestRaw *image.RGBA
	diff      *imggrid.PatchDiffAnalyzer
	seq       uint64

	overlay  *winOverlay
	input    *winInputEngine
	elements *winElementIndexer
	ocr      *winMediaOCR
}

// StartInProcess launches the zero-dependency Windows native driver wired to an in-memory net.Pipe() connection.
func StartInProcess(opts Options) (net.Conn, func(), error) {
	enablePerMonitorDPIV2()
	clientConn, serverConn := net.Pipe()

	srv := &Server{
		conn:          serverConn,
		opts:          opts,
		stopCh:        make(chan struct{}),
		fps:           4,
		diffThreshold: 0.012,
		jpegQuality:   72,
		maxDimension:  1440,
		heartbeat:     3 * time.Second,
		diff:          imggrid.NewPatchDiffAnalyzer(),
		overlay:       newWinOverlay(opts.Headless),
		elements:      newWinElementIndexer(opts.SyntheticFrames),
		ocr:           &winMediaOCR{},
	}

	srv.input = newWinInputEngine(opts.DryRun, func(reason string, x, y float64, released bool) {
		srv.overlay.clearAnnotations()
		srv.overlay.hideVirtualCursor()
		rel := released
		srv.sendEvent(protocol.DriverEvent{
			Type:              "preempted",
			TimestampMs:       time.Now().UnixMilli(),
			Reason:            reason,
			CursorX:           x,
			CursorY:           y,
			ReleasedModifiers: &rel,
		})
	})
	if !opts.Headless {
		srv.input.startLowLevelHooks()
	}

	go srv.run()
	return clientConn, srv.Stop, nil
}

func (s *Server) Stop() {
	if !s.closed.CompareAndSwap(false, true) {
		return
	}
	close(s.stopCh)
	s.input.stopLowLevelHooks()
	s.overlay.close()
	s.ocr.close()
	_ = s.conn.Close()
}

func (s *Server) sendEvent(ev protocol.DriverEvent) {
	if s.closed.Load() {
		return
	}
	if ev.TimestampMs == 0 {
		ev.TimestampMs = time.Now().UnixMilli()
	}
	raw, err := json.Marshal(ev)
	if err != nil {
		return
	}
	raw = append(raw, '\n')
	s.writeMu.Lock()
	_, _ = s.conn.Write(raw)
	s.writeMu.Unlock()
}

func (s *Server) privacyScopeLabel() string {
	s.cfgMu.RLock()
	defer s.cfgMu.RUnlock()
	if s.privacyWindowID > 0 {
		return fmt.Sprintf("window:%d", s.privacyWindowID)
	}
	if s.privacyApp != "" {
		return "app:" + s.privacyApp
	}
	return "none"
}

func (s *Server) run() {
	geom := queryDisplayGeometry(s.opts.SyntheticFrames)
	s.sendEvent(protocol.DriverEvent{
		Type:         "hello",
		Platform:     "windows",
		OCRBackend:   "windows_media_ocr",
		PrivacyScope: s.privacyScopeLabel(),
		ScreenW:      geom.primaryW,
		ScreenH:      geom.primaryH,
		ScaleFactor:  geom.scale,
		Permissions: &protocol.PermissionStatus{
			ScreenRecording: true,
			Accessibility:   true,
		},
	})

	go s.captureLoop()

	reader := bufio.NewReaderSize(s.conn, 1024*1024)
	for {
		line, err := reader.ReadBytes('\n')
		if err != nil {
			s.Stop()
			return
		}
		if len(line) <= 1 {
			continue
		}
		var cmd protocol.DriverCommand
		if err := json.Unmarshal(line, &cmd); err != nil {
			continue
		}
		s.handleCommand(cmd)
	}
}

func (s *Server) captureLoop() {
	var lastEmitted time.Time
	tick := 0
	for {
		s.cfgMu.RLock()
		fps := s.fps
		s.cfgMu.RUnlock()
		if fps < 1 {
			fps = 4
		}
		interval := time.Duration(1000/fps) * time.Millisecond

		select {
		case <-s.stopCh:
			return
		default:
		}

		tick++
		phase := 1
		if tick > 1 {
			phase = tick / 4
		}
		img, err := capturePrimaryScreenRGBA(s.opts.SyntheticFrames, phase)
		if err != nil {
			s.sendEvent(protocol.DriverEvent{
				Type:  "error",
				Error: err.Error(),
			})
			time.Sleep(500 * time.Millisecond)
			continue
		}

		geom := queryDisplayGeometry(s.opts.SyntheticFrames)
		s.cfgMu.RLock()
		pApp := s.privacyApp
		pWin := s.privacyWindowID
		diffThresh := s.diffThreshold
		hb := s.heartbeat
		maxDim := s.maxDimension
		qual := s.jpegQuality
		drawGrid := s.drawGrid
		s.cfgMu.RUnlock()

		if allowed, active := matchingAllowedWindowRects(pApp, pWin, s.opts.SyntheticFrames); active {
			imggrid.ApplyPrivacyMask(img, geom.primaryW, geom.primaryH, allowed)
		}

		s.frameMu.Lock()
		s.latestRaw = img
		ratio, dirty := s.diff.Analyze(img)
		seq := s.seq
		s.frameMu.Unlock()

		now := time.Now()
		if ratio >= diffThresh || now.Sub(lastEmitted) >= hb || seq == 0 {
			scaled := imggrid.DownscaleRGBA(cloneRGBA(img), maxDim)
			if drawGrid {
				var curNX, curNY *float64
				if vc := s.overlay.latestCursorSnapshot(); vc != nil && vc.Visible != nil && *vc.Visible {
					nx := (vc.X / math.Max(1.0, float64(geom.primaryW))) * 1000.0
					ny := (vc.Y / math.Max(1.0, float64(geom.primaryH))) * 1000.0
					curNX, curNY = &nx, &ny
				}
				imggrid.DrawCalibrationRulerGrid(scaled, curNX, curNY)
			}
			if jpegBytes, err := imggrid.EncodeJPEG(scaled, qual); err == nil {
				s.frameMu.Lock()
				s.seq++
				curSeq := s.seq
				s.frameMu.Unlock()
				lastEmitted = now

				elems := s.elements.snapshotElements(geom, false)
				outB := scaled.Bounds()
				if len(dirty) > 32 {
					dirty = dirty[:32]
				}
				s.sendEvent(protocol.DriverEvent{
					Type:         "frame",
					Seq:          curSeq,
					FrameW:       outB.Dx(),
					FrameH:       outB.Dy(),
					ChangedRatio: math.Round(ratio*10000) / 10000,
					DirtyRects:   dirty,
					JPEGBase64:   base64.StdEncoding.EncodeToString(jpegBytes),
					UIElements:   elems,
				})
			}
		}

		select {
		case <-s.stopCh:
			return
		case <-time.After(interval):
		}
	}
}

func (s *Server) snapshotLatestImage(geom displayGeometry) *image.RGBA {
	s.frameMu.Lock()
	raw := s.latestRaw
	s.frameMu.Unlock()
	if raw != nil {
		return cloneRGBA(raw)
	}
	img, _ := capturePrimaryScreenRGBA(s.opts.SyntheticFrames, 1)
	s.cfgMu.RLock()
	pApp, pWin := s.privacyApp, s.privacyWindowID
	s.cfgMu.RUnlock()
	if img != nil {
		if allowed, active := matchingAllowedWindowRects(pApp, pWin, s.opts.SyntheticFrames); active {
			imggrid.ApplyPrivacyMask(img, geom.primaryW, geom.primaryH, allowed)
		}
	}
	return img
}

func (s *Server) handleCommand(cmd protocol.DriverCommand) {
	geom := queryDisplayGeometry(s.opts.SyntheticFrames)

	switch cmd.Cmd {
	case "ping":
		t := true
		s.sendEvent(protocol.DriverEvent{
			Type:  "pong",
			ReqID: cmd.ReqID,
			OK:    &t,
		})

	case "configure":
		if cfg := cmd.Config; cfg != nil {
			if cfg.DryRun != nil {
				s.input.setDryRun(*cfg.DryRun)
			}
			s.cfgMu.Lock()
			if cfg.FPS != nil && *cfg.FPS >= 1 && *cfg.FPS <= 30 {
				s.fps = *cfg.FPS
			}
			if cfg.DiffThreshold != nil && *cfg.DiffThreshold >= 0 && *cfg.DiffThreshold <= 1 {
				s.diffThreshold = *cfg.DiffThreshold
			}
			if cfg.JPEGQuality != nil && *cfg.JPEGQuality >= 0.1 && *cfg.JPEGQuality <= 1.0 {
				s.jpegQuality = int(math.Round(*cfg.JPEGQuality * 100))
			}
			if cfg.MaxDimension != nil && *cfg.MaxDimension >= 480 && *cfg.MaxDimension <= 3840 {
				s.maxDimension = *cfg.MaxDimension
			}
			if cfg.HeartbeatMs != nil && *cfg.HeartbeatMs >= 250 {
				s.heartbeat = time.Duration(*cfg.HeartbeatMs) * time.Millisecond
			}
			if cfg.DrawGrid != nil {
				s.drawGrid = *cfg.DrawGrid
			}
			if cfg.ClearPrivacy != nil && *cfg.ClearPrivacy {
				s.privacyApp = ""
				s.privacyWindowID = 0
				s.elements.setTargetAppFilter("")
			} else {
				if cfg.PrivacyApp != nil {
					s.privacyApp = strings.TrimSpace(*cfg.PrivacyApp)
					s.elements.setTargetAppFilter(s.privacyApp)
				}
				if cfg.PrivacyWindowID != nil {
					s.privacyWindowID = *cfg.PrivacyWindowID
				}
			}
			s.cfgMu.Unlock()

			s.frameMu.Lock()
			s.diff.Reset()
			s.seq = 0
			s.frameMu.Unlock()
		}
		s.ack(cmd.ReqID, true, "", 0, func(ev *protocol.DriverEvent) {
			ev.PrivacyScope = s.privacyScopeLabel()
		})

	case "list_windows":
		t0 := time.Now()
		wins := listVisibleWindowsWin32(s.opts.SyntheticFrames)
		ms := float64(time.Since(t0).Microseconds()) / 1000.0
		s.ack(cmd.ReqID, true, "", ms, func(ev *protocol.DriverEvent) {
			ev.Windows = wins
			ev.PrivacyScope = s.privacyScopeLabel()
		})

	case "list_elements":
		t0 := time.Now()
		elems := s.elements.snapshotElements(geom, true)
		ms := float64(time.Since(t0).Microseconds()) / 1000.0
		s.ack(cmd.ReqID, true, "", ms, func(ev *protocol.DriverEvent) {
			ev.UIElements = elems
		})

	case "ocr_locate":
		t0 := time.Now()
		img := s.snapshotLatestImage(geom)
		matches, err := s.ocr.recognize(img, geom.primaryW, geom.primaryH, cmd.OCRQuery, s.opts.SyntheticFrames)
		ms := float64(time.Since(t0).Microseconds()) / 1000.0
		if err != nil {
			s.ack(cmd.ReqID, false, err.Error(), ms, nil)
			return
		}
		s.ack(cmd.ReqID, true, "", ms, func(ev *protocol.DriverEvent) {
			ev.OCRMatches = matches
		})

	case "crop_roi":
		if cmd.ROI == nil {
			s.ack(cmd.ReqID, false, "missing roi payload", 0, nil)
			return
		}
		t0 := time.Now()
		img := s.snapshotLatestImage(geom)
		if img == nil {
			s.ack(cmd.ReqID, false, "no screen frame available for ROI crop", 0, nil)
			return
		}
		reqW := 360.0
		reqH := 240.0
		if cmd.ROI.W != nil && *cmd.ROI.W >= 64 {
			reqW = math.Min(float64(geom.primaryW), *cmd.ROI.W)
		}
		if cmd.ROI.H != nil && *cmd.ROI.H >= 64 {
			reqH = math.Min(float64(geom.primaryH), *cmd.ROI.H)
		}
		left := math.Max(0, math.Min(float64(geom.primaryW)-reqW, cmd.ROI.X-reqW/2.0))
		top := math.Max(0, math.Min(float64(geom.primaryH)-reqH, cmd.ROI.Y-reqH/2.0))

		b := img.Bounds()
		sx := float64(b.Dx()) / math.Max(1, float64(geom.primaryW))
		sy := float64(b.Dy()) / math.Max(1, float64(geom.primaryH))
		cropRect := image.Rect(
			int(math.Floor(left*sx)),
			int(math.Floor(top*sy)),
			int(math.Ceil((left+reqW)*sx)),
			int(math.Ceil((top+reqH)*sy)),
		).Intersect(b)
		if cropRect.Empty() {
			s.ack(cmd.ReqID, false, "empty ROI crop bounds", 0, nil)
			return
		}
		sub := image.NewRGBA(image.Rect(0, 0, cropRect.Dx(), cropRect.Dy()))
		draw.Draw(sub, sub.Bounds(), img, cropRect.Min, draw.Src)
		jpegBytes, err := imggrid.EncodeJPEG(sub, 88)
		if err != nil {
			s.ack(cmd.ReqID, false, err.Error(), 0, nil)
			return
		}
		rw, rh := reqW, reqH
		s.overlay.setAnnotations([]protocol.AnnotationSpec{{
			ID:    "auto-roi-crop-box",
			Kind:  "box",
			X:     left,
			Y:     top,
			W:     &rw,
			H:     &rh,
			Color: "#00E5FF",
			TTLMs: 1400,
		}})
		ms := float64(time.Since(t0).Microseconds()) / 1000.0
		s.ack(cmd.ReqID, true, "", ms, func(ev *protocol.DriverEvent) {
			ev.ROICrop = &protocol.ROICropResult{
				LogicalRect: protocol.LogicalRect{X: math.Round(left), Y: math.Round(top), W: math.Round(reqW), H: math.Round(reqH)},
				PixelWidth:  cropRect.Dx(),
				PixelHeight: cropRect.Dy(),
				JPEGBase64:  base64.StdEncoding.EncodeToString(jpegBytes),
			}
		})

	case "annotate":
		if len(cmd.Annotations) > 0 {
			s.overlay.setAnnotations(cmd.Annotations)
		}
		s.ack(cmd.ReqID, true, "", 0, nil)

	case "clear_annotations":
		s.overlay.clearAnnotations()
		s.ack(cmd.ReqID, true, "", 0, nil)

	case "annotations_snapshot":
		s.ack(cmd.ReqID, true, "", 0, func(ev *protocol.DriverEvent) {
			ev.ActiveAnnotations = s.overlay.activeAnnotationsSnapshot()
		})

	case "virtual_cursor":
		if cmd.VirtualCursor == nil {
			s.ack(cmd.ReqID, false, "missing virtual_cursor payload", 0, nil)
			return
		}
		snap := s.overlay.updateVirtualCursor(*cmd.VirtualCursor)
		s.ack(cmd.ReqID, true, "", 0, func(ev *protocol.DriverEvent) {
			ev.VirtualCursor = &snap
		})

	case "ax_probe":
		if cmd.Action == nil || cmd.Action.X == nil || cmd.Action.Y == nil {
			s.ack(cmd.ReqID, false, "ax_probe requires x and y", 0, nil)
			return
		}
		t0 := time.Now()
		hit := probeWindowControlAtPoint(*cmd.Action.X, *cmd.Action.Y, s.opts.SyntheticFrames)
		ms := float64(time.Since(t0).Microseconds()) / 1000.0
		s.ack(cmd.ReqID, true, "", ms, func(ev *protocol.DriverEvent) {
			ev.AXHit = hit
		})

	case "prompt_confirm":
		if cmd.ConfirmPrompt == nil {
			s.ack(cmd.ReqID, false, "missing confirm_prompt payload", 0, nil)
			return
		}
		spec := *cmd.ConfirmPrompt
		s.ack(cmd.ReqID, true, "", 0, nil)
		if !s.opts.Headless {
			go func() {
				ok := promptConfirmDialogWin32(spec)
				s.sendEvent(protocol.DriverEvent{
					Type:     "confirm_reply",
					PromptID: spec.PromptID,
					Approved: &ok,
				})
			}()
		}

	case "cancel_confirm", "status_hud", "toggle_launcher":
		s.ack(cmd.ReqID, true, "", 0, nil)

	case "synthetic_confirm_reply":
		ok := cmd.SyntheticApproved != nil && *cmd.SyntheticApproved
		s.sendEvent(protocol.DriverEvent{
			Type:     "confirm_reply",
			Approved: &ok,
		})
		s.ack(cmd.ReqID, true, "", 0, nil)

	case "resume_control":
		s.input.resumeControl()
		s.ack(cmd.ReqID, true, "", 0, nil)

	case "emergency_stop":
		rel := s.input.releaseAllHeldInputs()
		s.overlay.clearAnnotations()
		s.overlay.hideVirtualCursor()
		s.ack(cmd.ReqID, true, "", 0, func(ev *protocol.DriverEvent) {
			ev.ReleasedModifiers = &rel
		})

	case "execute":
		if cmd.Action == nil {
			s.ack(cmd.ReqID, false, "missing action payload", 0, nil)
			return
		}
		s.handleExecute(cmd.ReqID, *cmd.Action, geom)

	case "shutdown":
		s.ack(cmd.ReqID, true, "", 0, nil)
		go s.Stop()

	default:
		s.ack(cmd.ReqID, false, "unknown cmd: "+cmd.Cmd, 0, nil)
	}
}

func (s *Server) handleExecute(reqID string, action protocol.GUIActionSpec, geom displayGeometry) {
	t0 := time.Now()
	if s.input.isPreempted() {
		s.ack(reqID, false, "preempted by human input; awaiting resume_control", 0, nil)
		return
	}

	var axHit *protocol.AXHitInfo
	handledSilently := false
	execMethod := ""

	// 1. Direct element_id background execution
	if action.ElementID != nil && *action.ElementID > 0 {
		_ = s.elements.snapshotElements(geom, false)
		found, directDone, hit := s.elements.resolveAndAct(*action.ElementID, action.Kind, action.Text, s.input.isDryRun())
		if !found {
			s.ack(reqID, false, fmt.Sprintf("element_id #%d not found in active window index", *action.ElementID), 0, nil)
			return
		}
		axHit = hit
		handledSilently = directDone
		if directDone {
			execMethod = "element_id_win32_silent"
		}
		if hit != nil {
			rx, ry := hit.ResolvedX, hit.ResolvedY
			action.X = &rx
			action.Y = &ry
		}
	} else if (action.AXSnap == nil || *action.AXSnap) &&
		(action.Kind == "click" || action.Kind == "double_click" || action.Kind == "right_click") &&
		action.X != nil && action.Y != nil {
		if hit := probeWindowControlAtPoint(*action.X, *action.Y, s.opts.SyntheticFrames); hit != nil {
			axHit = hit
			if hit.Snapped {
				rx, ry := hit.ResolvedX, hit.ResolvedY
				action.X = &rx
				action.Y = &ry
			}
		}
	}

	// 2. Render visual feedback on capture-excluded layered overlay
	if action.X != nil && action.Y != nil {
		isClick := action.Kind == "click" || action.Kind == "double_click" || action.Kind == "right_click"
		vis := true
		col := "#00E5FF"
		if handledSilently {
			col = "#30D158"
		}
		s.overlay.updateVirtualCursor(protocol.VirtualCursorSpec{
			X:       *action.X,
			Y:       *action.Y,
			Label:   action.TargetLabel,
			Color:   col,
			Visible: &vis,
			Pulse:   &isClick,
		})
	}

	// 3. Hardware SendInput fallback when not handled silently by HWND message
	if !handledSilently {
		method, err := s.input.execute(action, geom)
		if err != nil {
			ms := float64(time.Since(t0).Microseconds()) / 1000.0
			s.ack(reqID, false, err.Error(), ms, func(ev *protocol.DriverEvent) {
				ev.ExecutionMethod = method
				ev.AXHit = axHit
			})
			return
		}
		execMethod = method
	}

	// 4. Optional local post-action text assertion (`expect_text`) via child controls + Windows.Media.Ocr
	if strings.TrimSpace(action.ExpectText) != "" {
		if verifyErr := s.verifyPostActionText(action.ExpectText, geom); verifyErr != "" {
			ms := float64(time.Since(t0).Microseconds()) / 1000.0
			s.ack(reqID, false, verifyErr, ms, func(ev *protocol.DriverEvent) {
				ev.ExecutionMethod = execMethod
				ev.AXHit = axHit
			})
			return
		}
	}

	ms := float64(time.Since(t0).Microseconds()) / 1000.0
	s.ack(reqID, true, "", ms, func(ev *protocol.DriverEvent) {
		ev.ExecutionMethod = execMethod
		ev.AXHit = axHit
		ev.VirtualCursor = s.overlay.latestCursorSnapshot()
	})
}

func (s *Server) verifyPostActionText(expected string, geom displayGeometry) string {
	time.Sleep(95 * time.Millisecond)
	needle := strings.ToLower(strings.TrimSpace(expected))
	elems := s.elements.snapshotElements(geom, true)
	for _, el := range elems {
		if strings.Contains(strings.ToLower(el.Title), needle) {
			return ""
		}
	}
	img, _ := capturePrimaryScreenRGBA(s.opts.SyntheticFrames, 1)
	if img != nil {
		if hits, err := s.ocr.recognize(img, geom.primaryW, geom.primaryH, expected, s.opts.SyntheticFrames); err == nil && len(hits) > 0 {
			return ""
		}
	}
	return fmt.Sprintf("expect_text assertion failed: %q not found on screen after action; batch aborted safely", expected)
}

func (s *Server) ack(reqID string, ok bool, errMsg string, latencyMs float64, enrich func(*protocol.DriverEvent)) {
	ev := protocol.DriverEvent{
		Type:      "action_result",
		ReqID:     reqID,
		OK:        &ok,
		Error:     errMsg,
		LatencyMs: math.Round(latencyMs*100) / 100,
	}
	if enrich != nil {
		enrich(&ev)
	}
	s.sendEvent(ev)
}

func cloneRGBA(src *image.RGBA) *image.RGBA {
	if src == nil {
		return nil
	}
	b := src.Bounds()
	dst := image.NewRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	draw.Draw(dst, dst.Bounds(), src, b.Min, draw.Src)
	return dst
}
