package provider

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/guix4ever/niangao/internal/protocol"
)

type OpenAICompatConfig struct {
	BaseURL  string // e.g. "https://api.openai.com/v1" or "https://ark.cn-beijing.volces.com/api/v3"
	APIKey   string
	Model    string // e.g. "gpt-4.1" or vision-language model ID
	MaxSteps int
}

// OpenAICompatSession implements fast frame-diff closed-loop visual servoing over any OpenAI / Volcengine Ark
// compatible SSE streaming `/chat/completions` endpoint.
type OpenAICompatSession struct {
	cfg        OpenAICompatConfig
	httpClient *http.Client
	outCh      chan ModelOutput
	closed     atomic.Bool

	mu          sync.Mutex
	stepWG      sync.WaitGroup
	history     []map[string]any
	latestFrame *protocol.DriverEvent
	reqCancel   context.CancelFunc
	stepCount   int
}

func NewOpenAICompatSession(cfg OpenAICompatConfig) *OpenAICompatSession {
	if cfg.BaseURL == "" {
		cfg.BaseURL = "https://api.openai.com/v1"
	}
	cfg.BaseURL = strings.TrimRight(cfg.BaseURL, "/")
	if cfg.Model == "" {
		cfg.Model = "gpt-4.1"
	}
	if cfg.MaxSteps <= 0 {
		cfg.MaxSteps = 25
	}
	return &OpenAICompatSession{
		cfg: cfg,
		httpClient: &http.Client{
			Timeout: 90 * time.Second,
		},
		outCh: make(chan ModelOutput, 64),
	}
}

func (s *OpenAICompatSession) Name() string {
	return "openai-compat(" + s.cfg.Model + ")"
}

func (s *OpenAICompatSession) Start(_ context.Context) error {
	if s.cfg.APIKey == "" {
		return errors.New("OPENAI_API_KEY (or NIANGAO_API_KEY) is required for openai-compat provider")
	}
	s.mu.Lock()
	s.history = []map[string]any{
		{"role": "system", "content": SystemPrompt},
	}
	s.mu.Unlock()
	return nil
}

func (s *OpenAICompatSession) SendFrame(_ context.Context, frame protocol.DriverEvent) error {
	s.mu.Lock()
	cp := frame
	s.latestFrame = &cp
	s.mu.Unlock()
	return nil
}

func (s *OpenAICompatSession) SendAudio(_ context.Context, _ protocol.DriverEvent) error {
	return nil
}

func (s *OpenAICompatSession) SendUserGoal(ctx context.Context, goalText string, latestFrame *protocol.DriverEvent) error {
	s.abortInFlight()

	s.mu.Lock()
	if latestFrame != nil {
		cp := *latestFrame
		s.latestFrame = &cp
	}
	frame := s.latestFrame
	s.stepCount = 0

	promptText := goalText
	if frame != nil && len(frame.UIElements) > 0 {
		promptText += "\n\n" + protocol.FormatElementsForPrompt(frame.UIElements)
	}
	contentParts := []map[string]any{
		{"type": "text", "text": promptText},
	}
	if frame != nil && frame.JPEGBase64 != "" {
		contentParts = append(contentParts, map[string]any{
			"type": "image_url",
			"image_url": map[string]any{
				"url":    "data:image/jpeg;base64," + frame.JPEGBase64,
				"detail": "high",
			},
		})
	}
	s.history = append(s.history, map[string]any{
		"role":    "user",
		"content": contentParts,
	})
	s.trimImageHistoryLocked(3) // Keep only 3 most recent screenshots in context window to keep TTFT ultra-low!
	reqCtx, cancel := context.WithCancel(ctx)
	s.reqCancel = cancel
	s.stepWG.Add(1)
	s.mu.Unlock()

	go func() {
		defer s.stepWG.Done()
		s.streamOneStep(reqCtx)
	}()
	return nil
}

