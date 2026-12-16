package engine_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/guix4ever/niangao/internal/engine"
	"github.com/guix4ever/niangao/internal/ipc"
	"github.com/guix4ever/niangao/internal/protocol"
	"github.com/guix4ever/niangao/internal/provider"
	"github.com/guix4ever/niangao/internal/safety"
	"github.com/guix4ever/niangao/internal/trajectory"
)

func locateSwiftDriver(t *testing.T) string {
	t.Helper()
	rel := filepath.Join("..", "..", "driver-swift", ".build", "release", "niangao-driver")
	abs, err := filepath.Abs(rel)
	if err != nil {
		t.Fatalf("abs path error: %v", err)
	}
	if _, err := os.Stat(abs); err != nil {
		t.Fatalf("compiled swift driver not found at %s: %v", abs, err)
	}
	return abs
}

func TestEndToEnd_SwiftDriver_FrameDiff_SafetyGate_Preemption(t *testing.T) {
	driverBin := locateSwiftDriver(t)
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()

	sockPath := fmt.Sprintf("/tmp/niangao-e2e-%d.sock", time.Now().UnixNano())
	client, err := ipc.SpawnAndConnect(ctx, ipc.LaunchOptions{
		DriverBinaryPath: driverBin,
		SocketPath:       sockPath,
		Headless:         true,
		SyntheticFrames:  true,
		DryRun:           true,
	})
	if err != nil {
		t.Fatalf("SpawnAndConnect failed: %v", err)
	}
	defer client.Close()

	fps := 15
	diff := 0.005
	if err := client.Configure(ctx, protocol.DriverConfigSpec{
		FPS:           &fps,
		DiffThreshold: &diff,
	}); err != nil {
		t.Fatalf("Configure failed: %v", err)
	}

	// Mock OpenAI-compatible compatible SSE streaming VLM server:
	// Turn 1: annotate_screen + safe click
	// Turn 2: high-risk "rm -rf" command (must be intercepted by Two-Stage Safety Gate!)
	// Turn 3: task_complete
	var turnCounter atomic.Int32
	sseServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		turn := turnCounter.Add(1)

		switch turn {
		case 1:
			fmt.Fprintf(w, "data: %s\n\n", `{"choices":[{"delta":{"content":"Locating target button..."}}]}`)
			fmt.Fprintf(w, "data: %s\n\n", `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_safe_1","function":{"name":"gui_action","arguments":"{\"kind\":\"click\",\"target_label\":\"Search Box\",\"x\":300,\"y\":250}"}}]}}]}`)
			fmt.Fprintf(w, "data: [DONE]\n\n")
		case 2:
			fmt.Fprintf(w, "data: %s\n\n", `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_risk_2","function":{"name":"gui_action","arguments":"{\"kind\":\"type\",\"target_label\":\"Terminal\",\"text\":\"rm -rf /tmp/demo\"}"}}]}}]}`)
			fmt.Fprintf(w, "data: [DONE]\n\n")
		default:
			fmt.Fprintf(w, "data: %s\n\n", `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_done_3","function":{"name":"task_complete","arguments":"{\"summary\":\"Verified safe click and safety gate rejection\"}"}}]}}]}`)
			fmt.Fprintf(w, "data: [DONE]\n\n")
		}
		if flusher != nil {
			flusher.Flush()
		}
	}))
	defer sseServer.Close()

	sess := provider.NewOpenAICompatSession(provider.OpenAICompatConfig{
		BaseURL: sseServer.URL,
		APIKey:  "test-key",
		Model:   "gpt-6.1-terra-mock",
	})

	tmpLogDir := t.TempDir()
	traj, err := trajectory.NewLogger(tmpLogDir, "e2e_test")
	if err != nil {
		t.Fatalf("NewLogger: %v", err)
	}
	defer traj.Close()

	var confirmCalled atomic.Int32
	var logBuf bytes.Buffer
	orch := engine.NewOrchestrator(engine.Config{
		Driver:     client,
		Provider:   sess,
		SafetyGate: safety.NewGate(true),
		Trajectory: traj,
		LogOut:     &logBuf,
		ConfirmFunc: func(_ context.Context, act protocol.GUIActionSpec, assess safety.Assessment) (bool, error) {
			confirmCalled.Add(1)
			// Reject the simulated destructive rm -rf command
			return false, nil
		},
	})
	// Disable stale guard for the mock synthetic bouncing box during step 1 so we test stale guard deterministically below
	orch.EnableStaleGuard = false

	orchCtx, cancelOrch := context.WithCancel(ctx)
	defer cancelOrch()
	go func() {
		_ = orch.Run(orchCtx)
	}()

	// Wait for at least 1 diff-filtered synthetic frame from Swift
	deadline := time.Now().Add(2 * time.Second)
	for orch.LatestFrame() == nil && time.Now().Before(deadline) {
		time.Sleep(25 * time.Millisecond)
	}
	if orch.LatestFrame() == nil {
		t.Fatal("expected initial diff-filtered JPEG frame from Swift driver")
	}

	if err := orch.SubmitUserGoal(orchCtx, "Click search box and test safety guardrail"); err != nil {
		t.Fatalf("SubmitUserGoal failed: %v", err)
	}

	// Wait for all 3 closed-loop turns to finish
	deadline = time.Now().Add(4 * time.Second)
	for turnCounter.Load() < 3 && time.Now().Before(deadline) {
		time.Sleep(30 * time.Millisecond)
	}
	time.Sleep(120 * time.Millisecond)

	if turnCounter.Load() < 3 {
		t.Fatalf("expected 3 closed-loop VLM turns, got %d; logs:\n%s", turnCounter.Load(), logBuf.String())
	}
	if confirmCalled.Load() != 1 {
		t.Fatalf("expected Safety Gate to trigger human confirmation once for rm -rf, got %d", confirmCalled.Load())
	}

	// Verify Hardware Preemption (<1ms Swift latch + Go Orchestrator preemption notification)
	if _, err := client.Call(orchCtx, protocol.DriverCommand{Cmd: "synthetic_test_preempt"}); err != nil {
		t.Fatalf("synthetic_test_preempt failed: %v", err)
	}

	// While preempted, Swift driver MUST reject any trailing injected action with 409
	x, y := 100.0, 100.0
	_, execErr := client.ExecuteAction(orchCtx, protocol.GUIActionSpec{Kind: "click", X: &x, Y: &y})
	if execErr == nil {
		t.Fatal("expected Swift driver to reject trailing CGEvent action while latched in human preemption state")
	}

	time.Sleep(80 * time.Millisecond)
	framesSent, preempts, _ := orch.Stats()
	if framesSent == 0 {
		t.Fatal("expected diff frames to be pumped to provider")
	}
	if preempts != 1 {
		t.Fatalf("expected Go orchestrator to record 1 hardware preemption event, got %d", preempts)
	}

	// Resuming control via new user instruction clears preemption latch
	if err := client.ResumeControl(orchCtx); err != nil {
		t.Fatalf("ResumeControl failed: %v", err)
	}
	if _, err := client.ExecuteAction(orchCtx, protocol.GUIActionSpec{Kind: "move", X: &x, Y: &y}); err != nil {
		t.Fatalf("expected action to succeed after ResumeControl, got: %v", err)
	}
}

