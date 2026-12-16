package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/guix4ever/niangao/internal/safety"
)

func TestMCPStdioServer_Observe_Batch_ROI_Safety(t *testing.T) {
	driverRel := filepath.Join("..", "..", "bin", "niangao-driver")
	driverAbs, err := filepath.Abs(driverRel)
	if err != nil {
		t.Fatalf("abs: %v", err)
	}
	if _, err := os.Stat(driverAbs); err != nil {
		t.Fatalf("missing compiled driver at %s: %v", driverAbs, err)
	}

	srv := &mcpServer{
		driverBin:       driverAbs,
		socketPath:      fmt.Sprintf("/tmp/niangao-mcptest-%d.sock", time.Now().UnixNano()),
		headless:        true,
		syntheticFrames: true,
		dryRun:          true,
		gate:            safety.NewGate(true),
	}
	defer srv.closeDriver()

	reqs := []string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"niangao_observe","arguments":{"include_screenshot":true}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"niangao_batch","arguments":{"steps":[{"kind":"click","element_id":2,"target_label":"Submit Order","settle_ms":5},{"kind":"type","text":"MCP Combo","target_label":"Search","settle_ms":5}]}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"niangao_inspect_roi","arguments":{"x":500,"y":500,"w":250,"h":250}}}`,
		`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"niangao_act","arguments":{"kind":"type","text":"tccutil reset All","target_label":"Terminal"}}}`,
	}

	var inBuf, outBuf bytes.Buffer
	for _, r := range reqs {
		inBuf.WriteString(r + "\n")
	}

	_ = srv.serveIO(&inBuf, &outBuf)

	lines := strings.Split(strings.TrimSpace(outBuf.String()), "\n")
	// 6 requests with IDs (1 notification without ID produces no response)
	if len(lines) != 6 {
		t.Fatalf("expected 6 JSON-RPC responses, got %d:\n%s", len(lines), outBuf.String())
	}

	// Verify tools/list (response #2 -> index 1)
	if !strings.Contains(lines[1], `"niangao_observe"`) || !strings.Contains(lines[1], `"niangao_batch"`) {
		t.Fatalf("unexpected tools/list response: %s", lines[1])
	}

	// Verify niangao_observe returned both UI elements table and image/jpeg block (index 2)
	if !strings.Contains(lines[2], `#2 [AXButton]`) || !strings.Contains(lines[2], `"image/jpeg"`) {
		t.Fatalf("expected niangao_observe to return AX elements and JPEG image")
	}

	// Verify niangao_batch executed element_id_ax_press (index 3)
	if !strings.Contains(lines[3], `element_id_ax_press`) || strings.Contains(lines[3], `"isError":true`) {
		t.Fatalf("expected niangao_batch success via element_id_ax_press, got: %s", lines[3])
	}

	// Verify niangao_inspect_roi returned Retina 2x close-up image (index 4)
	if !strings.Contains(lines[4], `Retina 2x Close-Up`) || !strings.Contains(lines[4], `"image/jpeg"`) {
		t.Fatalf("expected niangao_inspect_roi Retina image")
	}

	// Verify safety gate blocked tccutil reset with isError:true (index 5)
	var errResp struct {
		Result struct {
			IsError bool `json:"isError"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[5]), &errResp); err != nil || !errResp.Result.IsError {
		t.Fatalf("expected safety gate block isError=true on unsafe command, got: %s", lines[5])
	}
}

func TestMCPUniversal_PrivacyMask_StreamableHTTP_Doctor_Stop(t *testing.T) {
	driverRel := filepath.Join("..", "..", "bin", "niangao-driver")
	driverAbs, err := filepath.Abs(driverRel)
	if err != nil {
		t.Fatalf("abs: %v", err)
	}
	if _, err := os.Stat(driverAbs); err != nil {
		t.Fatalf("missing compiled driver at %s: %v", driverAbs, err)
	}

	srv := &mcpServer{
		driverBin:       driverAbs,
		socketPath:      fmt.Sprintf("/tmp/niangao-mcphttp-%d.sock", time.Now().UnixNano()),
		headless:        true,
		syntheticFrames: true,
		dryRun:          true,
		gate:            safety.NewGate(true),
	}
	defer srv.closeDriver()

	ts := httptest.NewServer(srv.httpHandler("secret-token-123"))
	defer ts.Close()

	// 1. Unauthorized HTTP request without Bearer token must return 401
	unauthResp, err := http.Post(ts.URL+"/mcp", "application/json", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 Unauthorized, got %d", unauthResp.StatusCode)
	}

	postRPC := func(body string) string {
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer secret-token-123")
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("http rpc: %v", err)
		}
		defer resp.Body.Close()
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(resp.Body)
		return buf.String()
	}

	// 2. Negotiate MCP 2025-03-26 & verify self-describing instructions
	initOut := postRPC(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`)
	if !strings.Contains(initOut, `"protocolVersion":"2025-03-26"`) || !strings.Contains(initOut, `"instructions"`) {
		t.Fatalf("unexpected initialize response: %s", initOut)
	}

	// 3. List windows & activate Single-App Privacy Mask ("WeChat")
	winOut := postRPC(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"niangao_list_windows","arguments":{"privacy_app":"WeChat"}}}`)
	if !strings.Contains(winOut, `PrivacyMask: app:WeChat`) || !strings.Contains(winOut, `app=\"WeChat\"`) {
		t.Fatalf("expected WeChat window & privacy mask active, got: %s", winOut)
	}

	// 4. Doctor check must report active privacy scope & native OCR backend
	docOut := postRPC(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"niangao_doctor","arguments":{}}}`)
	if !strings.Contains(docOut, `app:WeChat`) || !strings.Contains(docOut, `apple_vision`) {
		t.Fatalf("unexpected niangao_doctor output: %s", docOut)
	}

	// 5. Observe under privacy mask + act in raw screenshot pixel coordinate space + emergency stop via JSON-RPC batch
	batchOut := postRPC(`[
		{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"niangao_observe","arguments":{"include_screenshot":true}}},
		{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"niangao_act","arguments":{"kind":"click","x":640,"y":400,"coord_space":"pixel","target_label":"CenterBtn"}}},
		{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"niangao_stop","arguments":{}}}
	]`)
	if !strings.Contains(batchOut, `privacy=app:WeChat`) || !strings.Contains(batchOut, `emergency stop executed`) {
		t.Fatalf("unexpected HTTP batch response: %s", batchOut)
	}
}
