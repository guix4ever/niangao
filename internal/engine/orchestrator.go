package engine

import (
	"context"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/guix4ever/niangao/internal/ipc"
	"github.com/guix4ever/niangao/internal/protocol"
	"github.com/guix4ever/niangao/internal/provider"
	"github.com/guix4ever/niangao/internal/safety"
	"github.com/guix4ever/niangao/internal/trajectory"
)

// ConfirmFunc asks the human operator whether to approve a high-risk GUI action flagged by safety.Gate.
type ConfirmFunc func(ctx context.Context, act protocol.GUIActionSpec, assess safety.Assessment) (bool, error)

type Config struct {
	Driver      *ipc.Client
	Provider    provider.Session
	SafetyGate  *safety.Gate
	Trajectory  *trajectory.Logger
	ConfirmFunc ConfirmFunc
	LogOut      io.Writer
}

// Orchestrator runs the full-duplex pipeline connecting the Swift macOS Driver and the Multimodal Streaming Provider.
type Orchestrator struct {
	driver   *ipc.Client
	provider provider.Session
	gate     *safety.Gate
	traj     *trajectory.Logger
	confirm  ConfirmFunc
	logMu    sync.Mutex
	logOut   io.Writer

	latestFrameMu    sync.RWMutex
	latestFrame      *protocol.DriverEvent
	recentDiffFrames []protocol.DriverEvent // Sliding window of recent diff frames for stale-coordinate conflict detection
	framesSent       atomic.Uint64

	turnMu         sync.Mutex
	turnCtx        context.Context
	turnCancel     context.CancelFunc
	turnEpoch      atomic.Uint64
	turnActive     atomic.Bool
	preemptCnt     atomic.Uint64
	staleAbortCnt  atomic.Uint64
	EnableStaleGuard bool
}

func NewOrchestrator(cfg Config) *Orchestrator {
	gate := cfg.SafetyGate
	if gate == nil {
		gate = safety.NewGate(true)
	}
	return &Orchestrator{
		driver:           cfg.Driver,
		provider:         cfg.Provider,
		gate:             gate,
		traj:             cfg.Trajectory,
		confirm:          cfg.ConfirmFunc,
		logOut:           cfg.LogOut,
		EnableStaleGuard: true,
	}
}

func (o *Orchestrator) Run(ctx context.Context) error {
	if err := o.provider.Start(ctx); err != nil {
		return fmt.Errorf("provider %s start failed: %w", o.provider.Name(), err)
	}

	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		o.pumpMediaLoop(ctx)
	}()
	go func() {
		defer wg.Done()
		o.watchPreemptionLoop(ctx)
	}()
	go func() {
		defer wg.Done()
		o.consumeModelLoop(ctx)
	}()

	<-ctx.Done()
	o.cancelActiveTurn()
	wg.Wait()
	_ = o.provider.Close()
	return nil
}

// SubmitUserGoal injects or mid-flight steers the active task with a new user instruction.
func (o *Orchestrator) SubmitUserGoal(ctx context.Context, goal string) error {
	// Cancel any previous in-flight action execution & re-arm Swift's hardware mouse preemption latch
	o.replaceTurnContext(ctx)
	_ = o.driver.ResumeControl(ctx)
	_ = o.driver.UpdateHUD(ctx, "Niangao Active • Collaborating", "streaming")

	o.traj.Append(trajectory.Record{
		EventKind: "user_goal",
		Provider:  o.provider.Name(),
		Text:      goal,
	})

	frame := o.LatestFrame()
	return o.provider.SendUserGoal(ctx, goal, frame)
}

func (o *Orchestrator) LatestFrame() *protocol.DriverEvent {
	o.latestFrameMu.RLock()
	defer o.latestFrameMu.RUnlock()
	if o.latestFrame == nil {
		return nil
	}
	cp := *o.latestFrame
	return &cp
}