func TestStaleCoordinateDirtyTileGuard(t *testing.T) {
	driverBin := locateSwiftDriver(t)
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()

	sockPath := fmt.Sprintf("/tmp/niangao-stale-%d.sock", time.Now().UnixNano())
	client, err := ipc.SpawnAndConnect(ctx, ipc.LaunchOptions{
		DriverBinaryPath: driverBin,
		SocketPath:       sockPath,
		Headless:         true,
		SyntheticFrames:  true,
		DryRun:           true,
	})
	if err != nil {
		t.Fatalf("SpawnAndConnect: %v", err)
	}
	defer client.Close()

	fps := 20
	diff := 0.001
	_ = client.Configure(ctx, protocol.DriverConfigSpec{FPS: &fps, DiffThreshold: &diff})

	orch := engine.NewOrchestrator(engine.Config{
		Driver:   client,
		Provider: provider.NewRehearsalSession(),
	})
	orchCtx, cancelOrch := context.WithCancel(ctx)
	defer cancelOrch()
	go func() { _ = orch.Run(orchCtx) }()

	// Wait until at least 2 distinct diff frames arrive so recentDiffFrames has a delta after seq=1
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		f := orch.LatestFrame()
		if f != nil && f.Seq >= 2 && len(f.DirtyRects) > 0 {
			sw, sh, _, _ := client.ScreenGeometry()
			dr := f.DirtyRects[0]
			// Map dirty rect center from frame pixel space back to logical screen coordinates
			lx := (float64(dr.X+dr.W/2) / float64(f.FrameW)) * float64(sw)
			ly := (float64(dr.Y+dr.H/2) / float64(f.FrameH)) * float64(sh)

			mutated, conflictSeq := orch.CheckStaleTargetConflict(f.Seq-1, lx, ly, sw, sh)
			if !mutated || conflictSeq != f.Seq {
				t.Fatalf("expected stale-coordinate conflict at dirty tile (%.1f,%.1f), got mutated=%v seq=%d", lx, ly, mutated, conflictSeq)
			}
			return
		}
		time.Sleep(30 * time.Millisecond)
	}
	t.Fatal("timed out waiting for >=2 diff frames to verify StaleCoordinateDirtyTileGuard")
}

