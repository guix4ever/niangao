package trajectory

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/guix4ever/niangao/internal/protocol"
	"github.com/guix4ever/niangao/internal/safety"
)

type Record struct {
	SessionID     string                   `json:"session_id"`
	TimestampMs   int64                    `json:"timestamp_ms"`
	EventKind     string                   `json:"event_kind"` // "user_goal" | "frame_sent" | "model_text" | "gui_action" | "preempted" | "safety_block"
	Provider      string                   `json:"provider,omitempty"`
	FrameSeq      uint64                   `json:"frame_seq,omitempty"`
	ChangedRatio  float64                  `json:"changed_ratio,omitempty"`
	Text          string                   `json:"text,omitempty"`
	Action        *protocol.GUIActionSpec  `json:"action,omitempty"`
	AXHit         *protocol.AXHitInfo      `json:"ax_hit,omitempty"`
	Annotations   []protocol.AnnotationSpec `json:"annotations,omitempty"`
	Safety        *safety.Assessment       `json:"safety,omitempty"`
	PreemptReason string                   `json:"preempt_reason,omitempty"`
	ExecOK          *bool                    `json:"exec_ok,omitempty"`
	ExecMethod      string                   `json:"exec_method,omitempty"`
	ExecLatencyMs   float64                  `json:"exec_latency_ms,omitempty"`
	Error         string                   `json:"error,omitempty"`
}

// Logger appends structured JSONL trajectory records for offline audit, evaluation harnesses, and SFT dataset curation.
type Logger struct {
	mu        sync.Mutex
	sessionID string
	file      *os.File
	path      string
}

func NewLogger(dir, sessionID string) (*Logger, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, "trajectory_"+sessionID+".jsonl")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, err
	}
	return &Logger{
		sessionID: sessionID,
		file:      f,
		path:      path,
	}, nil
}

func (l *Logger) Path() string {
	if l == nil {
		return ""
	}
	return l.path
}

func (l *Logger) Append(rec Record) {
	if l == nil || l.file == nil {
		return
	}
	rec.SessionID = l.sessionID
	if rec.TimestampMs == 0 {
		rec.TimestampMs = time.Now().UnixMilli()
	}
	data, err := json.Marshal(rec)
	if err != nil {
		return
	}
	data = append(data, '\n')
	l.mu.Lock()
	_, _ = l.file.Write(data)
	l.mu.Unlock()
}

func (l *Logger) Close() error {
	if l == nil || l.file == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	err := l.file.Close()
	l.file = nil
	return err
}
