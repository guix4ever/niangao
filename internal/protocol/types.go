package protocol

import (
	"fmt"
	"strings"
)

type DirtyRect struct {
	X int `json:"x"`
	Y int `json:"y"`
	W int `json:"w"`
	H int `json:"h"`
}

type PermissionStatus struct {
	ScreenRecording bool `json:"screen_recording"`
	Accessibility   bool `json:"accessibility"`
}

type LogicalRect struct {
	X float64 `json:"x"`
	Y float64 `json:"y"`
	W float64 `json:"w"`
	H float64 `json:"h"`
}

// WindowInfo describes an on-screen application window across macOS and Windows.
type WindowInfo struct {
	WindowID    uint32      `json:"window_id"`
	PID         int         `json:"pid"`
	AppName     string      `json:"app_name"`
	BundleOrExe string      `json:"bundle_or_exe,omitempty"`
	Title       string      `json:"title,omitempty"`
	Frame       LogicalRect `json:"frame"`
	IsFrontmost bool        `json:"is_frontmost"`
}

// AXHitInfo carries localized Accessibility / UIAutomation hit-testing, boundary-snapping & silent actuation metadata.
type AXHitInfo struct {
	Role              string       `json:"role"`
	Subrole           string       `json:"subrole,omitempty"`
	Title             string       `json:"title,omitempty"`
	Frame             *LogicalRect `json:"frame,omitempty"`
	Snapped           bool         `json:"snapped"`
	OriginalX         float64      `json:"original_x"`
	OriginalY         float64      `json:"original_y"`
	ResolvedX         float64      `json:"resolved_x"`
	ResolvedY         float64      `json:"resolved_y"`
	ProbeLatencyUs    float64      `json:"probe_latency_us"`
	AXActionPerformed *bool        `json:"ax_action_performed,omitempty"`
}

// VirtualCursorSpec controls the independent AI virtual pointer drawn on OverlayWindow without moving the physical HID cursor.
type VirtualCursorSpec struct {
	X          float64 `json:"x"`
	Y          float64 `json:"y"`
	Label      string  `json:"label,omitempty"`
	Color      string  `json:"color,omitempty"`
	Visible    *bool   `json:"visible,omitempty"`
	Pulse      *bool   `json:"pulse,omitempty"`
	CoordSpace string  `json:"coord_space,omitempty"` // "norm1000" | "pixel" | "logical"
}

func (vc VirtualCursorSpec) ResolveLogicalCoords(screenW, screenH int) VirtualCursorSpec {
	return vc.ResolveLogicalCoordsWithFrame(screenW, screenH, 0, 0)
}

func (vc VirtualCursorSpec) ResolveLogicalCoordsWithFrame(screenW, screenH, frameW, frameH int) VirtualCursorSpec {
	out := vc
	if screenW <= 0 || screenH <= 0 || out.CoordSpace == "logical" {
		out.CoordSpace = "logical"
		return out
	}
	if out.CoordSpace == "pixel" && frameW > 0 && frameH > 0 {
		out.X = clamp((out.X/float64(frameW))*float64(screenW), 0, float64(screenW-1))
		out.Y = clamp((out.Y/float64(frameH))*float64(screenH), 0, float64(screenH-1))
		out.CoordSpace = "logical"
		return out
	}
	out.X = clamp((out.X/1000.0)*float64(screenW), 0, float64(screenW-1))
	out.Y = clamp((out.Y/1000.0)*float64(screenH), 0, float64(screenH-1))
	out.CoordSpace = "logical"
	return out
}

// ROICropRequest asks the native driver to crop a high-resolution 2x patch centered around (X, Y).
type ROICropRequest struct {
	X          float64  `json:"x"`
	Y          float64  `json:"y"`
	W          *float64 `json:"w,omitempty"`
	H          *float64 `json:"h,omitempty"`
	Reason     string   `json:"reason,omitempty"`
	CoordSpace string   `json:"coord_space,omitempty"` // "norm1000" | "pixel" | "logical"
}

func (r ROICropRequest) ResolveLogicalCoords(screenW, screenH int) ROICropRequest {
	return r.ResolveLogicalCoordsWithFrame(screenW, screenH, 0, 0)
}

