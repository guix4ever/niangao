package provider

import (
	"encoding/json"
	"fmt"

	"github.com/guix4ever/niangao/internal/protocol"
)

func OpenAITools() []map[string]any {
	decls := rawFunctionDeclarations()
	out := make([]map[string]any, 0, len(decls))
	for _, d := range decls {
		out = append(out, map[string]any{
			"type":     "function",
			"function": d,
		})
	}
	return out
}

func GeminiFunctionDeclarations() []map[string]any {
	return rawFunctionDeclarations()
}

func guiActionStepProperties() map[string]any {
	return map[string]any{
		"kind": map[string]any{
			"type":        "string",
			"enum":        []string{"move", "click", "double_click", "right_click", "drag", "type", "key", "scroll"},
			"description": "GUI action primitive to perform.",
		},
		"target_label": map[string]any{
			"type":        "string",
			"description": "Human-readable name of the UI control being targeted.",
		},
		"element_id": map[string]any{
			"type":        "integer",
			"description": "Preferred: #id from [Frontmost Window Interactive Elements] for 100% exact targeting without pixel guessing.",
		},
		"x": map[string]any{
			"type":        "number",
			"description": "Fallback normalized X in [0, 1000] when element_id is unavailable.",
		},
		"y": map[string]any{
			"type":        "number",
			"description": "Fallback normalized Y in [0, 1000] when element_id is unavailable.",
		},
		"to_x": map[string]any{
			"type":        "number",
			"description": "Destination normalized X in [0, 1000] for drag.",
		},
		"to_y": map[string]any{
			"type":        "number",
			"description": "Destination normalized Y in [0, 1000] for drag.",
		},
		"text": map[string]any{
			"type":        "string",
			"description": "Text string to type when kind='type'.",
		},
		"key": map[string]any{
			"type":        "string",
			"description": "Key name when kind='key' (e.g. 'return', 'tab', 'space', 'escape', 'c', 'v').",
		},
		"modifiers": map[string]any{
			"type":        "array",
			"items":       map[string]any{"type": "string"},
			"description": "Optional modifier keys for kind='key': 'cmd', 'shift', 'alt', 'ctrl'.",
		},
		"delta_y": map[string]any{
			"type":        "integer",
			"description": "Vertical scroll lines when kind='scroll'.",
		},
		"settle_ms": map[string]any{
			"type":        "integer",
			"description": "Optional pause in ms after this step inside gui_batch (default 35ms).",
		},
	}
}

func rawFunctionDeclarations() []map[string]any {
	return []map[string]any{
		{
			"name":        "gui_action",
			"description": "Execute a single atomic mouse or keyboard action. Prefer passing element_id from the indexed element list.",
			"parameters": map[string]any{
				"type":       "object",
				"properties": guiActionStepProperties(),
				"required":   []string{"kind", "target_label"},
			},
		},
		{
			"name":        "gui_batch",
			"description": "Execute a predictable multi-step combo (2..6 steps, e.g. click search box #1 -> type query -> key 'return') locally at native speed with zero intermediate cloud latency.",
			"parameters": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"steps": map[string]any{
						"type": "array",
						"items": map[string]any{
							"type":       "object",
							"properties": guiActionStepProperties(),
							"required":   []string{"kind", "target_label"},
						},
					},
				},
				"required": []string{"steps"},
			},
		},
		{
			"name":        "annotate_screen",
			"description": "Draw visual boxes, arrows, or point highlights on the user's transparent macOS overlay without clicking.",
			"parameters": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"annotations": map[string]any{
						"type": "array",
						"items": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"id":     map[string]any{"type": "string"},
								"kind":   map[string]any{"type": "string", "enum": []string{"box", "point", "arrow"}},
								"x":      map[string]any{"type": "number"},
								"y":      map[string]any{"type": "number"},
								"w":      map[string]any{"type": "number"},
								"h":      map[string]any{"type": "number"},
								"to_x":   map[string]any{"type": "number"},
								"to_y":   map[string]any{"type": "number"},
								"label":  map[string]any{"type": "string"},
								"color":  map[string]any{"type": "string"},
								"ttl_ms": map[string]any{"type": "integer"},
							},
							"required": []string{"id", "kind", "x", "y"},
						},
					},
				},
				"required": []string{"annotations"},
			},
		},
		{
			"name":        "inspect_region",
			"description": "Crop a crisp native Retina 2x high-resolution close-up around normalized (x, y) in [0, 1000] to read small text, code lines, or dense UI icons clearly.",
			"parameters": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"x":      map[string]any{"type": "number"},
					"y":      map[string]any{"type": "number"},
					"w":      map[string]any{"type": "number"},
					"h":      map[string]any{"type": "number"},
					"reason": map[string]any{"type": "string"},
				},
				"required": []string{"x", "y"},
			},
		},
		{
			"name":        "task_complete",
			"description": "Signal that the user's current desktop goal is complete.",
			"parameters": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"summary": map[string]any{"type": "string"},
				},
				"required": []string{"summary"},
			},
		},
	}
}

func ParseToolCall(callID, name string, rawArgs []byte) (ModelOutput, error) {
	switch name {
	case "gui_action":
		var act protocol.GUIActionSpec
		if err := json.Unmarshal(rawArgs, &act); err != nil {
			return ModelOutput{}, fmt.Errorf("invalid gui_action args: %w", err)
		}
		if act.CoordSpace == "" {
			act.CoordSpace = "norm1000"
		}
		return ModelOutput{
			Kind:   OutputGUIAction,
			CallID: callID,
			Action: &act,
		}, nil

	case "gui_batch":
		var batch protocol.GUIBatchSpec
		if err := json.Unmarshal(rawArgs, &batch); err != nil {
			return ModelOutput{}, fmt.Errorf("invalid gui_batch args: %w", err)
		}
		for i := range batch.Steps {
			if batch.Steps[i].CoordSpace == "" {
				batch.Steps[i].CoordSpace = "norm1000"
			}
		}
		return ModelOutput{
			Kind:   OutputGUIBatch,
			CallID: callID,
			Batch:  &batch,
		}, nil

	case "annotate_screen":
		var wrapper struct {
			Annotations []protocol.AnnotationSpec `json:"annotations"`
		}
		if err := json.Unmarshal(rawArgs, &wrapper); err != nil {
			return ModelOutput{}, fmt.Errorf("invalid annotate_screen args: %w", err)
		}
		for i := range wrapper.Annotations {
			if wrapper.Annotations[i].TTLMs <= 0 {
				wrapper.Annotations[i].TTLMs = 3000
			}
		}
		return ModelOutput{
			Kind:        OutputAnnotation,
			CallID:      callID,
			Annotations: wrapper.Annotations,
		}, nil

	case "inspect_region":
		var req protocol.ROICropRequest
		if err := json.Unmarshal(rawArgs, &req); err != nil {
			return ModelOutput{}, fmt.Errorf("invalid inspect_region args: %w", err)
		}
		if req.CoordSpace == "" {
			req.CoordSpace = "norm1000"
		}
		return ModelOutput{
			Kind:   OutputInspectROI,
			CallID: callID,
			ROI:    &req,
		}, nil

	case "task_complete":
		var payload struct {
			Summary string `json:"summary"`
		}
		_ = json.Unmarshal(rawArgs, &payload)
		return ModelOutput{
			Kind:   OutputTaskComplete,
			CallID: callID,
			Text:   payload.Summary,
		}, nil

	default:
		return ModelOutput{}, fmt.Errorf("unknown tool call %q", name)
	}
}