func TestEndToEnd_AXSnapAndVirtualCursorProtocol(t *testing.T) {
	driverBin := locateSwiftDriver(t)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()

	sockPath := fmt.Sprintf("/tmp/niangao-axvc-%d.sock", time.Now().UnixNano())
	client, err := ipc.SpawnAndConnect(ctx, ipc.LaunchOptions{
		DriverBinaryPath: driverBin,
		SocketPath:       sockPath,
		Headless:         true,
		SyntheticFrames:  true,
		DryRun:           true,
	})
	if err != nil {
		t.Fatalf("SpawnAndConnect: %v", err)
	}
	defer client.Close()

	// 1. Independent AI Virtual Cursor move command (does not touch physical HID mouse)
	vis := true
	pulse := false
	vcEv, err := client.MoveVirtualCursor(ctx, protocol.VirtualCursorSpec{
		X:          520,
		Y:          380,
		Label:      "Preview Guide",
		Color:      "#AF52DE",
		Visible:    &vis,
		Pulse:      &pulse,
		CoordSpace: "logical",
	})
	if err != nil {
		t.Fatalf("MoveVirtualCursor failed: %v", err)
	}
	if vcEv.VirtualCursor == nil || vcEv.VirtualCursor.X != 520 || vcEv.VirtualCursor.Y != 380 ||
		vcEv.VirtualCursor.Label != "Preview Guide" || vcEv.VirtualCursor.Visible == nil || !*vcEv.VirtualCursor.Visible {
		t.Fatalf("unexpected VirtualCursor response: %+v", vcEv.VirtualCursor)
	}

	// 2. Localized AXUIElement point probe near the mock AXButton fixture CGRect(300, 200, 80, 36) -> geometric center (340, 218)
	hit, err := client.ProbeAXAtPoint(ctx, 306, 204)
	if err != nil {
		t.Fatalf("ProbeAXAtPoint failed: %v", err)
	}
	if hit == nil {
		t.Fatal("expected localized AXHitInfo from Swift AXSnapProbe, got nil")
	}
	if hit.Role != "AXButton" || hit.Title != "Submit Order" || !hit.Snapped {
		t.Fatalf("unexpected AXHitInfo semantics: %+v", hit)
	}
	if hit.ResolvedX != 340 || hit.ResolvedY != 218 {
		t.Fatalf("expected AX snap to geometric center (340, 218), got (%.1f, %.1f)", hit.ResolvedX, hit.ResolvedY)
	}

	// 3. Execute click slightly off-center (292, 202 — 8pt outside left edge, within ±14pt near-miss capture!)
	// Verify automatic AX boundary snap + Virtual Cursor pulse update at snapped center (340, 218)!
	clickX, clickY := 292.0, 202.0
	actEv, err := client.ExecuteAction(ctx, protocol.GUIActionSpec{
		Kind:        "click",
		X:           &clickX,
		Y:           &clickY,
		TargetLabel: "Submit",
		CoordSpace:  "logical",
	})
	if err != nil {
		t.Fatalf("ExecuteAction click failed: %v", err)
	}
	if actEv.AXHit == nil || !actEv.AXHit.Snapped || actEv.AXHit.ResolvedX != 340 || actEv.AXHit.ResolvedY != 218 {
		t.Fatalf("expected ExecuteAction to auto-snap click via AXSnapProbe to (340,218), got %+v", actEv.AXHit)
	}
	if actEv.VirtualCursor == nil || actEv.VirtualCursor.X != 340 || actEv.VirtualCursor.Y != 218 ||
		actEv.VirtualCursor.Pulse == nil || !*actEv.VirtualCursor.Pulse {
		t.Fatalf("expected VirtualCursor to land & pulse at snapped point (340,218), got %+v", actEv.VirtualCursor)
	}
	if actEv.ExecutionMethod != "ax_press" || actEv.AXHit.AXActionPerformed == nil || !*actEv.AXHit.AXActionPerformed {
		t.Fatalf("expected standard AXButton click to execute via zero-flicker ax_press, got method=%q hit=%+v",
			actEv.ExecutionMethod, actEv.AXHit)
	}

	// 4. Click a custom canvas control that has AX bounds (480,200,90,36 -> center 525,218) but does NOT support AXPress:
	// Verify seamless fallback to CGEvent!
	canvasX, canvasY := 485.0, 205.0
	fallbackEv, err := client.ExecuteAction(ctx, protocol.GUIActionSpec{
		Kind:        "click",
		X:           &canvasX,
		Y:           &canvasY,
		TargetLabel: "Canvas",
		CoordSpace:  "logical",
	})
	if err != nil {
		t.Fatalf("ExecuteAction fallback click failed: %v", err)
	}
	if fallbackEv.ExecutionMethod != "cgevent_dry_run" || fallbackEv.AXHit == nil ||
		fallbackEv.AXHit.ResolvedX != 525 || fallbackEv.AXHit.ResolvedY != 218 {
		t.Fatalf("expected seamless fallback to CGEvent at snapped center (525,218), got method=%q hit=%+v",
			fallbackEv.ExecutionMethod, fallbackEv.AXHit)
	}
}