func (r ROICropRequest) ResolveLogicalCoordsWithFrame(screenW, screenH, frameW, frameH int) ROICropRequest {
	out := r
	if screenW <= 0 || screenH <= 0 || out.CoordSpace == "logical" {
		out.CoordSpace = "logical"
		return out
	}
	if out.CoordSpace == "pixel" && frameW > 0 && frameH > 0 {
		out.X = clamp((out.X/float64(frameW))*float64(screenW), 0, float64(screenW-1))
		out.Y = clamp((out.Y/float64(frameH))*float64(screenH), 0, float64(screenH-1))
		if out.W != nil {
			w := (*out.W / float64(frameW)) * float64(screenW)
			out.W = &w
		}
		if out.H != nil {
			h := (*out.H / float64(frameH)) * float64(screenH)
			out.H = &h
		}
		out.CoordSpace = "logical"
		return out
	}
	out.X = clamp((out.X/1000.0)*float64(screenW), 0, float64(screenW-1))
	out.Y = clamp((out.Y/1000.0)*float64(screenH), 0, float64(screenH-1))
	if out.W != nil {
		w := (*out.W / 1000.0) * float64(screenW)
		out.W = &w
	}
	if out.H != nil {
		h := (*out.H / 1000.0) * float64(screenH)
		out.H = &h
	}
	out.CoordSpace = "logical"
	return out
}

type ROICropResult struct {
	LogicalRect LogicalRect `json:"logical_rect"`
	PixelWidth  int         `json:"pixel_width"`
	PixelHeight int         `json:"pixel_height"`
	JPEGBase64  string      `json:"jpeg_base64"`
}

type ConfirmPromptSpec struct {
	PromptID      string `json:"prompt_id"`
	RuleID        string `json:"rule_id"`
	Reason        string `json:"reason"`
	ActionSummary string `json:"action_summary"`
}

type AnnotationSpec struct {
	ID       string   `json:"id"`
	Kind     string   `json:"kind"` // "box" | "point" | "arrow"
	X        float64  `json:"x"`
	Y        float64  `json:"y"`
	W        *float64 `json:"w,omitempty"`
	H        *float64 `json:"h,omitempty"`
	ToX      *float64 `json:"to_x,omitempty"`
	ToY      *float64 `json:"to_y,omitempty"`
	Label    string   `json:"label,omitempty"`
	Color    string   `json:"color,omitempty"`
	TTLMs    int      `json:"ttl_ms,omitempty"`
	WindowID *uint32  `json:"window_id,omitempty"`
}

// IndexedUIElement represents an actionable window control indexed by macOS AXUIElement or Windows UIAutomation.
type IndexedUIElement struct {
	ID    int         `json:"id"`
	Role  string      `json:"role"`
	Title string      `json:"title"`
	NormX int         `json:"norm_x"`
	NormY int         `json:"norm_y"`
	Frame LogicalRect `json:"frame"`
}

// FormatElementsForPrompt formats a compact Set-of-Marks text table (~10 tokens/item) for VLM grounding.
func FormatElementsForPrompt(elems []IndexedUIElement) string {
	if len(elems) == 0 {
		return ""
	}
	var sb strings.Builder
	sb.WriteString("[Interactive UI Elements — pass element_id for 100% accuracy & silent background click]\n")
	for _, e := range elems {
		fmt.Fprintf(&sb, "#%d [%s] %q @ norm(%d,%d)\n", e.ID, e.Role, e.Title, e.NormX, e.NormY)
	}
	return sb.String()
}

// FormatWindowsForPrompt formats visible windows concisely for agent selection & privacy scoping.
func FormatWindowsForPrompt(wins []WindowInfo) string {
	if len(wins) == 0 {
		return "(no visible windows returned)"
	}
	var sb strings.Builder
	sb.WriteString("[Visible Application Windows]\n")
	for _, w := range wins {
		front := ""
		if w.IsFrontmost {
			front = " *FRONT*"
		}
		fmt.Fprintf(&sb, "- win_id=%d pid=%d app=%q title=%q rect=(%.0f,%.0f,%.0fx%.0f)%s\n",
			w.WindowID, w.PID, w.AppName, w.Title, w.Frame.X, w.Frame.Y, w.Frame.W, w.Frame.H, front)
	}
	return sb.String()
}

type OCRTextMatch struct {
	Text       string      `json:"text"`
	Confidence float64     `json:"confidence"`
	CenterX    float64     `json:"center_x"`
	CenterY    float64     `json:"center_y"`
	Frame      LogicalRect `json:"frame"`
}