func (o *Orchestrator) Stats() (framesSent, preemptions, staleAborts uint64) {
	return o.framesSent.Load(), o.preemptCnt.Load(), o.staleAbortCnt.Load()
}

// CheckStaleTargetConflict verifies whether the target logical coordinate (x, y) fell inside a changed DirtyRect
// in any frame arriving AFTER `refFrameSeq`. This prevents misclicking when a popup or async layout shift moves
// the target button while the model's action token was in flight.
func (o *Orchestrator) CheckStaleTargetConflict(refFrameSeq uint64, logicalX, logicalY float64, screenW, screenH int) (bool, uint64) {
	if refFrameSeq == 0 || screenW <= 0 || screenH <= 0 {
		return false, 0
	}
	o.latestFrameMu.RLock()
	defer o.latestFrameMu.RUnlock()
	for _, f := range o.recentDiffFrames {
		if f.Seq <= refFrameSeq || f.FrameW <= 0 || f.FrameH <= 0 {
			continue
		}
		// Map logical screen point into captured frame pixel space
		fx := int((logicalX / float64(screenW)) * float64(f.FrameW))
		fy := int((logicalY / float64(screenH)) * float64(f.FrameH))
		for _, r := range f.DirtyRects {
			if fx >= r.X && fx <= r.X+r.W && fy >= r.Y && fy <= r.Y+r.H {
				return true, f.Seq
			}
		}
	}
	return false, 0
}

func (o *Orchestrator) pumpMediaLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case frame := <-o.driver.Frames:
			o.latestFrameMu.Lock()
			cp := frame
			o.latestFrame = &cp
			o.recentDiffFrames = append(o.recentDiffFrames, cp)
			if len(o.recentDiffFrames) > 16 {
				o.recentDiffFrames = o.recentDiffFrames[len(o.recentDiffFrames)-16:]
			}
			o.latestFrameMu.Unlock()

			if err := o.provider.SendFrame(ctx, frame); err == nil {
				cnt := o.framesSent.Add(1)
				if cnt == 1 || frame.ChangedRatio >= 0.05 {
					o.traj.Append(trajectory.Record{
						EventKind:    "frame_sent",
						Provider:     o.provider.Name(),
						FrameSeq:     frame.Seq,
						ChangedRatio: frame.ChangedRatio,
					})
				}
			}

		case audio := <-o.driver.Audio:
			_ = o.provider.SendAudio(ctx, audio)

		case goalText := <-o.driver.UserGoals:
			o.printf("\n⚡ [Floating Launcher Goal] %s\n", goalText)
			_ = o.SubmitUserGoal(ctx, goalText)

		case drvErr := <-o.driver.DriverErrs:
			o.printf("\n[driver-warning] %s\n", drvErr)
		}
	}
}

func (o *Orchestrator) watchPreemptionLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case ev := <-o.driver.Preempted:
			o.preemptCnt.Add(1)
			o.cancelActiveTurn()
			_ = o.provider.Interrupt(ctx, ev.Reason)
			o.traj.Append(trajectory.Record{
				EventKind:     "preempted",
				Provider:      o.provider.Name(),
				PreemptReason: ev.Reason,
			})
			o.printf("\n⚡ [HUMAN PREEMPTION] Control yielded in <1ms (reason=%s, cursor=%.0f,%.0f). Enter a new instruction anytime to resume.\n",
				ev.Reason, ev.CursorX, ev.CursorY)
		}
	}
}

func (o *Orchestrator) consumeModelLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case out, ok := <-o.provider.Outputs():
			if !ok {
				return
			}
			o.handleModelOutput(ctx, out)
		}
	}
}