func (s *OpenAICompatSession) SendToolResult(ctx context.Context, res ToolResult) error {
	if s.closed.Load() {
		return nil
	}
	s.mu.Lock()
	if res.LatestFrame != nil {
		cp := *res.LatestFrame
		s.latestFrame = &cp
	}
	s.history = append(s.history, map[string]any{
		"role":         "tool",
		"tool_call_id": res.CallID,
		"content":      fmt.Sprintf(`{"ok":%v,"message":%q}`, res.OK, res.Message),
	})

	// Closed-loop visual servoing: attach the fresh post-action diff frame for the next step
	s.stepCount++
	if s.stepCount >= s.cfg.MaxSteps {
		s.mu.Unlock()
		s.outCh <- ModelOutput{Kind: OutputTextDelta, Text: "\n[Reached max steps limit; pausing for user check-in]\n"}
		return nil
	}

	if res.ROICrop != nil && res.ROICrop.JPEGBase64 != "" {
		s.history = append(s.history, map[string]any{
			"role": "user",
			"content": []map[string]any{
				{"type": "text", "text": fmt.Sprintf("[Retina 2x High-Res ROI Close-Up: %s]", res.Message)},
				{
					"type": "image_url",
					"image_url": map[string]any{
						"url":    "data:image/jpeg;base64," + res.ROICrop.JPEGBase64,
						"detail": "high",
					},
				},
			},
		})
	} else if s.latestFrame != nil && s.latestFrame.JPEGBase64 != "" {
		obsHeader := fmt.Sprintf("[Screen observation after step %d (seq=%d, changed_ratio=%.3f)]", s.stepCount, s.latestFrame.Seq, s.latestFrame.ChangedRatio)
		if s.latestFrame.UIElementsDiff != "" {
			obsHeader += "\n" + s.latestFrame.UIElementsDiff
		} else if len(s.latestFrame.UIElements) > 0 {
			obsHeader += "\n" + protocol.FormatElementsForPrompt(s.latestFrame.UIElements)
		}
		s.history = append(s.history, map[string]any{
			"role": "user",
			"content": []map[string]any{
				{"type": "text", "text": obsHeader},
				{
					"type": "image_url",
					"image_url": map[string]any{
						"url":    "data:image/jpeg;base64," + s.latestFrame.JPEGBase64,
						"detail": "high",
					},
				},
			},
		})
	}
	s.trimImageHistoryLocked(3)
	reqCtx, cancel := context.WithCancel(ctx)
	s.reqCancel = cancel
	s.stepWG.Add(1)
	s.mu.Unlock()

	go func() {
		defer s.stepWG.Done()
		s.streamOneStep(reqCtx)
	}()
	return nil
}

func (s *OpenAICompatSession) Interrupt(_ context.Context, reason string) error {
	s.abortInFlight()
	s.mu.Lock()
	s.history = append(s.history, map[string]any{
		"role":    "user",
		"content": "[HUMAN OVERRIDE: Operator preempted control (" + reason + "). Stop and await next instruction.]",
	})
	s.mu.Unlock()
	return nil
}

func (s *OpenAICompatSession) Outputs() <-chan ModelOutput {
	return s.outCh
}

func (s *OpenAICompatSession) Close() error {
	if !s.closed.CompareAndSwap(false, true) {
		return nil
	}
	s.abortInFlight()
	s.stepWG.Wait()
	close(s.outCh)
	return nil
}