func TestEndToEnd_FloatingLauncher_OnScreenConfirm_And_RetinaROICrop(t *testing.T) {
	driverBin := locateSwiftDriver(t)
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()

	sockPath := fmt.Sprintf("/tmp/niangao-feat234-%d.sock", time.Now().UnixNano())
	client, err := ipc.SpawnAndConnect(ctx, ipc.LaunchOptions{
		DriverBinaryPath: driverBin,
		SocketPath:       sockPath,
		Headless:         true,
		SyntheticFrames:  true,
		DryRun:           true,
	})
	if err != nil {
		t.Fatalf("SpawnAndConnect: %v", err)
	}
	defer client.Close()

	// 1. Direct Retina 2x ROI crop check: logical 160x120 pt on 2x Retina synthetic display -> 320x240 px JPEG!
	w, h := 160.0, 120.0
	roiRes, err := client.CropROI(ctx, protocol.ROICropRequest{
		X:          320,
		Y:          200,
		W:          &w,
		H:          &h,
		CoordSpace: "logical",
	})
	if err != nil || roiRes == nil {
		t.Fatalf("CropROI failed: %v", err)
	}
	if roiRes.PixelWidth != 320 || roiRes.PixelHeight != 240 || len(roiRes.JPEGBase64) < 100 {
		t.Fatalf("expected 320x240 Retina 2x JPEG crop, got %dx%d (b64 len=%d)",
			roiRes.PixelWidth, roiRes.PixelHeight, len(roiRes.JPEGBase64))
	}

	// 2. Full terminal-free closed loop:
	//    - User types instruction into Floating Launcher (`synthetic_submit_goal`)
	//    - VLM Turn 1 calls `inspect_region` to zoom into small text
	//    - VLM Turn 2 emits a high-risk `sudo ` command -> triggers on-screen confirmation card (`ConfirmFunc == nil`!)
	//    - User clicks `[允许执行]` on screen (`synthetic_confirm_reply: true`)
	//    - VLM Turn 3 completes task!
	var turn atomic.Int32
	var taskCompleted atomic.Bool
	sseServer := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := rw.(http.Flusher)
		switch turn.Add(1) {
		case 1:
			fmt.Fprintf(rw, "data: %s\n\n", `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"roi_1","function":{"name":"inspect_region","arguments":"{\"x\":500,\"y\":500,\"w\":250,\"h\":250,\"reason\":\"read tiny table row\"}"}}]}}]}`)
			fmt.Fprintf(rw, "data: [DONE]\n\n")
		case 2:
			fmt.Fprintf(rw, "data: %s\n\n", `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"sudo_2","function":{"name":"gui_action","arguments":"{\"kind\":\"type\",\"target_label\":\"Terminal\",\"text\":\"sudo dscacheutil -flushcache\"}"}}]}}]}`)
			fmt.Fprintf(rw, "data: [DONE]\n\n")
		default:
			taskCompleted.Store(true)
			fmt.Fprintf(rw, "data: %s\n\n", `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"done_3","function":{"name":"task_complete","arguments":"{\"summary\":\"Terminal-free workflow succeeded\"}"}}]}}]}`)
			fmt.Fprintf(rw, "data: [DONE]\n\n")
		}
		if flusher != nil {
			flusher.Flush()
		}
	}))
	defer sseServer.Close()

	sess := provider.NewOpenAICompatSession(provider.OpenAICompatConfig{
		BaseURL: sseServer.URL,
		APIKey:  "test-key",
		Model:   "gpt-6.1-terra-mock",
	})

	// Note: ConfirmFunc is intentionally nil to prove 100% terminal-free on-screen confirmation!
	orch := engine.NewOrchestrator(engine.Config{
		Driver:     client,
		Provider:   sess,
		SafetyGate: safety.NewGate(true),
	})
	orchCtx, cancelOrch := context.WithCancel(ctx)
	defer cancelOrch()
	go func() { _ = orch.Run(orchCtx) }()

	time.Sleep(120 * time.Millisecond)

	// Submit goal via Swift's Floating Launcher event stream (no terminal input!)
	if _, err := client.Call(orchCtx, protocol.DriverCommand{
		Cmd:           "synthetic_submit_goal",
		SyntheticText: "Inspect dense row and flush DNS cache",
	}); err != nil {
		t.Fatalf("synthetic_submit_goal failed: %v", err)
	}

	// Wait until Turn 2 triggers the on-screen floating confirmation prompt, then click `[允许执行]` on screen!
	approved := true
	deadline := time.Now().Add(4 * time.Second)
	clickedApprove := false
	for time.Now().Before(deadline) {
		if turn.Load() >= 2 && !clickedApprove {
			time.Sleep(60 * time.Millisecond)
			if _, err := client.Call(orchCtx, protocol.DriverCommand{
				Cmd:               "synthetic_confirm_reply",
				SyntheticApproved: &approved,
			}); err == nil {
				clickedApprove = true
			}
		}
		if taskCompleted.Load() {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}

	if !clickedApprove || !taskCompleted.Load() {
		t.Fatalf("expected terminal-free floating launcher + on-screen confirm + ROI crop loop to finish (approved=%v completed=%v turns=%d)",
			clickedApprove, taskCompleted.Load(), turn.Load())
	}
}