func (o *Orchestrator) handleModelOutput(ctx context.Context, out provider.ModelOutput) {
	switch out.Kind {
	case provider.OutputTextDelta:
		if out.Text != "" {
			o.printf("%s", out.Text)
			o.traj.Append(trajectory.Record{
				EventKind: "model_text",
				Provider:  o.provider.Name(),
				Text:      out.Text,
			})
		}

	case provider.OutputAnnotation:
		screenW, screenH, _, _ := o.driver.ScreenGeometry()
		scaled := scaleAnnotations(out.Annotations, screenW, screenH)
		_ = o.driver.Annotate(ctx, scaled)
		o.traj.Append(trajectory.Record{
			EventKind:   "annotation",
			Provider:    o.provider.Name(),
			Annotations: scaled,
		})
		if out.CallID != "" {
			_ = o.provider.SendToolResult(ctx, provider.ToolResult{
				CallID:      out.CallID,
				OK:          true,
				Message:     fmt.Sprintf("rendered %d annotations on screen overlay", len(scaled)),
				LatestFrame: o.LatestFrame(),
			})
		}

	case provider.OutputGUIAction:
		if out.Action == nil {
			return
		}
		o.executeGuardedAction(ctx, out.CallID, *out.Action)

	case provider.OutputGUIBatch:
		if out.Batch == nil || len(out.Batch.Steps) == 0 {
			return
		}
		o.executeGuardedBatch(ctx, out.CallID, *out.Batch)

	case provider.OutputInspectROI:
		if out.ROI == nil {
			return
		}
		o.executeInspectROI(ctx, out.CallID, *out.ROI)

	case provider.OutputTaskComplete:
		o.turnActive.Store(false)
		_ = o.driver.UpdateHUD(ctx, "✅ Task Complete • Ready", "streaming")
		o.printf("\n✅ [Task Complete] %s\n", out.Text)
		if out.CallID != "" {
			_ = o.provider.SendToolResult(ctx, provider.ToolResult{
				CallID:  out.CallID,
				OK:      true,
				Message: "task marked complete",
			})
		}

	case provider.OutputError:
		if out.Err != nil {
			o.printf("\n[model-error] %v\n", out.Err)
		}
	}
}

func (o *Orchestrator) executeGuardedAction(rootCtx context.Context, callID string, rawAct protocol.GUIActionSpec) {
	turnCtx := o.currentTurnContext(rootCtx)
	if turnCtx.Err() != nil {
		return
	}

	ok, summary, abortedByPreempt := o.runSingleStep(rootCtx, turnCtx, rawAct, 55*time.Millisecond)
	if abortedByPreempt || callID == "" {
		return
	}
	_ = o.provider.SendToolResult(rootCtx, provider.ToolResult{
		CallID:      callID,
		OK:          ok,
		Message:     summary,
		LatestFrame: o.LatestFrame(),
	})
}

