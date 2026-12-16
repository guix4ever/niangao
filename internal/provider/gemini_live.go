package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/guix4ever/niangao/internal/protocol"
	"github.com/guix4ever/niangao/internal/ws"
)

type GeminiLiveConfig struct {
	APIKey string
	Model  string // e.g. "models/gemini-2.5-flash"
	WSURL  string // optional override for enterprise gateway or unit tests
}

// GeminiLiveSession implements full-duplex continuous multimodal streaming via Gemini Live WebSocket BidiGenerateContent.
// Desktop diff-filtered JPEG frames and 16kHz PCM audio chunks stream continuously in real time without turn blocking.
type GeminiLiveSession struct {
	cfg     GeminiLiveConfig
	conn    *ws.Conn
	outCh   chan ModelOutput
	closed  atomic.Bool
	writeMu sync.Mutex
}

func NewGeminiLiveSession(cfg GeminiLiveConfig) *GeminiLiveSession {
	if cfg.Model == "" {
		cfg.Model = "models/gemini-2.5-flash"
	}
	if !strings.HasPrefix(cfg.Model, "models/") {
		cfg.Model = "models/" + cfg.Model
	}
	return &GeminiLiveSession{
		cfg:   cfg,
		outCh: make(chan ModelOutput, 64),
	}
}

func (s *GeminiLiveSession) Name() string {
	return "gemini-live(" + s.cfg.Model + ")"
}

func (s *GeminiLiveSession) Start(ctx context.Context) error {
	wsURL := s.cfg.WSURL
	if wsURL == "" {
		if s.cfg.APIKey == "" {
			return errors.New("GEMINI_API_KEY is required for gemini-live provider")
		}
		wsURL = "wss://generativelanguage.googleapis.com/ws/google.ai.generativelanguage.v1beta.GenerativeService.BidiGenerateContent?key=" + s.cfg.APIKey
	}

	conn, err := ws.Dial(ctx, wsURL, nil)
	if err != nil {
		return fmt.Errorf("gemini-live websocket dial failed: %w", err)
	}
	s.conn = conn

	// Send BidiGenerateContent setup handshake
	setupMsg := map[string]any{
		"setup": map[string]any{
			"model": s.cfg.Model,
			"generationConfig": map[string]any{
				"responseModalities": []string{"TEXT"},
				"temperature":        0.2,
			},
			"systemInstruction": map[string]any{
				"parts": []map[string]any{
					{"text": SystemPrompt},
				},
			},
			"tools": []map[string]any{
				{"functionDeclarations": GeminiFunctionDeclarations()},
			},
		},
	}
	if err := s.sendJSON(setupMsg); err != nil {
		_ = conn.Close()
		return fmt.Errorf("gemini-live setup handshake failed: %w", err)
	}

	// Wait for setupComplete message before streaming frames
	raw, err := conn.ReadMessage()
	if err != nil {
		_ = conn.Close()
		return fmt.Errorf("gemini-live failed waiting for setupComplete: %w", err)
	}
	if !strings.Contains(string(raw), "setupComplete") {
		// Dispatch in case the server sent immediate content alongside setup
		s.handleServerPayload(raw)
	}

	go s.readLoop()
	return nil
}

func (s *GeminiLiveSession) SendFrame(_ context.Context, frame protocol.DriverEvent) error {
	if s.conn == nil || s.closed.Load() || frame.JPEGBase64 == "" {
		return nil
	}
	return s.sendJSON(map[string]any{
		"realtimeInput": map[string]any{
			"mediaChunks": []map[string]any{
				{
					"mimeType": "image/jpeg",
					"data":     frame.JPEGBase64,
				},
			},
		},
	})
}

func (s *GeminiLiveSession) SendAudio(_ context.Context, audio protocol.DriverEvent) error {
	if s.conn == nil || s.closed.Load() || audio.PCM16Base64 == "" {
		return nil
	}
	rate := audio.SampleRate
	if rate <= 0 {
		rate = 16000
	}
	return s.sendJSON(map[string]any{
		"realtimeInput": map[string]any{
			"mediaChunks": []map[string]any{
				{
					"mimeType": fmt.Sprintf("audio/pcm;rate=%d", rate),
					"data":     audio.PCM16Base64,
				},
			},
		},
	})
}

func (s *GeminiLiveSession) SendUserGoal(ctx context.Context, goalText string, latestFrame *protocol.DriverEvent) error {
	promptText := goalText
	if latestFrame != nil {
		if latestFrame.JPEGBase64 != "" {
			_ = s.SendFrame(ctx, *latestFrame)
		}
		if len(latestFrame.UIElements) > 0 {
			promptText += "\n\n" + protocol.FormatElementsForPrompt(latestFrame.UIElements)
		}
	}
	return s.sendJSON(map[string]any{
		"clientContent": map[string]any{
			"turns": []map[string]any{
				{
					"role": "user",
					"parts": []map[string]any{
						{"text": promptText},
					},
				},
			},
			"turnComplete": true,
		},
	})
}