type GUIActionSpec struct {
	Kind           string   `json:"kind"` // "move" | "click" | "double_click" | "right_click" | "drag" | "type" | "key" | "scroll"
	ElementID      *int     `json:"element_id,omitempty"`
	TargetText     string   `json:"target_text,omitempty"` // Direct 1px on-device OCR targeting (Apple Vision / Windows.Media.Ocr)
	OCRIndex       *int     `json:"ocr_index,omitempty"`   // Optional 0-based match index when TargetText appears multiple times
	X              *float64 `json:"x,omitempty"`
	Y              *float64 `json:"y,omitempty"`
	ToX            *float64 `json:"to_x,omitempty"`
	ToY            *float64 `json:"to_y,omitempty"`
	Text           string   `json:"text,omitempty"`
	Key            string   `json:"key,omitempty"`
	Modifiers      []string `json:"modifiers,omitempty"`
	DeltaX         *int32   `json:"delta_x,omitempty"`
	DeltaY         *int32   `json:"delta_y,omitempty"`
	AXSnap         *bool    `json:"ax_snap,omitempty"`
	PreferAXAction *bool    `json:"prefer_ax_action,omitempty"`
	Background     *bool    `json:"background,omitempty"` // Prefer background silent delivery without stealing physical pointer/focus
	PhysicalMove   *bool    `json:"physical_move,omitempty"`
	SettleMs       *int     `json:"settle_ms,omitempty"`
	ExpectText     string   `json:"expect_text,omitempty"`

	TargetLabel string `json:"target_label,omitempty"`
	CoordSpace  string `json:"coord_space,omitempty"`   // "norm1000" (0..1000, default) | "pixel" (screenshot px) | "logical" (OS points)
	RefFrameSeq uint64 `json:"ref_frame_seq,omitempty"` // Frame sequence observed when planning this action
}

// GUIBatchSpec executes a deterministic multi-step combo in one local pipeline with zero intermediate RTT.
type GUIBatchSpec struct {
	Steps             []GUIActionSpec `json:"steps"`
	StopOnLayoutShift *bool           `json:"stop_on_layout_shift,omitempty"`
}

func (a GUIActionSpec) ResolveLogicalCoords(screenW, screenH int) GUIActionSpec {
	return a.ResolveLogicalCoordsWithFrame(screenW, screenH, 0, 0)
}

func (a GUIActionSpec) ResolveLogicalCoordsWithFrame(screenW, screenH, frameW, frameH int) GUIActionSpec {
	out := a
	if screenW <= 0 || screenH <= 0 || out.CoordSpace == "logical" {
		out.CoordSpace = "logical"
		return out
	}
	if out.CoordSpace == "pixel" && frameW > 0 && frameH > 0 {
		scaleX := func(v *float64) *float64 {
			if v == nil {
				return nil
			}
			res := clamp((*v/float64(frameW))*float64(screenW), 0, float64(screenW-1))
			return &res
		}
		scaleY := func(v *float64) *float64 {
			if v == nil {
				return nil
			}
			res := clamp((*v/float64(frameH))*float64(screenH), 0, float64(screenH-1))
			return &res
		}
		out.X = scaleX(out.X)
		out.Y = scaleY(out.Y)
		out.ToX = scaleX(out.ToX)
		out.ToY = scaleY(out.ToY)
		out.CoordSpace = "logical"
		return out
	}

	scaleX := func(v *float64) *float64 {
		if v == nil {
			return nil
		}
		res := clamp((*v/1000.0)*float64(screenW), 0, float64(screenW-1))
		return &res
	}
	scaleY := func(v *float64) *float64 {
		if v == nil {
			return nil
		}
		res := clamp((*v/1000.0)*float64(screenH), 0, float64(screenH-1))
		return &res
	}
	out.X = scaleX(out.X)
	out.Y = scaleY(out.Y)
	out.ToX = scaleX(out.ToX)
	out.ToY = scaleY(out.ToY)
	out.CoordSpace = "logical"
	return out
}

type DriverConfigSpec struct {
	FPS                     *int     `json:"fps,omitempty"`
	DiffThreshold           *float64 `json:"diff_threshold,omitempty"`
	JPEGQuality             *float64 `json:"jpeg_quality,omitempty"`
	MaxDimension            *int     `json:"max_dimension,omitempty"`
	HeartbeatMs             *int     `json:"heartbeat_ms,omitempty"`
	EnableMic               *bool    `json:"enable_mic,omitempty"`
	DryRun                  *bool    `json:"dry_run,omitempty"`
	ShowLauncher            *bool    `json:"show_launcher,omitempty"`
	DrawGrid                *bool    `json:"draw_grid,omitempty"`
	PrivacyApp              *string  `json:"privacy_app,omitempty"`       // Black out all pixels outside matching app's windows
	PrivacyWindowID         *uint32  `json:"privacy_window_id,omitempty"` // Black out all pixels outside specific window_id (0 clears)
	ClearPrivacy            *bool    `json:"clear_privacy,omitempty"`
	ForceSecureInputForTest *bool    `json:"force_secure_input_for_test,omitempty"`
}

