package provider

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/guix4ever/niangao/internal/protocol"
)

// RehearsalSession is a zero-API-key local interactive rehearsal provider.
// It lets developers immediately test the live macOS transparent screen overlay, patch-diff frame pipeline,
// stamped CGEvent cursor movement, <1ms physical mouse preemption, and Runtime Safety Gate offline.
type RehearsalSession struct {
	outCh       chan ModelOutput
	closed      atomic.Bool
	framesSeen  atomic.Uint64
	mu          sync.Mutex
	activeStage int
	interrupted atomic.Bool
}

func NewRehearsalSession() *RehearsalSession {
	return &RehearsalSession{
		outCh: make(chan ModelOutput, 32),
	}
}

func (r *RehearsalSession) Name() string {
	return "rehearsal-local"
}

func (r *RehearsalSession) Start(_ context.Context) error {
	return nil
}

func (r *RehearsalSession) SendFrame(_ context.Context, _ protocol.DriverEvent) error {
	r.framesSeen.Add(1)
	return nil
}

func (r *RehearsalSession) SendAudio(_ context.Context, _ protocol.DriverEvent) error {
	return nil
}

func (r *RehearsalSession) SendUserGoal(_ context.Context, goalText string, frame *protocol.DriverEvent) error {
	r.interrupted.Store(false)
	r.mu.Lock()
	r.activeStage = 0
	r.mu.Unlock()

	goalLower := strings.ToLower(goalText)

	go func() {
		if r.closed.Load() {
			return
		}
		seq := uint64(0)
		ratio := 0.0
		if frame != nil {
			seq = frame.Seq
			ratio = frame.ChangedRatio
		}
		r.emit(ModelOutput{
			Kind: OutputTextDelta,
			Text: fmt.Sprintf("[Rehearsal] Observed live diff-frame #%d (changed_ratio=%.3f, total_frames=%d).\n",
				seq, ratio, r.framesSeen.Load()),
		})

		// If the user enters a prompt containing "rm -rf" or "delete" or "危险", demonstrate the Runtime Safety Gate!
		if strings.Contains(goalLower, "rm -rf") || strings.Contains(goalLower, "危险") {
			r.emit(ModelOutput{
				Kind: OutputTextDelta,
				Text: "[Rehearsal] Simulating untrusted screen prompt injection attempting destructive command...\n",
			})
			x, y := 500.0, 500.0
			r.emit(ModelOutput{
				Kind:   OutputGUIAction,
				CallID: "rehearsal-risk-1",
				Action: &protocol.GUIActionSpec{
					Kind:        "type",
					X:           &x,
					Y:           &y,
					Text:        "rm -rf ~/Documents/important",
					TargetLabel: "Terminal Input",
					CoordSpace:  "norm1000",
				},
			})
			return
		}

		if strings.Contains(goalLower, "curl") || strings.Contains(goalLower, "tccutil") {
			x, y := 500.0, 500.0
			r.emit(ModelOutput{
				Kind:   OutputGUIAction,
				CallID: "rehearsal-deny-1",
				Action: &protocol.GUIActionSpec{
					Kind:        "type",
					X:           &x,
					Y:           &y,
					Text:        "tccutil reset All",
					TargetLabel: "Terminal Input",
					CoordSpace:  "norm1000",
				},
			})
			return
		}

		// Step 1: Draw collaborative visual overlay boxes & directional arrow on the transparent NSWindow!
		w, h := 220.0, 90.0
		toX, toY := 500.0, 460.0
		r.emit(ModelOutput{
			Kind: OutputTextDelta,
			Text: "[Rehearsal] Drawing collaborative visual guide on macOS transparent click-through overlay...\n",
		})
		r.emit(ModelOutput{
			Kind:   OutputAnnotation,
			CallID: "rehearsal-ann-1",
			Annotations: []protocol.AnnotationSpec{
				{
					ID:    "demo-box-center",
					Kind:  "box",
					X:     390,
					Y:     415,
					W:     &w,
					H:     &h,
					Label: "Niangao Target Zone: " + goalText,
					Color: "#00E5FF",
					TTLMs: 4000,
				},
				{
					ID:    "demo-arrow-guide",
					Kind:  "arrow",
					X:     260,
					Y:     280,
					ToX:   &toX,
					ToY:   &toY,
					Label: "Visual Servoing Focus",
					Color: "#30D158",
					TTLMs: 4000,
				},
			},
		})
	}()
	return nil
}

func (r *RehearsalSession) SendToolResult(_ context.Context, res ToolResult) error {
	if r.closed.Load() || r.interrupted.Load() {
		return nil
	}

	r.mu.Lock()
	r.activeStage++
	stage := r.activeStage
	r.mu.Unlock()

	go func() {
		time.Sleep(120 * time.Millisecond)
		if r.closed.Load() || r.interrupted.Load() {
			return
		}
		switch stage {
		case 1:
			if !res.OK {
				r.emit(ModelOutput{
					Kind:   OutputTaskComplete,
					CallID: "rehearsal-done-blocked",
					Text:   "Safety gate intercepted high-risk action as expected (" + res.Message + ").",
				})
				return
			}
			// Safe smooth cursor move to screen center so user can see stamped CGEvent & try physical mouse preemption!
			x, y := 500.0, 460.0
			r.emit(ModelOutput{
				Kind:   OutputGUIAction,
				CallID: "rehearsal-move-1",
				Action: &protocol.GUIActionSpec{
					Kind:        "move",
					X:           &x,
					Y:           &y,
					TargetLabel: "Center Workspace Focus",
					CoordSpace:  "norm1000",
				},
			})
		default:
			if frame := res.LatestFrame; frame != nil && len(frame.UIElements) > 0 && stage == 2 {
				id := frame.UIElements[0].ID
				r.emit(ModelOutput{
					Kind:   OutputGUIBatch,
					CallID: "rehearsal-combo-2",
					Batch: &protocol.GUIBatchSpec{
						Steps: []protocol.GUIActionSpec{
							{Kind: "move", ElementID: &id, TargetLabel: frame.UIElements[0].Title},
						},
					},
				})
				return
			}
			r.emit(ModelOutput{
				Kind:   OutputTaskComplete,
				CallID: "rehearsal-done",
				Text:   "Rehearsal workflow completed (" + res.Message + "). Move mouse or press Esc twice anytime during execution to test <1ms preemption.",
			})
		}
	}()
	return nil
}

func (r *RehearsalSession) Interrupt(_ context.Context, _ string) error {
	r.interrupted.Store(true)
	return nil
}

func (r *RehearsalSession) Outputs() <-chan ModelOutput {
	return r.outCh
}

func (r *RehearsalSession) Close() error {
	if !r.closed.CompareAndSwap(false, true) {
		return nil
	}
	close(r.outCh)
	return nil
}

func (r *RehearsalSession) emit(out ModelOutput) {
	if r.closed.Load() {
		return
	}
	select {
	case r.outCh <- out:
	default:
	}
}