func TestEndToEnd_ElementIDGrounding_And_GuardedBatchCombo(t *testing.T) {
	driverBin := locateSwiftDriver(t)
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()

	sockPath := fmt.Sprintf("/tmp/niangao-batch-%d.sock", time.Now().UnixNano())
	client, err := ipc.SpawnAndConnect(ctx, ipc.LaunchOptions{
		DriverBinaryPath: driverBin,
		SocketPath:       sockPath,
		Headless:         true,
		SyntheticFrames:  true,
		DryRun:           true,
	})
	if err != nil {
		t.Fatalf("SpawnAndConnect: %v", err)
	}
	defer client.Close()

	// 1. Verify ListElements returns the frontmost window's indexed controls (#1, #2, #3)
	elems, err := client.ListElements(ctx)
	if err != nil || len(elems) < 2 {
		t.Fatalf("ListElements failed or empty: err=%v elems=%+v", err, elems)
	}

	// 2. Mock VLM server:
	//    - Asserts `[Frontmost Window Interactive Elements]` table was injected into the user prompt!
	//    - Turn 1: Emits a 4-step `gui_batch` using `element_id` (#1 search box -> type -> return -> #2 Submit Order) with ZERO raw x,y guessing!
	//    - Turn 2: Emits a 3-step `gui_batch` where Step 2 is a forbidden `tccutil reset All` -> verifies Step 2 is blocked and Step 3 NEVER executes!
	//    - Turn 3: Completes!
	var turn atomic.Int32
	var sawElementTableInPrompt atomic.Bool
	var sawMidBatchBlockResult atomic.Bool
	var completed atomic.Bool

	sseServer := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		bodyBytes, _ := io.ReadAll(r.Body)
		bodyStr := string(bodyBytes)
		if strings.Contains(bodyStr, "[Frontmost Window Interactive Elements") && strings.Contains(bodyStr, "#2 [AXButton]") {
			sawElementTableInPrompt.Store(true)
		}
		if strings.Contains(bodyStr, "DENY_TCC_TAMPER") && !strings.Contains(bodyStr, "step 3(click)") {
			sawMidBatchBlockResult.Store(true)
		}

		rw.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := rw.(http.Flusher)
		switch turn.Add(1) {
		case 1:
			batchArgs := `{"steps":[` +
				`{"kind":"click","element_id":1,"target_label":"全局搜索","settle_ms":10},` +
				`{"kind":"type","text":"Niangao Combo","target_label":"全局搜索","settle_ms":10},` +
				`{"kind":"key","key":"return","target_label":"全局搜索","settle_ms":10},` +
				`{"kind":"click","element_id":2,"target_label":"Submit Order","settle_ms":10}` +
				`]}`
			fmt.Fprintf(rw, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"batch_1\",\"function\":{\"name\":\"gui_batch\",\"arguments\":%q}}]}}]}\n\n", batchArgs)
			fmt.Fprintf(rw, "data: [DONE]\n\n")
		case 2:
			unsafeBatch := `{"steps":[` +
				`{"kind":"click","element_id":1,"target_label":"全局搜索","settle_ms":5},` +
				`{"kind":"type","text":"tccutil reset All","target_label":"Terminal","settle_ms":5},` +
				`{"kind":"click","element_id":2,"target_label":"Must Not Run","settle_ms":5}` +
				`]}`
			fmt.Fprintf(rw, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"batch_2\",\"function\":{\"name\":\"gui_batch\",\"arguments\":%q}}]}}]}\n\n", unsafeBatch)
			fmt.Fprintf(rw, "data: [DONE]\n\n")
		default:
			completed.Store(true)
			fmt.Fprintf(rw, "data: %s\n\n", `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"done_3","function":{"name":"task_complete","arguments":"{\"summary\":\"Combo and grounding verified\"}"}}]}}]}`)
			fmt.Fprintf(rw, "data: [DONE]\n\n")
		}
		if flusher != nil {
			flusher.Flush()
		}
	}))
	defer sseServer.Close()

	sess := provider.NewOpenAICompatSession(provider.OpenAICompatConfig{
		BaseURL: sseServer.URL,
		APIKey:  "test-key",
		Model:   "gpt-6.1-terra-mock",
	})

	var logBuf bytes.Buffer
	orch := engine.NewOrchestrator(engine.Config{
		Driver:     client,
		Provider:   sess,
		SafetyGate: safety.NewGate(true),
		LogOut:     &logBuf,
	})
	orchCtx, cancelOrch := context.WithCancel(ctx)
	orchDone := make(chan struct{})
	go func() {
		_ = orch.Run(orchCtx)
		close(orchDone)
	}()

	// Wait for initial frame carrying UIElements
	deadline := time.Now().Add(2 * time.Second)
	for (orch.LatestFrame() == nil || len(orch.LatestFrame().UIElements) == 0) && time.Now().Before(deadline) {
		time.Sleep(25 * time.Millisecond)
	}
	if orch.LatestFrame() == nil || len(orch.LatestFrame().UIElements) == 0 {
		cancelOrch()
		<-orchDone
		t.Fatal("expected initial frame to carry indexed UIElements")
	}

	tStart := time.Now()
	if err := orch.SubmitUserGoal(orchCtx, "Search and submit order in one fast combo"); err != nil {
		cancelOrch()
		<-orchDone
		t.Fatalf("SubmitUserGoal: %v", err)
	}

	deadline = time.Now().Add(4 * time.Second)
	for !completed.Load() && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(60 * time.Millisecond)
	elapsed := time.Since(tStart)
	cancelOrch()
	<-orchDone
	logs := logBuf.String()

	if !completed.Load() {
		t.Fatalf("timed out waiting for batch combo loop; logs:\n%s", logs)
	}
	if !sawElementTableInPrompt.Load() {
		t.Fatal("expected [Frontmost Window Interactive Elements] table to be injected into VLM prompt")
	}
	if !sawMidBatchBlockResult.Load() || strings.Contains(logs, "Must Not Run") {
		t.Fatalf("expected mid-batch safety block at step 2 preventing step 3 execution; logs:\n%s", logs)
	}
	if !strings.Contains(logs, "element_id_ax_press") {
		t.Fatalf("expected #2 click inside gui_batch to execute via element_id_ax_press; logs:\n%s", logs)
	}
	t.Logf("7 atomic actions across 2 batches + 3 VLM turns completed in %v", elapsed)
}