type WindowMoveTestSpec struct {
	WindowID uint32  `json:"window_id"`
	DX       float64 `json:"dx"`
	DY       float64 `json:"dy"`
}

type DriverCommand struct {
	Cmd               string              `json:"cmd"`
	ReqID             string              `json:"req_id,omitempty"`
	Config            *DriverConfigSpec   `json:"config,omitempty"`
	Annotations       []AnnotationSpec    `json:"annotations,omitempty"`
	WindowMove        *WindowMoveTestSpec `json:"window_move,omitempty"`
	VirtualCursor     *VirtualCursorSpec  `json:"virtual_cursor,omitempty"`
	ROI               *ROICropRequest     `json:"roi,omitempty"`
	ConfirmPrompt     *ConfirmPromptSpec  `json:"confirm_prompt,omitempty"`
	SyntheticText     string              `json:"synthetic_text,omitempty"`
	SyntheticApproved *bool               `json:"synthetic_approved,omitempty"`
	OCRQuery          string              `json:"ocr_query,omitempty"`
	HUDText           string              `json:"hud_text,omitempty"`
	HUDState          string              `json:"hud_state,omitempty"`
	Action            *GUIActionSpec      `json:"action,omitempty"`
}

type DriverEvent struct {
	Type         string            `json:"type"` // "hello" | "frame" | "audio_chunk" | "preempted" | "user_goal" | "confirm_reply" | "action_result" | "pong" | "error"
	ReqID        string            `json:"req_id,omitempty"`
	TimestampMs  int64             `json:"timestamp_ms"`
	Platform     string            `json:"platform,omitempty"`    // "darwin" | "windows"
	OCRBackend   string            `json:"ocr_backend,omitempty"` // "apple_vision" | "windows_media_ocr"
	PrivacyScope string            `json:"privacy_scope,omitempty"`
	ScreenW      int               `json:"screen_width,omitempty"`
	ScreenH      int               `json:"screen_height,omitempty"`
	ScaleFactor  float64           `json:"scale_factor,omitempty"`
	Permissions  *PermissionStatus `json:"permissions,omitempty"`

	// frame
	Seq               uint64             `json:"seq,omitempty"`
	FrameW            int                `json:"frame_width,omitempty"`
	FrameH            int                `json:"frame_height,omitempty"`
	ChangedRatio      float64            `json:"changed_ratio,omitempty"`
	DirtyRects        []DirtyRect        `json:"dirty_rects,omitempty"`
	JPEGBase64        string             `json:"jpeg_base64,omitempty"`
	UIElements        []IndexedUIElement `json:"ui_elements,omitempty"`
	UIElementsDiff    string             `json:"ui_elements_diff,omitempty"`
	ActiveAnnotations []AnnotationSpec   `json:"active_annotations,omitempty"`

	// audio_chunk
	SampleRate  int    `json:"sample_rate,omitempty"`
	PCM16Base64 string `json:"pcm16_base64,omitempty"`

	// preempted
	Reason            string  `json:"reason,omitempty"`
	CursorX           float64 `json:"cursor_x,omitempty"`
	CursorY           float64 `json:"cursor_y,omitempty"`
	ReleasedModifiers *bool   `json:"released_modifiers,omitempty"`

	// floating panel user_goal / confirm_reply
	Text     string `json:"text,omitempty"`
	PromptID string `json:"prompt_id,omitempty"`
	Approved *bool  `json:"approved,omitempty"`

	// action_result / list_windows / ax_probe / virtual_cursor / crop_roi / error
	OK              *bool              `json:"ok,omitempty"`
	Error           string             `json:"error,omitempty"`
	LatencyMs       float64            `json:"latency_ms,omitempty"`
	ExecutionMethod string             `json:"execution_method,omitempty"`
	AXHit           *AXHitInfo         `json:"ax_hit,omitempty"`
	VirtualCursor   *VirtualCursorSpec `json:"virtual_cursor,omitempty"`
	ROICrop         *ROICropResult     `json:"roi_crop,omitempty"`
	OCRMatches      []OCRTextMatch     `json:"ocr_matches,omitempty"`
	Windows         []WindowInfo       `json:"windows,omitempty"`
}

func clamp(v, lo, hi float64) float64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}
