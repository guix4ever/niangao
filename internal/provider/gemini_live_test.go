package provider_test

import (
	"bufio"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/guix4ever/niangao/internal/protocol"
	"github.com/guix4ever/niangao/internal/provider"
)

func TestGeminiLiveSession_FullDuplexWebSocket(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			t.Fatal("webserver doesn't support hijacking")
		}
		conn, rw, err := hj.Hijack()
		if err != nil {
			return
		}
		defer conn.Close()

		key := r.Header.Get("Sec-WebSocket-Key")
		h := sha1.New()
		h.Write([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
		accept := base64.StdEncoding.EncodeToString(h.Sum(nil))

		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\n" +
			"Upgrade: websocket\r\n" +
			"Connection: Upgrade\r\n" +
			"Sec-WebSocket-Accept: " + accept + "\r\n\r\n")
		_ = rw.Flush()

		// 1. Read setup message from client
		setupMsg, err := readMaskedClientFrame(rw.Reader)
		if err != nil || !strings.Contains(string(setupMsg), `"setup"`) {
			return
		}
		// Send setupComplete
		_ = writeServerTextFrame(rw, `{"setupComplete":{}}`)

		// 2. Read streamed frame + user goal, then emit a toolCall
		for {
			msg, err := readMaskedClientFrame(rw.Reader)
			if err != nil {
				return
			}
			s := string(msg)
			if strings.Contains(s, `"clientContent"`) {
				_ = writeServerTextFrame(rw, `{"serverContent":{"modelTurn":{"parts":[{"text":"Clicking target via live stream..."}]}}}`)
				_ = writeServerTextFrame(rw, `{"toolCall":{"functionCalls":[{"id":"live_call_1","name":"gui_action","args":{"kind":"click","target_label":"Submit","x":500,"y":500}}]}}`)
			} else if strings.Contains(s, `"toolResponse"`) {
				_ = writeServerTextFrame(rw, `{"toolCall":{"functionCalls":[{"id":"live_done","name":"task_complete","args":{"summary":"Live session done"}}]}}`)
				return
			}
		}
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	sess := provider.NewGeminiLiveSession(provider.GeminiLiveConfig{
		Model: "models/gemini-2.5-flash",
		WSURL: wsURL,
	})
	defer sess.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := sess.Start(ctx); err != nil {
		t.Fatalf("GeminiLiveSession.Start failed: %v", err)
	}

	frame := protocol.DriverEvent{Type: "frame", Seq: 1, JPEGBase64: "dGVzdA=="}
	if err := sess.SendFrame(ctx, frame); err != nil {
		t.Fatalf("SendFrame: %v", err)
	}
	if err := sess.SendUserGoal(ctx, "Click Submit", &frame); err != nil {
		t.Fatalf("SendUserGoal: %v", err)
	}

	var sawText, sawAction, sawDone bool
	deadline := time.After(3 * time.Second)
	for !sawDone {
		select {
		case <-deadline:
			t.Fatalf("timed out waiting for GeminiLive outputs (text=%v action=%v done=%v)", sawText, sawAction, sawDone)
		case out := <-sess.Outputs():
			switch out.Kind {
			case provider.OutputTextDelta:
				sawText = true
			case provider.OutputGUIAction:
				sawAction = true
				_ = sess.SendToolResult(ctx, provider.ToolResult{CallID: out.CallID, OK: true, Message: "clicked"})
			case provider.OutputTaskComplete:
				sawDone = true
			case provider.OutputError:
				t.Fatalf("unexpected OutputError: %v", out.Err)
			}
		}
	}
	if !sawText || !sawAction {
		t.Fatalf("missing expected GeminiLive stream events (text=%v action=%v)", sawText, sawAction)
	}
}

func readMaskedClientFrame(r *bufio.Reader) ([]byte, error) {
	var hdr [2]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	length := uint64(hdr[1] & 0x7F)
	switch length {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(r, ext[:]); err != nil {
			return nil, err
		}
		length = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(r, ext[:]); err != nil {
			return nil, err
		}
		length = binary.BigEndian.Uint64(ext[:])
	}
	var mask [4]byte
	if _, err := io.ReadFull(r, mask[:]); err != nil {
		return nil, err
	}
	buf := make([]byte, length)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, err
	}
	for i := range buf {
		buf[i] ^= mask[i&3]
	}
	return buf, nil
}

func writeServerTextFrame(rw *bufio.ReadWriter, s string) error {
	data := []byte(s)
	var hdr []byte
	hdr = append(hdr, 0x81) // FIN + Text
	if len(data) <= 125 {
		hdr = append(hdr, byte(len(data)))
	} else {
		hdr = append(hdr, 126, byte(len(data)>>8), byte(len(data)))
	}
	_, _ = rw.Write(hdr)
	_, err := rw.Write(data)
	_ = rw.Flush()
	return err
}