// executeGuardedBatch executes a multi-step combo locally with zero intermediate cloud RTT, while guarding
// every step with <1ms hardware preemption, Two-Stage Safety Gate, and unexpected full-screen layout shift early-stop.
func (o *Orchestrator) executeGuardedBatch(rootCtx context.Context, callID string, batch protocol.GUIBatchSpec) {
	turnCtx := o.currentTurnContext(rootCtx)
	if turnCtx.Err() != nil {
		return
	}

	t0 := time.Now()
	stopOnShift := true
	if batch.StopOnLayoutShift != nil {
		stopOnShift = *batch.StopOnLayoutShift
	}

	var startSeq uint64
	if lf := o.LatestFrame(); lf != nil {
		startSeq = lf.Seq
	}

	var stepLogs []string
	allOK := true

	o.printf("\n⚡ [Batch Combo] executing %d-step pipeline locally...\n", len(batch.Steps))

	for idx, step := range batch.Steps {
		if turnCtx.Err() != nil {
			return
		}

		// Before subsequent click steps (idx >= 1), abort early if an unexpected full-screen transition / modal alert popped up!
		if idx >= 1 && stopOnShift && (step.Kind == "click" || step.Kind == "double_click" || step.Kind == "right_click") {
			if mutated, newSeq, ratio := o.hasMajorLayoutTransitionSince(startSeq); mutated {
				msg := fmt.Sprintf("early-stopped before step %d/%d: major UI transition detected at frame #%d (changed_ratio=%.2f); re-evaluate on fresh screen",
					idx+1, len(batch.Steps), newSeq, ratio)
				o.printf("   ↳ 🔄 [Batch Early-Stop] %s\n", msg)
				stepLogs = append(stepLogs, msg)
				break
			}
		}

		// Smart micro-settle between combo steps (eliminating 1~2s cloud RTT!)
		settle := 35 * time.Millisecond
		if step.Kind == "type" {
			settle = 15 * time.Millisecond
		}
		if idx == len(batch.Steps)-1 {
			settle = 55 * time.Millisecond // Let final UI frame settle before returning single ToolResult
		}
		if step.SettleMs != nil && *step.SettleMs >= 0 && *step.SettleMs <= 2000 {
			settle = time.Duration(*step.SettleMs) * time.Millisecond
		}

		// Within a planned combo (e.g. click input -> type), step 0's focus glow intentionally dirties the input tile,
		// so only apply raw pixel stale-guard against frames prior to the batch start for non-element_id clicks.
		if step.ElementID != nil {
			step.RefFrameSeq = 0
		}

		ok, summary, abortedByPreempt := o.runSingleStep(rootCtx, turnCtx, step, settle)
		if abortedByPreempt {
			return
		}
		stepLogs = append(stepLogs, fmt.Sprintf("step %d(%s): %s", idx+1, step.Kind, summary))
		if !ok {
			allOK = false
			break
		}
	}

	totalMs := float64(time.Since(t0).Nanoseconds()) / 1e6
	o.printf("⚡ [Batch Complete] %d/%d steps in %.1fms (0 intermediate cloud round-trips)\n",
		len(stepLogs), len(batch.Steps), totalMs)

	if callID == "" {
		return
	}
	_ = o.provider.SendToolResult(rootCtx, provider.ToolResult{
		CallID:      callID,
		OK:          allOK,
		Message:     fmt.Sprintf("batch(%d steps, %.1fms): %s", len(batch.Steps), totalMs, joinLogs(stepLogs)),
		LatestFrame: o.LatestFrame(),
	})
}

func (o *Orchestrator) hasMajorLayoutTransitionSince(sinceSeq uint64) (bool, uint64, float64) {
	if sinceSeq == 0 {
		return false, 0, 0
	}
	o.latestFrameMu.RLock()
	defer o.latestFrameMu.RUnlock()
	for _, f := range o.recentDiffFrames {
		// >= 38% of all 256 screen tiles mutated simultaneously indicates a window switch, page load, or large modal popup
		if f.Seq > sinceSeq && f.ChangedRatio >= 0.38 {
			return true, f.Seq, f.ChangedRatio
		}
	}
	return false, 0, 0
}

func joinLogs(items []string) string {
	out := ""
	for i, s := range items {
		if i > 0 {
			out += " | "
		}
		out += s
	}
	return out
}