func (s *GeminiLiveSession) SendToolResult(ctx context.Context, res ToolResult) error {
	if res.ROICrop != nil && res.ROICrop.JPEGBase64 != "" {
		_ = s.sendJSON(map[string]any{
			"realtimeInput": map[string]any{
				"mediaChunks": []map[string]any{
					{
						"mimeType": "image/jpeg",
						"data":     res.ROICrop.JPEGBase64,
					},
				},
			},
		})
	} else if res.LatestFrame != nil && res.LatestFrame.JPEGBase64 != "" {
		_ = s.SendFrame(ctx, *res.LatestFrame)
	}
	msg := res.Message
	if res.LatestFrame != nil {
		if res.LatestFrame.UIElementsDiff != "" {
			msg += "\n" + res.LatestFrame.UIElementsDiff
		} else if len(res.LatestFrame.UIElements) > 0 {
			msg += "\n" + protocol.FormatElementsForPrompt(res.LatestFrame.UIElements)
		}
	}
	return s.sendJSON(map[string]any{
		"toolResponse": map[string]any{
			"functionResponses": []map[string]any{
				{
					"id": res.CallID,
					"response": map[string]any{
						"ok":      res.OK,
						"message": msg,
					},
				},
			},
		},
	})
}

func (s *GeminiLiveSession) Interrupt(_ context.Context, reason string) error {
	if s.conn == nil || s.closed.Load() {
		return nil
	}
	// Sending a new clientContent turn interrupts active server generation immediately in Gemini Live API.
	return s.sendJSON(map[string]any{
		"clientContent": map[string]any{
			"turns": []map[string]any{
				{
					"role": "user",
					"parts": []map[string]any{
						{"text": "[SYSTEM INTERRUPT: Human operator took physical control (" + reason + "). Stop current actions and wait for new instructions.]"},
					},
				},
			},
			"turnComplete": true,
		},
	})
}

func (s *GeminiLiveSession) Outputs() <-chan ModelOutput {
	return s.outCh
}

func (s *GeminiLiveSession) Close() error {
	if !s.closed.CompareAndSwap(false, true) {
		return nil
	}
	if s.conn != nil {
		return s.conn.Close()
	}
	return nil
}

func (s *GeminiLiveSession) sendJSON(v any) error {
	if s.conn == nil {
		return errors.New("websocket not connected")
	}
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.conn.WriteText(data)
}

func (s *GeminiLiveSession) readLoop() {
	defer close(s.outCh)
	for {
		msg, err := s.conn.ReadMessage()
		if err != nil {
			if !s.closed.Load() {
				s.outCh <- ModelOutput{Kind: OutputError, Err: err}
			}
			return
		}
		s.handleServerPayload(msg)
	}
}

type geminiServerEnvelope struct {
	ServerContent *struct {
		ModelTurn *struct {
			Parts []struct {
				Text         string `json:"text"`
				FunctionCall *struct {
					ID   string          `json:"id"`
					Name string          `json:"name"`
					Args json.RawMessage `json:"args"`
				} `json:"functionCall"`
			} `json:"parts"`
		} `json:"modelTurn"`
	} `json:"serverContent"`

	ToolCall *struct {
		FunctionCalls []struct {
			ID   string          `json:"id"`
			Name string          `json:"name"`
			Args json.RawMessage `json:"args"`
		} `json:"functionCalls"`
	} `json:"toolCall"`
}

func (s *GeminiLiveSession) handleServerPayload(raw []byte) {
	var env geminiServerEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return
	}

	if env.ServerContent != nil && env.ServerContent.ModelTurn != nil {
		for _, p := range env.ServerContent.ModelTurn.Parts {
			if p.Text != "" {
				s.outCh <- ModelOutput{Kind: OutputTextDelta, Text: p.Text}
			}
			if p.FunctionCall != nil {
				callID := p.FunctionCall.ID
				if callID == "" {
					callID = p.FunctionCall.Name
				}
				if out, err := ParseToolCall(callID, p.FunctionCall.Name, p.FunctionCall.Args); err == nil {
					s.outCh <- out
				} else {
					s.outCh <- ModelOutput{Kind: OutputError, Err: err}
				}
			}
		}
	}

	if env.ToolCall != nil {
		for _, fc := range env.ToolCall.FunctionCalls {
			callID := fc.ID
			if callID == "" {
				callID = fc.Name
			}
			if out, err := ParseToolCall(callID, fc.Name, fc.Args); err == nil {
				s.outCh <- out
			} else {
				s.outCh <- ModelOutput{Kind: OutputError, Err: err}
			}
		}
	}
}