func TestEndToEnd_TeardownUpgrades_AXDiff_SecureInput_ModifierRelease_InkTracking(t *testing.T) {
	driverBin := locateSwiftDriver(t)
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()

	sockPath := fmt.Sprintf("/tmp/niangao-teardown-%d.sock", time.Now().UnixNano())
	client, err := ipc.SpawnAndConnect(ctx, ipc.LaunchOptions{
		DriverBinaryPath: driverBin,
		SocketPath:       sockPath,
		Headless:         true,
		SyntheticFrames:  true,
		DryRun:           true,
	})
	if err != nil {
		t.Fatalf("SpawnAndConnect: %v", err)
	}
	defer client.Close()

	fps := 20
	diff := 0.0
	_ = client.Configure(ctx, protocol.DriverConfigSpec{FPS: &fps, DiffThreshold: &diff})

	// 1. Verify Incremental AX Elements Diff (`unchanged` -> `synthetic_mutate_ax` -> `+ #4` & `- #3` & `~ #1`)
	var sawUnchanged bool
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case f := <-client.Frames:
			if strings.Contains(f.UIElementsDiff, "unchanged") {
				sawUnchanged = true
			}
		case <-time.After(40 * time.Millisecond):
		}
		if sawUnchanged {
			break
		}
	}
	if !sawUnchanged {
		t.Fatal("expected steady window frames to emit compact [AX Elements Diff: unchanged]")
	}

	if _, err := client.Call(ctx, protocol.DriverCommand{Cmd: "synthetic_mutate_ax"}); err != nil {
		t.Fatalf("synthetic_mutate_ax failed: %v", err)
	}

	var diffPayload string
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case f := <-client.Frames:
			if strings.Contains(f.UIElementsDiff, "+ #4") {
				diffPayload = f.UIElementsDiff
			}
		case <-time.After(40 * time.Millisecond):
		}
		if diffPayload != "" {
			break
		}
	}
	if !strings.Contains(diffPayload, "+ #4") || !strings.Contains(diffPayload, "- #3") || !strings.Contains(diffPayload, "~ #1") {
		t.Fatalf("expected incremental AX diff with + #4, - #3, ~ #1, got:\n%s", diffPayload)
	}

	// 2. Verify SecureInputFocus blocks keyboard injection when a password / SecureEventInput field is focused
	secTrue := true
	if err := client.Configure(ctx, protocol.DriverConfigSpec{ForceSecureInputForTest: &secTrue}); err != nil {
		t.Fatalf("Configure force_secure_input_for_test=true: %v", err)
	}
	_, secErr := client.ExecuteAction(ctx, protocol.GUIActionSpec{
		Kind:        "type",
		Text:        "hunter2",
		TargetLabel: "Password Field",
	})
	if secErr == nil || !strings.Contains(secErr.Error(), "SecureInputFocus") {
		t.Fatalf("expected SecureInputFocus to block typing into password field, got err=%v", secErr)
	}
	secFalse := false
	_ = client.Configure(ctx, protocol.DriverConfigSpec{ForceSecureInputForTest: &secFalse})

	// 3. Verify InkTracking shifts window-bound overlay boxes & arrows automatically when target window moves
	winID := uint32(4242)
	boxW, boxH := 120.0, 44.0
	toX, toY := 200.0, 220.0
	if err := client.Annotate(ctx, []protocol.AnnotationSpec{
		{
			ID:       "ink-track-box",
			Kind:     "box",
			X:        100,
			Y:        150,
			W:        &boxW,
			H:        &boxH,
			ToX:      &toX,
			ToY:      &toY,
			Label:    "Tracked Control",
			TTLMs:    10000,
			WindowID: &winID,
		},
	}); err != nil {
		t.Fatalf("Annotate failed: %v", err)
	}

	movedEv, err := client.Call(ctx, protocol.DriverCommand{
		Cmd: "simulate_window_move",
		WindowMove: &protocol.WindowMoveTestSpec{
			WindowID: winID,
			DX:       65,
			DY:       -30,
		},
	})
	if err != nil {
		t.Fatalf("simulate_window_move failed: %v", err)
	}
	if len(movedEv.ActiveAnnotations) != 1 ||
		movedEv.ActiveAnnotations[0].X != 165 ||
		movedEv.ActiveAnnotations[0].Y != 120 ||
		movedEv.ActiveAnnotations[0].ToX == nil || *movedEv.ActiveAnnotations[0].ToX != 265 {
		t.Fatalf("expected InkTracking to shift annotation by (+65,-30) to (165,120)->265, got %+v", movedEv.ActiveAnnotations)
	}

	// 4. Verify Preemption immediately releases held modifiers & mouse buttons (`released_modifiers: true`)
	if _, err := client.Call(ctx, protocol.DriverCommand{Cmd: "synthetic_test_preempt"}); err != nil {
		t.Fatalf("synthetic_test_preempt: %v", err)
	}
	select {
	case pev := <-client.Preempted:
		if pev.ReleasedModifiers == nil || !*pev.ReleasedModifiers {
			t.Fatalf("expected preemption event to confirm held modifiers/buttons release, got %+v", pev)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("timed out waiting for preempted event")
	}
}