func (o *Orchestrator) runSingleStep(
	rootCtx, turnCtx context.Context,
	rawAct protocol.GUIActionSpec,
	settle time.Duration,
) (ok bool, summary string, abortedByPreempt bool) {
	if turnCtx.Err() != nil {
		return false, "", true
	}

	screenW, screenH, _, _ := o.driver.ScreenGeometry()
	resolved := rawAct.ResolveLogicalCoords(screenW, screenH)

	// 0. Optimistic Concurrency Control: Stale-Coordinate Dirty-Tile Guard (for raw coordinate clicks without element_id)
	if o.EnableStaleGuard && resolved.ElementID == nil && resolved.RefFrameSeq > 0 && resolved.X != nil && resolved.Y != nil &&
		(resolved.Kind == "click" || resolved.Kind == "double_click" || resolved.Kind == "right_click") {
		if mutated, conflictSeq := o.CheckStaleTargetConflict(resolved.RefFrameSeq, *resolved.X, *resolved.Y, screenW, screenH); mutated {
			o.staleAbortCnt.Add(1)
			o.printf("\n🔄 [STALE-COORD GUARD] Aborted click @ (%.0f,%.0f): target tile mutated between frame #%d and #%d; feeding fresh frame for re-decision.\n",
				*resolved.X, *resolved.Y, resolved.RefFrameSeq, conflictSeq)
			f := false
			o.traj.Append(trajectory.Record{
				EventKind: "stale_coord_abort",
				Provider:  o.provider.Name(),
				FrameSeq:  conflictSeq,
				Action:    &resolved,
				ExecOK:    &f,
				Error:     fmt.Sprintf("target region mutated at frame #%d (planned on #%d)", conflictSeq, resolved.RefFrameSeq),
			})
			return false, fmt.Sprintf("STALE_COORDINATE_ABORT: UI region around target mutated at frame #%d after your decision on frame #%d. Re-locate target on the latest screen frame.", conflictSeq, resolved.RefFrameSeq), false
		}
	}

	// 1. Runtime Security Gate check (Two-Stage Tier-1 Fast Probe + optional Tier-2 Small-Model Monitor)
	assess := o.gate.EvaluateContext(turnCtx, resolved)
	switch assess.Decision {
	case safety.DecisionDeny:
		_ = o.driver.UpdateHUD(rootCtx, "🛑 Blocked High-Risk Action", "confirm")
		o.printf("\n🛑 [SAFETY GATE DENY] rule=%s reason=%s\n", assess.RuleID, assess.Reason)
		f := false
		o.traj.Append(trajectory.Record{
			EventKind: "safety_block",
			Provider:  o.provider.Name(),
			Action:    &resolved,
			Safety:    &assess,
			ExecOK:    &f,
		})
		return false, fmt.Sprintf("ACTION DENIED BY RUNTIME SAFETY GATE (%s): %s", assess.RuleID, assess.Reason), false

	case safety.DecisionConfirm:
		_ = o.driver.UpdateHUD(rootCtx, "⚠️ Confirm High-Risk Action on Screen", "confirm")
		if resolved.X != nil && resolved.Y != nil {
			w, h := 140.0, 52.0
			bx := *resolved.X - w/2
			by := *resolved.Y - h/2
			_ = o.driver.Annotate(rootCtx, []protocol.AnnotationSpec{{
				ID:    "safety-confirm-highlight",
				Kind:  "box",
				X:     bx,
				Y:     by,
				W:     &w,
				H:     &h,
				Label: "⚠️ Confirm: " + resolved.TargetLabel,
				Color: "#FF3B30",
				TTLMs: 15000,
			}})
		}

		approved := o.awaitDualChannelConfirm(rootCtx, turnCtx, resolved, assess)
		_ = o.driver.CancelConfirm(rootCtx)
		_ = o.driver.ClearAnnotations(rootCtx)

		if !approved {
			if turnCtx.Err() != nil {
				return false, "", true
			}
			_ = o.driver.UpdateHUD(rootCtx, "Niangao Active • Action Rejected", "streaming")
			f := false
			o.traj.Append(trajectory.Record{
				EventKind: "safety_block",
				Provider:  o.provider.Name(),
				Action:    &resolved,
				Safety:    &assess,
				ExecOK:    &f,
				Error:     "rejected by human operator",
			})
			return false, "User rejected high-risk action confirmation; do not retry without asking the user.", false
		}
	}

	// 2. Dispatch execution (element_id direct AXPress / localized AX snap / stamped CGEvent)
	if turnCtx.Err() != nil {
		return false, "", true
	}
	o.printf("▶ [Action] kind=%s target=%q", resolved.Kind, resolved.TargetLabel)
	if resolved.ElementID != nil {
		o.printf(" element=#%d", *resolved.ElementID)
	} else if resolved.X != nil && resolved.Y != nil {
		o.printf(" @ (%.0f, %.0f)", *resolved.X, *resolved.Y)
	}
	if resolved.Text != "" {
		o.printf(" text=%q", resolved.Text)
	}
	o.printf("\n")

	ev, err := o.driver.ExecuteAction(turnCtx, resolved)
	if turnCtx.Err() != nil {
		return false, "", true
	}
	execOK := (err == nil)
	errStr := ""
	if err != nil {
		errStr = err.Error()
	}

	o.traj.Append(trajectory.Record{
		EventKind:     "gui_action",
		Provider:      o.provider.Name(),
		Action:        &resolved,
		AXHit:         ev.AXHit,
		Safety:        &assess,
		ExecOK:        &execOK,
		ExecMethod:    ev.ExecutionMethod,
		ExecLatencyMs: ev.LatencyMs,
		Error:         errStr,
	})

	if (ev.ExecutionMethod == "ax_press" || ev.ExecutionMethod == "element_id_ax_press") && ev.AXHit != nil {
		o.printf("   ↳ [%s] %s %q actuated natively (0px physical cursor move, %.1fµs probe)\n",
			ev.ExecutionMethod, ev.AXHit.Role, ev.AXHit.Title, ev.AXHit.ProbeLatencyUs)
	} else if ev.AXHit != nil && ev.AXHit.Snapped {
		o.printf("   ↳ [AX-Snap] %s %q -> (%.0f,%.0f) in %.1fµs\n",
			ev.AXHit.Role, ev.AXHit.Title, ev.AXHit.ResolvedX, ev.AXHit.ResolvedY, ev.AXHit.ProbeLatencyUs)
	}

	if settle > 0 {
		select {
		case <-turnCtx.Done():
			return false, "", true
		case <-time.After(settle):
		}
	}

	msg := fmt.Sprintf("executed %s via %s in %.1fms", resolved.Kind, ev.ExecutionMethod, ev.LatencyMs)
	if ev.AXHit != nil {
		msg = fmt.Sprintf("%s [ax_role=%s ax_title=%q]", msg, ev.AXHit.Role, ev.AXHit.Title)
	}
	if !execOK {
		msg = fmt.Sprintf("execution failed: %s", errStr)
	}
	return execOK, msg, false
}