func (s *OpenAICompatSession) abortInFlight() {
	s.mu.Lock()
	cancel := s.reqCancel
	s.reqCancel = nil
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// trimImageHistoryLocked strips base64 image_url blocks from older history turns beyond `keepRecentImages`
// so context size and Prefill TTFT stay flat across 20+ continuous desktop steps.
func (s *OpenAICompatSession) trimImageHistoryLocked(keepRecentImages int) {
	seen := 0
	for i := len(s.history) - 1; i >= 0; i-- {
		parts, ok := s.history[i]["content"].([]map[string]any)
		if !ok {
			continue
		}
		hasImg := false
		for _, p := range parts {
			if p["type"] == "image_url" {
				hasImg = true
				break
			}
		}
		if !hasImg {
			continue
		}
		seen++
		if seen > keepRecentImages {
			filtered := make([]map[string]any, 0, len(parts))
			for _, p := range parts {
				if p["type"] != "image_url" {
					filtered = append(filtered, p)
				}
			}
			filtered = append(filtered, map[string]any{"type": "text", "text": "[historical frame pruned from KV window]"})
			s.history[i]["content"] = filtered
		}
	}
}

type partialToolCall struct {
	ID   string
	Name string
	Args strings.Builder
}

func (s *OpenAICompatSession) streamOneStep(ctx context.Context) {
	s.mu.Lock()
	msgsCopy := make([]map[string]any, len(s.history))
	copy(msgsCopy, s.history)
	var stepRefSeq uint64
	if s.latestFrame != nil {
		stepRefSeq = s.latestFrame.Seq
	}
	s.mu.Unlock()

	reqBody := map[string]any{
		"model":       s.cfg.Model,
		"messages":    msgsCopy,
		"tools":       OpenAITools(),
		"tool_choice": "auto",
		"temperature": 0.2,
		"stream":      true,
	}
	bodyBytes, err := json.Marshal(reqBody)
	if err != nil {
		return
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.cfg.BaseURL+"/chat/completions", bytes.NewReader(bodyBytes))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+s.cfg.APIKey)

	resp, err := s.httpClient.Do(req)
	if err != nil {
		if ctx.Err() == nil && !s.closed.Load() {
			s.outCh <- ModelOutput{Kind: OutputError, Err: err}
		}
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 {
		errPayload, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		if !s.closed.Load() {
			s.outCh <- ModelOutput{
				Kind: OutputError,
				Err:  fmt.Errorf("HTTP %d from %s: %s", resp.StatusCode, s.cfg.BaseURL, strings.TrimSpace(string(errPayload))),
			}
		}
		return
	}

	var textAcc strings.Builder
	toolMap := make(map[int]*partialToolCall)
	var toolOrder []int

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 64*1024), 2*1024*1024)

	for scanner.Scan() {
		if ctx.Err() != nil {
			return
		}
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		dataStr := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if dataStr == "[DONE]" {
			break
		}

		var chunk struct {
			Choices []struct {
				Delta struct {
					Content   string `json:"content"`
					ToolCalls []struct {
						Index    int    `json:"index"`
						ID       string `json:"id"`
						Function struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"delta"`
			} `json:"choices"`
		}
		if err := json.Unmarshal([]byte(dataStr), &chunk); err != nil || len(chunk.Choices) == 0 {
			continue
		}

		delta := chunk.Choices[0].Delta
		if delta.Content != "" {
			textAcc.WriteString(delta.Content)
			if !s.closed.Load() {
				s.outCh <- ModelOutput{Kind: OutputTextDelta, Text: delta.Content}
			}
		}

		for _, tc := range delta.ToolCalls {
			entry, exists := toolMap[tc.Index]
			if !exists {
				entry = &partialToolCall{}
				toolMap[tc.Index] = entry
				toolOrder = append(toolOrder, tc.Index)
			}
			if tc.ID != "" {
				entry.ID = tc.ID
			}
			if tc.Function.Name != "" {
				entry.Name = tc.Function.Name
			}
			if tc.Function.Arguments != "" {
				entry.Args.WriteString(tc.Function.Arguments)
			}
		}
	}

	if ctx.Err() != nil || s.closed.Load() {
		return
	}

	// Commit assistant turn to conversation history
	assistantMsg := map[string]any{
		"role": "assistant",
	}
	if textAcc.Len() > 0 {
		assistantMsg["content"] = textAcc.String()
	}
	if len(toolOrder) > 0 {
		rawTCs := make([]map[string]any, 0, len(toolOrder))
		for _, idx := range toolOrder {
			tc := toolMap[idx]
			if tc.ID == "" {
				tc.ID = fmt.Sprintf("call_%d_%d", time.Now().UnixNano(), idx)
			}
			rawTCs = append(rawTCs, map[string]any{
				"id":   tc.ID,
				"type": "function",
				"function": map[string]any{
					"name":      tc.Name,
					"arguments": tc.Args.String(),
				},
			})
		}
		assistantMsg["tool_calls"] = rawTCs
	}

	s.mu.Lock()
	s.history = append(s.history, assistantMsg)
	s.mu.Unlock()

	// Dispatch parsed tool calls to Orchestrator
	for _, idx := range toolOrder {
		tc := toolMap[idx]
		out, err := ParseToolCall(tc.ID, tc.Name, []byte(tc.Args.String()))
		if err != nil {
			s.outCh <- ModelOutput{Kind: OutputError, Err: err}
			continue
		}
		if out.Action != nil && out.Action.RefFrameSeq == 0 {
			out.Action.RefFrameSeq = stepRefSeq
		}
		if out.Batch != nil {
			for i := range out.Batch.Steps {
				if out.Batch.Steps[i].RefFrameSeq == 0 {
					out.Batch.Steps[i].RefFrameSeq = stepRefSeq
				}
			}
		}
		s.outCh <- out
	}
}