func (o *Orchestrator) awaitDualChannelConfirm(rootCtx, turnCtx context.Context, act protocol.GUIActionSpec, assess safety.Assessment) bool {
	promptID := fmt.Sprintf("confirm-%d", time.Now().UnixNano())
	summary := fmt.Sprintf("%s %q", act.Kind, act.TargetLabel)
	if act.Text != "" {
		summary += fmt.Sprintf(" (%q)", act.Text)
	}

	// Drain any stale confirm replies before issuing the new on-screen floating confirmation card
	for {
		select {
		case <-o.driver.ConfirmReplies:
		default:
			goto drained
		}
	}
drained:
	_ = o.driver.PromptConfirm(rootCtx, protocol.ConfirmPromptSpec{
		PromptID:      promptID,
		RuleID:        assess.RuleID,
		Reason:        assess.Reason,
		ActionSummary: summary,
	})

	waitCtx, cancelWait := context.WithCancel(turnCtx)
	defer cancelWait()

	termCh := make(chan bool, 1)
	if o.confirm != nil {
		go func() {
			if ok, err := o.confirm(waitCtx, act, assess); err == nil {
				termCh <- ok
			}
		}()
	}

	for {
		select {
		case <-turnCtx.Done():
			return false
		case ok := <-termCh:
			return ok
		case ev := <-o.driver.ConfirmReplies:
			if (ev.PromptID == "" || ev.PromptID == promptID) && ev.Approved != nil {
				return *ev.Approved
			}
		}
	}
}

func (o *Orchestrator) executeInspectROI(rootCtx context.Context, callID string, rawReq protocol.ROICropRequest) {
	turnCtx := o.currentTurnContext(rootCtx)
	if turnCtx.Err() != nil {
		return
	}

	screenW, screenH, _, _ := o.driver.ScreenGeometry()
	resolved := rawReq.ResolveLogicalCoords(screenW, screenH)

	crop, err := o.driver.CropROI(turnCtx, resolved)
	if err != nil || crop == nil {
		errMsg := "ROI crop unavailable"
		if err != nil {
			errMsg = err.Error()
		}
		if callID != "" {
			_ = o.provider.SendToolResult(rootCtx, provider.ToolResult{
				CallID:  callID,
				OK:      false,
				Message: errMsg,
			})
		}
		return
	}

	// Convert cropped logical rect back to normalized [0..1000] coordinates so the VLM maps close-up targets accurately!
	nx0 := (crop.LogicalRect.X / float64(screenW)) * 1000.0
	ny0 := (crop.LogicalRect.Y / float64(screenH)) * 1000.0
	nx1 := ((crop.LogicalRect.X + crop.LogicalRect.W) / float64(screenW)) * 1000.0
	ny1 := ((crop.LogicalRect.Y + crop.LogicalRect.H) / float64(screenH)) * 1000.0

	o.printf("\n🔍 [Retina ROI Crop] %dx%d px close-up covering norm1000 [%.0f..%.0f, %.0f..%.0f]\n",
		crop.PixelWidth, crop.PixelHeight, nx0, nx1, ny0, ny1)

	if callID != "" {
		_ = o.provider.SendToolResult(rootCtx, provider.ToolResult{
			CallID: callID,
			OK:     true,
			Message: fmt.Sprintf("cropped %dx%d px Retina close-up covering global norm1000 X=[%.1f, %.1f], Y=[%.1f, %.1f]",
				crop.PixelWidth, crop.PixelHeight, nx0, nx1, ny0, ny1),
			ROICrop: crop,
		})
	}
}

func (o *Orchestrator) replaceTurnContext(parent context.Context) context.Context {
	o.turnMu.Lock()
	defer o.turnMu.Unlock()
	if o.turnCancel != nil {
		o.turnCancel()
	}
	o.turnEpoch.Add(1)
	ctx, cancel := context.WithCancel(parent)
	o.turnCtx = ctx
	o.turnCancel = cancel
	o.turnActive.Store(true)
	return ctx
}

func (o *Orchestrator) currentTurnContext(fallback context.Context) context.Context {
	o.turnMu.Lock()
	defer o.turnMu.Unlock()
	if o.turnCtx != nil {
		return o.turnCtx
	}
	ctx, cancel := context.WithCancel(fallback)
	o.turnCtx = ctx
	o.turnCancel = cancel
	return ctx
}

func (o *Orchestrator) cancelActiveTurn() {
	o.turnMu.Lock()
	cancel := o.turnCancel
	o.turnMu.Unlock()
	o.turnActive.Store(false)
	if cancel != nil {
		cancel()
	}
}

func (o *Orchestrator) printf(format string, args ...any) {
	if o.logOut != nil {
		o.logMu.Lock()
		_, _ = fmt.Fprintf(o.logOut, format, args...)
		o.logMu.Unlock()
	}
}

func scaleAnnotations(anns []protocol.AnnotationSpec, screenW, screenH int) []protocol.AnnotationSpec {
	if screenW <= 0 || screenH <= 0 {
		return anns
	}
	out := make([]protocol.AnnotationSpec, len(anns))
	for i, a := range anns {
		cp := a
		cp.X = (a.X / 1000.0) * float64(screenW)
		cp.Y = (a.Y / 1000.0) * float64(screenH)
		if a.W != nil {
			v := (*a.W / 1000.0) * float64(screenW)
			cp.W = &v
		}
		if a.H != nil {
			v := (*a.H / 1000.0) * float64(screenH)
			cp.H = &v
		}
		if a.ToX != nil {
			v := (*a.ToX / 1000.0) * float64(screenW)
			cp.ToX = &v
		}
		if a.ToY != nil {
			v := (*a.ToY / 1000.0) * float64(screenH)
			cp.ToY = &v
		}
		out[i] = cp
	}
	return out
}
