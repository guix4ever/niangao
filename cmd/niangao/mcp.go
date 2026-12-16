package main

import (
	"bufio"
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/guix4ever/niangao/internal/ipc"
	"github.com/guix4ever/niangao/internal/protocol"
	"github.com/guix4ever/niangao/internal/safety"
)

const universalMCPInstructions = `Niangao Universal Desktop GUI Harness (macOS + Windows, Zero-API-Key):
1. Privacy & Target Scoping: Call niangao_list_windows first when targeting a specific app; pass privacy_app (e.g. "WeChat" or "Chrome") to black out all other windows and index background controls.
2. Observe Once: Call niangao_observe to get interactive UI elements (#1..#N), a calibrated [0..1000] ruler-grid screenshot, and optional exact 1px native OCR matches (find_text).
3. Act with Zero Coordinate Guessing (Priority Order):
   - Tier 1: Pass element_id (#N from niangao_observe) for 100% exact, zero-mouse-flicker silent background actuation.
   - Tier 2: For custom-drawn/Qt/Canvas UIs with empty accessibility trees (e.g. WeChat, CapCut), pass target_text (e.g. "文件传输助手", "发送") — native OS offline OCR locates the exact 1px center automatically!
   - Tier 3: Fallback to (x, y) using coord_space="norm1000" ([0..1000] ruler grid, default) or coord_space="pixel" (raw screenshot pixels).
4. Batch Combos & Local Verification: Group predictable sequences (click -> type -> key "return") into niangao_batch with expect_text on navigation clicks so mismatches abort locally in ~20ms before typing.
5. Guide Mode: When asked "how do I...?" without acting, use niangao_annotate to draw window-following boxes/arrows on screen.`

type jsonRPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type jsonRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *jsonRPCError   `json:"error,omitempty"`
}

type jsonRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type mcpServer struct {
	driverBin       string
	socketPath      string
	headless        bool
	syntheticFrames bool
	dryRun          bool

	mu     sync.Mutex
	client *ipc.Client
	gate   *safety.Gate
}

func newDefaultMCPServer(driverBin, sock string, headless, synthetic, dryRun bool) *mcpServer {
	gate := safety.NewGate(true)
	gate.SecondaryMonitor = safety.NewOpenAIMonitorFromEnv()
	return &mcpServer{
		driverBin:       resolveDriverBinary(driverBin),
		socketPath:      sock,
		headless:        headless,
		syntheticFrames: synthetic,
		dryRun:          dryRun,
		gate:            gate,
	}
}

func runMCP(args []string) int {
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	driverBin := fs.String("driver-bin", "", "Path to NiangaoDriver executable (macOS only; Windows runs in-process)")
	sock := fs.String("socket", "", "Optional custom UDS path")
	httpAddr := fs.String("http", "", "Optional local Streamable HTTP listen address (e.g. 127.0.0.1:8920)")
	httpToken := fs.String("http-token", os.Getenv("NIANGAO_MCP_HTTP_TOKEN"), "Optional Bearer token for --http mode")
	headless := fs.Bool("headless", false, "Headless driver mode (for tests)")
	synthetic := fs.Bool("synthetic-frames", false, "Synthetic frames mode (for tests)")
	dryRun := fs.Bool("dry-run", false, "Dry-run mode")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	srv := newDefaultMCPServer(*driverBin, *sock, *headless, *synthetic, *dryRun)
	defer srv.closeDriver()

	if strings.TrimSpace(*httpAddr) != "" {
		if err := srv.serveHTTP(*httpAddr, *httpToken); err != nil && !errors.Is(err, http.ErrServerClosed) {
			fmt.Fprintf(os.Stderr, "[niangao mcp http] %v\n", err)
			return 1
		}
		return 0
	}

	if err := srv.serveIO(os.Stdin, os.Stdout); err != nil && !errors.Is(err, io.EOF) {
		fmt.Fprintf(os.Stderr, "[niangao mcp] %v\n", err)
		return 1
	}
	return 0
}

// runOneShotTool executes any MCP tool directly from CLI (`niangao call <tool> ['{...}']`) for Bash/PowerShell Skill agents.
func runOneShotTool(args []string) int {
	fs := flag.NewFlagSet("call", flag.ContinueOnError)
	driverBin := fs.String("driver-bin", "", "Path to NiangaoDriver executable (macOS)")
	headless := fs.Bool("headless", false, "Headless mode")
	synthetic := fs.Bool("synthetic-frames", false, "Synthetic frames mode")
	dryRun := fs.Bool("dry-run", false, "Dry-run mode")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() < 1 {
		fmt.Fprintln(os.Stderr, "usage: niangao call <tool_name> ['{\"arg\":\"val\"}']")
		return 2
	}
	toolName := fs.Arg(0)
	rawJSON := "{}"
	if fs.NArg() >= 2 {
		rawJSON = fs.Arg(1)
	}

	srv := newDefaultMCPServer(*driverBin, "", *headless, *synthetic, *dryRun)
	defer srv.closeDriver()

	content, isErr := srv.callTool(toolName, json.RawMessage(rawJSON))
	// In CLI mode, auto-save large inline base64 JPEG blocks to a temp file so Bash/PowerShell stdout stays compact (<2KB)!
	for i, item := range content {
		if item["type"] == "image" {
			if b64, ok := item["data"].(string); ok && len(b64) > 0 {
				if raw, err := base64.StdEncoding.DecodeString(b64); err == nil {
					outPath := filepath.Join(os.TempDir(), "niangao_cli_frame.jpg")
					if err := os.WriteFile(outPath, raw, 0o644); err == nil {
						content[i] = map[string]any{
							"type":        "image_file",
							"saved_path":  outPath,
							"byte_length": len(raw),
						}
					}
				}
			}
		}
	}
	enc, _ := json.MarshalIndent(map[string]any{
		"tool":    toolName,
		"isError": isErr,
		"content": content,
	}, "", "  ")
	fmt.Println(string(enc))
	if isErr {
		return 1
	}
	return 0
}

func (s *mcpServer) ensureDriver(ctx context.Context) (*ipc.Client, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.client != nil {
		return s.client, nil
	}
	sock := s.socketPath
	if sock == "" && runtime.GOOS != "windows" {
		sock = fmt.Sprintf("/tmp/niangao-mcp-%d.sock", os.Getpid())
	}
	c, err := ipc.SpawnAndConnect(ctx, ipc.LaunchOptions{
		DriverBinaryPath: s.driverBin,
		SocketPath:       sock,
		Headless:         s.headless,
		SyntheticFrames:  s.syntheticFrames,
		DryRun:           s.dryRun,
	})
	if err != nil {
		return nil, err
	}
	showLauncher := false
	_ = c.Configure(ctx, protocol.DriverConfigSpec{
		ShowLauncher: &showLauncher,
		DryRun:       &s.dryRun,
	})
	s.client = c
	return c, nil
}

func (s *mcpServer) closeDriver() {
	s.mu.Lock()
	c := s.client
	s.client = nil
	s.mu.Unlock()
	if c != nil {
		_ = c.Close()
	}
}

func (s *mcpServer) serveHTTP(addr, bearerToken string) error {
	mux := s.httpHandler(bearerToken)
	fmt.Fprintf(os.Stderr, "[niangao mcp] Streamable HTTP listening on http://%s/mcp\n", addr)
	httpSrv := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	return httpSrv.ListenAndServe()
}

func (s *mcpServer) httpHandler(bearerToken string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, fmt.Sprintf(`{"ok":true,"platform":%q,"arch":%q}`, runtime.GOOS, runtime.GOARCH))
	})
	mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		if bearerToken != "" {
			got := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer"))
			if subtle.ConstantTimeCompare([]byte(got), []byte(bearerToken)) != 1 {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
		}
		if r.Method != http.MethodPost {
			http.Error(w, "POST required", http.StatusMethodNotAllowed)
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, 16*1024*1024))
		if err != nil {
			http.Error(w, "bad body", http.StatusBadRequest)
			return
		}
		trimmed := strings.TrimSpace(string(body))
		if trimmed == "" {
			http.Error(w, "empty body", http.StatusBadRequest)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		// Support both single JSON-RPC object and JSON-RPC batch array per MCP Streamable HTTP spec
		if strings.HasPrefix(trimmed, "[") {
			var batch []jsonRPCRequest
			if err := json.Unmarshal(body, &batch); err != nil {
				http.Error(w, "invalid JSON-RPC batch", http.StatusBadRequest)
				return
			}
			var resps []jsonRPCResponse
			for _, req := range batch {
				if len(req.ID) == 0 || string(req.ID) == "null" {
					continue
				}
				resps = append(resps, s.handleRequest(req))
			}
			if len(resps) == 0 {
				w.WriteHeader(http.StatusAccepted)
				return
			}
			_ = json.NewEncoder(w).Encode(resps)
			return
		}

		var req jsonRPCRequest
		if err := json.Unmarshal(body, &req); err != nil {
			http.Error(w, "invalid JSON-RPC request", http.StatusBadRequest)
			return
		}
		if len(req.ID) == 0 || string(req.ID) == "null" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		_ = json.NewEncoder(w).Encode(s.handleRequest(req))
	})
	return mux
}

func (s *mcpServer) serveIO(in io.Reader, out io.Writer) error {
	br := bufio.NewReaderSize(in, 2*1024*1024)
	var writeMu sync.Mutex

	writeResp := func(resp jsonRPCResponse, useContentLength bool) error {
		data, err := json.Marshal(resp)
		if err != nil {
			return err
		}
		writeMu.Lock()
		defer writeMu.Unlock()
		if useContentLength {
			if _, err := fmt.Fprintf(out, "Content-Length: %d\r\n\r\n", len(data)); err != nil {
				return err
			}
			_, err = out.Write(data)
			return err
		}
		data = append(data, '\n')
		_, err = out.Write(data)
		return err
	}

	for {
		payload, framed, err := readMCPMessage(br)
		if err != nil {
			return err
		}
		if len(payload) == 0 {
			continue
		}

		var req jsonRPCRequest
		if err := json.Unmarshal(payload, &req); err != nil {
			continue
		}

		if len(req.ID) == 0 || string(req.ID) == "null" {
			continue
		}

		resp := s.handleRequest(req)
		if err := writeResp(resp, framed); err != nil {
			return err
		}
	}
}

func readMCPMessage(br *bufio.Reader) ([]byte, bool, error) {
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			if len(strings.TrimSpace(line)) > 0 {
				return []byte(strings.TrimSpace(line)), false, nil
			}
			return nil, false, err
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(strings.ToLower(trimmed), "content-length:") {
			valStr := strings.TrimSpace(trimmed[len("content-length:"):])
			n, err := strconv.Atoi(valStr)
			if err != nil || n < 0 || n > 16*1024*1024 {
				return nil, true, fmt.Errorf("invalid Content-Length %q", valStr)
			}
			for {
				hdr, err := br.ReadString('\n')
				if err != nil {
					return nil, true, err
				}
				if strings.TrimSpace(hdr) == "" {
					break
				}
			}
			body := make([]byte, n)
			if _, err := io.ReadFull(br, body); err != nil {
				return nil, true, err
			}
			return body, true, nil
		}
		return []byte(trimmed), false, nil
	}
}

func (s *mcpServer) handleRequest(req jsonRPCRequest) jsonRPCResponse {
	switch req.Method {
	case "initialize":
		protoVer := "2024-11-05"
		var initParams struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		if len(req.Params) > 0 && json.Unmarshal(req.Params, &initParams) == nil {
			switch initParams.ProtocolVersion {
			case "2024-11-05", "2025-03-26", "2025-06-18":
				protoVer = initParams.ProtocolVersion
			}
		}
		return jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"protocolVersion": protoVer,
				"capabilities": map[string]any{
					"tools": map[string]any{},
				},
				"serverInfo": map[string]any{
					"name":    "niangao",
					"version": "0.5.0",
				},
				"instructions": universalMCPInstructions,
			},
		}

	case "ping":
		return jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  map[string]any{},
		}

	case "tools/list":
		return jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"tools": mcpToolSchemas(),
			},
		}

	case "tools/call":
		var params struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil {
			return jsonRPCResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Error:   &jsonRPCError{Code: -32602, Message: "invalid tools/call params"},
			}
		}
		res, isErr := s.callTool(params.Name, params.Arguments)
		return jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"content": res,
				"isError": isErr,
			},
		}

	default:
		return jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &jsonRPCError{Code: -32601, Message: "method not found: " + req.Method},
		}
	}
}

func (s *mcpServer) callTool(name string, rawArgs json.RawMessage) ([]map[string]any, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 18*time.Second)
	defer cancel()

	client, err := s.ensureDriver(ctx)
	if err != nil {
		return textContent("driver startup failed: " + err.Error()), true
	}
	sw, sh, scale, perms := client.ScreenGeometry()
	fw, fh := client.LatestFrameDimensions()

	switch name {
	case "niangao_doctor":
		hello := client.HelloSnapshot()
		sStats := s.gate.Stats()
		plat := hello.Platform
		if plat == "" {
			plat = runtime.GOOS
		}
		ocrName := hello.OCRBackend
		if ocrName == "" {
			if runtime.GOOS == "windows" {
				ocrName = "windows_media_ocr"
			} else {
				ocrName = "apple_vision"
			}
		}
		scope := hello.PrivacyScope
		if scope == "" {
			scope = "none"
		}
		info := map[string]any{
			"platform":             plat,
			"arch":                 runtime.GOARCH,
			"screen_width_pt":      sw,
			"screen_height_pt":     sh,
			"dpi_scale_factor":     scale,
			"permissions":          perms,
			"native_ocr_backend":   ocrName,
			"active_privacy_scope": scope,
			"safety_gate_stats": map[string]any{
				"total_evaluations": sStats.TotalEvaluations,
				"tier1_p99_us":      sStats.Tier1P99Us,
				"tier2_calls":       sStats.Tier2EscalatedCount,
			},
		}
		enc, _ := json.MarshalIndent(info, "", "  ")
		return textContent(string(enc)), false

	case "niangao_list_windows":
		var args struct {
			PrivacyApp      *string `json:"privacy_app"`
			PrivacyWindowID *uint32 `json:"privacy_window_id"`
			ClearPrivacy    *bool   `json:"clear_privacy"`
		}
		if len(rawArgs) > 0 {
			_ = json.Unmarshal(rawArgs, &args)
		}
		if args.PrivacyApp != nil || args.PrivacyWindowID != nil || (args.ClearPrivacy != nil && *args.ClearPrivacy) {
			_ = client.Configure(ctx, protocol.DriverConfigSpec{
				PrivacyApp:      args.PrivacyApp,
				PrivacyWindowID: args.PrivacyWindowID,
				ClearPrivacy:    args.ClearPrivacy,
			})
		}
		wins, err := client.ListWindows(ctx)
		if err != nil {
			return textContent("list_windows failed: " + err.Error()), true
		}
		hello := client.HelloSnapshot()
		scope := hello.PrivacyScope
		if scope == "" {
			scope = "none"
		}
		out := fmt.Sprintf("Platform: %s | Display: %dx%d (scale=%.2fx) | PrivacyMask: %s\n\n%s",
			runtime.GOOS, sw, sh, scale, scope, protocol.FormatWindowsForPrompt(wins))
		return textContent(out), false

	case "niangao_stop":
		if err := client.EmergencyStop(ctx); err != nil {
			return textContent("emergency_stop failed: " + err.Error()), true
		}
		return textContent("emergency stop executed: cleared overlay annotations, hid virtual cursor, and released all held modifier/mouse inputs."), false

	case "niangao_observe":
		var args struct {
			IncludeScreenshot *bool   `json:"include_screenshot"`
			DrawGrid          *bool   `json:"draw_grid"`
			FindText          string  `json:"find_text"`
			PrivacyApp        *string `json:"privacy_app"`
			ClearPrivacy      *bool   `json:"clear_privacy"`
			ScreenshotOutFile string  `json:"screenshot_out_file"`
		}
		if len(rawArgs) > 0 {
			_ = json.Unmarshal(rawArgs, &args)
		}
		wantImg := args.IncludeScreenshot == nil || *args.IncludeScreenshot
		drawGrid := args.DrawGrid == nil || *args.DrawGrid
		_ = client.Configure(ctx, protocol.DriverConfigSpec{
			DrawGrid:     &drawGrid,
			PrivacyApp:   args.PrivacyApp,
			ClearPrivacy: args.ClearPrivacy,
		})

		elems, _ := client.ListElements(ctx)
		hello := client.HelloSnapshot()
		scope := hello.PrivacyScope
		if scope == "" {
			scope = "none"
		}
		var summary strings.Builder
		fmt.Fprintf(&summary, "Platform: %s | Display: %dx%d (scale=%.2fx, grid=%v, privacy=%s)\n",
			runtime.GOOS, sw, sh, scale, drawGrid, scope)
		if perms != nil {
			fmt.Fprintf(&summary, "Permissions: screen_recording=%v accessibility=%v\n", perms.ScreenRecording, perms.Accessibility)
		}
		if len(elems) > 0 {
			summary.WriteString("\n" + protocol.FormatElementsForPrompt(elems))
		}
		if args.FindText != "" {
			if matches, err := client.LocateTextOCR(ctx, args.FindText); err == nil && len(matches) > 0 {
				summary.WriteString("\n[Native Offline OCR Exact Matches]\n")
				for i, m := range matches {
					nx := int((m.CenterX / float64(sw)) * 1000.0)
					ny := int((m.CenterY / float64(sh)) * 1000.0)
					fmt.Fprintf(&summary, "- [%d] %q @ norm(%d,%d) logical(%.0f,%.0f) conf=%.2f\n",
						i, m.Text, nx, ny, m.CenterX, m.CenterY, m.Confidence)
				}
			}
		}

		if !wantImg {
			return textContent(summary.String()), false
		}

		select {
		case frame := <-client.Frames:
			fmt.Fprintf(&summary, "Frame: %dx%d px (coord_space=\"norm1000\" [0..1000] or coord_space=\"pixel\" [0..%d, 0..%d])\n",
				frame.FrameW, frame.FrameH, frame.FrameW, frame.FrameH)
			if args.ScreenshotOutFile != "" {
				if raw, err := base64.StdEncoding.DecodeString(frame.JPEGBase64); err == nil {
					_ = os.WriteFile(args.ScreenshotOutFile, raw, 0o644)
					fmt.Fprintf(&summary, "\nSaved screenshot (%dx%d) to %s", frame.FrameW, frame.FrameH, args.ScreenshotOutFile)
					return textContent(summary.String()), false
				}
			}
			return []map[string]any{
				{"type": "text", "text": summary.String()},
				{"type": "image", "data": frame.JPEGBase64, "mimeType": "image/jpeg"},
			}, false
		case <-time.After(850 * time.Millisecond):
			summary.WriteString("\n(No screen frame available; check Screen Recording permission or use element_id actions)")
			return textContent(summary.String()), false
		}

	case "niangao_act":
		var act protocol.GUIActionSpec
		if err := json.Unmarshal(rawArgs, &act); err != nil {
			return textContent("invalid niangao_act args: " + err.Error()), true
		}
		if act.CoordSpace == "" {
			act.CoordSpace = "norm1000"
		}
		_ = client.ResumeControl(ctx)
		msg, ok := s.executeGuardedMCPAction(ctx, client, act, sw, sh, fw, fh)
		return textContent(msg), !ok

	case "niangao_batch":
		var batch protocol.GUIBatchSpec
		if err := json.Unmarshal(rawArgs, &batch); err != nil || len(batch.Steps) == 0 {
			return textContent("invalid or empty niangao_batch steps"), true
		}
		_ = client.ResumeControl(ctx)
		t0 := time.Now()
		var logs []string
		for i, step := range batch.Steps {
			if step.CoordSpace == "" {
				step.CoordSpace = "norm1000"
			}
			msg, ok := s.executeGuardedMCPAction(ctx, client, step, sw, sh, fw, fh)
			logs = append(logs, fmt.Sprintf("step %d(%s): %s", i+1, step.Kind, msg))
			if !ok {
				return textContent(strings.Join(logs, "\n")), true
			}
			settle := 35 * time.Millisecond
			if step.SettleMs != nil && *step.SettleMs >= 0 && *step.SettleMs <= 2000 {
				settle = time.Duration(*step.SettleMs) * time.Millisecond
			}
			time.Sleep(settle)
		}
		elems, _ := client.ListElements(ctx)
		elapsedMs := float64(time.Since(t0).Nanoseconds()) / 1e6
		out := fmt.Sprintf("batch(%d steps) completed in %.1fms:\n%s", len(batch.Steps), elapsedMs, strings.Join(logs, "\n"))
		if len(elems) > 0 {
			out += "\n\n" + protocol.FormatElementsForPrompt(elems)
		}
		return textContent(out), false

	case "niangao_inspect_roi":
		var req protocol.ROICropRequest
		if err := json.Unmarshal(rawArgs, &req); err != nil {
			return textContent("invalid niangao_inspect_roi args: " + err.Error()), true
		}
		if req.CoordSpace == "" {
			req.CoordSpace = "norm1000"
		}
		resolved := req.ResolveLogicalCoordsWithFrame(sw, sh, fw, fh)
		crop, err := client.CropROI(ctx, resolved)
		if err != nil || crop == nil {
			errMsg := "ROI crop unavailable"
			if err != nil {
				errMsg = err.Error()
			}
			return textContent(errMsg), true
		}
		nx0 := (crop.LogicalRect.X / float64(sw)) * 1000.0
		ny0 := (crop.LogicalRect.Y / float64(sh)) * 1000.0
		nx1 := ((crop.LogicalRect.X + crop.LogicalRect.W) / float64(sw)) * 1000.0
		ny1 := ((crop.LogicalRect.Y + crop.LogicalRect.H) / float64(sh)) * 1000.0
		caption := fmt.Sprintf("Retina 2x Close-Up (%dx%d px) covering global norm1000 X=[%.1f, %.1f], Y=[%.1f, %.1f]",
			crop.PixelWidth, crop.PixelHeight, nx0, nx1, ny0, ny1)
		return []map[string]any{
			{"type": "text", "text": caption},
			{"type": "image", "data": crop.JPEGBase64, "mimeType": "image/jpeg"},
		}, false

	case "niangao_annotate":
		var payload struct {
			Annotations   []protocol.AnnotationSpec  `json:"annotations"`
			VirtualCursor *protocol.VirtualCursorSpec `json:"virtual_cursor"`
			Clear         bool                        `json:"clear"`
		}
		if err := json.Unmarshal(rawArgs, &payload); err != nil {
			return textContent("invalid niangao_annotate args: " + err.Error()), true
		}
		if payload.Clear {
			_ = client.ClearAnnotations(ctx)
		}
		if len(payload.Annotations) > 0 {
			scaled := make([]protocol.AnnotationSpec, len(payload.Annotations))
			for i, a := range payload.Annotations {
				cp := a
				cp.X = (a.X / 1000.0) * float64(sw)
				cp.Y = (a.Y / 1000.0) * float64(sh)
				if a.W != nil {
					v := (*a.W / 1000.0) * float64(sw)
					cp.W = &v
				}
				if a.H != nil {
					v := (*a.H / 1000.0) * float64(sh)
					cp.H = &v
				}
				if a.ToX != nil {
					v := (*a.ToX / 1000.0) * float64(sw)
					cp.ToX = &v
				}
				if a.ToY != nil {
					v := (*a.ToY / 1000.0) * float64(sh)
					cp.ToY = &v
				}
				if cp.TTLMs <= 0 {
					cp.TTLMs = 4000
				}
				scaled[i] = cp
			}
			if err := client.Annotate(ctx, scaled); err != nil {
				return textContent("annotate failed: " + err.Error()), true
			}
		}
		if payload.VirtualCursor != nil {
			vc := *payload.VirtualCursor
			if vc.CoordSpace == "" {
				vc.CoordSpace = "norm1000"
			}
			if _, err := client.MoveVirtualCursor(ctx, vc.ResolveLogicalCoordsWithFrame(sw, sh, fw, fh)); err != nil {
				return textContent("virtual_cursor failed: " + err.Error()), true
			}
		}
		return textContent(fmt.Sprintf("rendered %d annotations (virtual_cursor=%v)", len(payload.Annotations), payload.VirtualCursor != nil)), false

	default:
		return textContent("unknown tool: " + name), true
	}
}

func (s *mcpServer) executeGuardedMCPAction(
	ctx context.Context,
	client *ipc.Client,
	act protocol.GUIActionSpec,
	sw, sh, fw, fh int,
) (string, bool) {
	resolved := act.ResolveLogicalCoordsWithFrame(sw, sh, fw, fh)
	ocrNote := ""

	// Tier 2 Targeting: Direct 1px Native OS Offline OCR targeting (`target_text`) when no element_id is passed!
	if (resolved.ElementID == nil || *resolved.ElementID <= 0) && strings.TrimSpace(resolved.TargetText) != "" {
		matches, err := client.LocateTextOCR(ctx, resolved.TargetText)
		if err != nil {
			return fmt.Sprintf("OCR target_text %q lookup failed: %v", resolved.TargetText, err), false
		}
		if len(matches) == 0 {
			return fmt.Sprintf("OCR target_text %q not found on visible screen", resolved.TargetText), false
		}
		idx := 0
		if resolved.OCRIndex != nil && *resolved.OCRIndex >= 0 {
			if *resolved.OCRIndex >= len(matches) {
				return fmt.Sprintf("OCR target_text %q matched %d items, ocr_index %d out of range", resolved.TargetText, len(matches), *resolved.OCRIndex), false
			}
			idx = *resolved.OCRIndex
		} else {
			// Prefer exact trimmed match over substring match when multiple exist
			needle := strings.ToLower(strings.TrimSpace(resolved.TargetText))
			for i, m := range matches {
				if strings.ToLower(strings.TrimSpace(m.Text)) == needle {
					idx = i
					break
				}
			}
		}
		chosen := matches[idx]
		cx, cy := chosen.CenterX, chosen.CenterY
		resolved.X = &cx
		resolved.Y = &cy
		resolved.CoordSpace = "logical"
		if resolved.TargetLabel == "" {
			resolved.TargetLabel = chosen.Text
		}
		ocrNote = fmt.Sprintf(" [ocr_hit=%q @(%.0f,%.0f)]", chosen.Text, cx, cy)
	}

	assess := s.gate.EvaluateContext(ctx, resolved)

	switch assess.Decision {
	case safety.DecisionDeny:
		return fmt.Sprintf("BLOCKED BY SAFETY GATE (%s): %s", assess.RuleID, assess.Reason), false

	case safety.DecisionConfirm:
		promptID := fmt.Sprintf("mcp-confirm-%d", time.Now().UnixNano())
		_ = client.PromptConfirm(ctx, protocol.ConfirmPromptSpec{
			PromptID:      promptID,
			RuleID:        assess.RuleID,
			Reason:        assess.Reason,
			ActionSummary: fmt.Sprintf("%s %q (%s)", resolved.Kind, resolved.TargetLabel, resolved.Text),
		})
		defer client.CancelConfirm(context.Background())

		select {
		case rep := <-client.ConfirmReplies:
			if rep.Approved == nil || !*rep.Approved {
				return "User clicked Reject on the on-screen safety confirmation card.", false
			}
		case <-ctx.Done():
			return "Timed out waiting for user approval on the on-screen safety confirmation card.", false
		}
	}

	ev, err := client.ExecuteAction(ctx, resolved)
	if err != nil {
		return "execution failed: " + err.Error(), false
	}
	msg := fmt.Sprintf("ok via %s in %.1fms%s", ev.ExecutionMethod, ev.LatencyMs, ocrNote)
	if ev.AXHit != nil {
		msg += fmt.Sprintf(" [ax=%s %q]", ev.AXHit.Role, ev.AXHit.Title)
	}
	return msg, true
}

func textContent(s string) []map[string]any {
	return []map[string]any{
		{"type": "text", "text": s},
	}
}

func mcpToolSchemas() []map[string]any {
	actionProps := map[string]any{
		"kind":         map[string]any{"type": "string", "enum": []string{"move", "click", "double_click", "right_click", "drag", "type", "key", "scroll"}},
		"target_label": map[string]any{"type": "string", "description": "Human-readable name of target UI control (required for safety gate)."},
		"element_id":   map[string]any{"type": "integer", "description": "Tier-1 Preferred: #id from niangao_observe interactive element table (100% exact, silent background click, zero mouse movement)."},
		"target_text":  map[string]any{"type": "string", "description": "Tier-2 Preferred for custom/self-drawn UIs (WeChat, CapCut, Canvas): visible text on screen; native OS offline OCR locates exact 1px center automatically!"},
		"ocr_index":    map[string]any{"type": "integer", "description": "Optional 0-based index when target_text appears multiple times on screen."},
		"x":            map[string]any{"type": "number", "description": "Tier-3 Fallback X coordinate (default norm1000 [0..1000], or screenshot pixel when coord_space='pixel')."},
		"y":            map[string]any{"type": "number", "description": "Tier-3 Fallback Y coordinate (default norm1000 [0..1000], or screenshot pixel when coord_space='pixel')."},
		"coord_space":  map[string]any{"type": "string", "enum": []string{"norm1000", "pixel", "logical"}, "description": "Coordinate space for x/y/to_x/to_y: 'norm1000' (0..1000, default), 'pixel' (screenshot px), or 'logical' (OS points)."},
		"background":   map[string]any{"type": "boolean", "description": "Prefer background window delivery without stealing physical pointer or foreground focus where supported."},
		"to_x":         map[string]any{"type": "number"},
		"to_y":         map[string]any{"type": "number"},
		"text":         map[string]any{"type": "string"},
		"key":          map[string]any{"type": "string"},
		"modifiers":    map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
		"delta_y":      map[string]any{"type": "integer"},
		"settle_ms":    map[string]any{"type": "integer"},
		"expect_text":  map[string]any{"type": "string", "description": "Optional local postcondition check (~20ms, 0 LLM tokens): aborts batch before typing/Enter if expected title/text did not appear after click!"},
	}

	return []map[string]any{
		{
			"name":        "niangao_list_windows",
			"description": "List visible application windows across macOS/Windows and optionally enable Single-App/Window Privacy Masking (blacks out all other windows before capture and enables background control indexing).",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"privacy_app":       map[string]any{"type": "string", "description": "Optional app name or bundle/exe substring (e.g. 'WeChat', 'Safari', 'Doubao') to isolate: redacts all other windows to black."},
					"privacy_window_id": map[string]any{"type": "integer", "description": "Optional exact window_id to isolate."},
					"clear_privacy":     map[string]any{"type": "boolean", "description": "Set true to disable privacy masking and return to full-screen capture."},
				},
			},
		},
		{
			"name":        "niangao_observe",
			"description": "Observe the desktop (macOS & Windows): returns interactive UI elements (#1..#N), optional exact 1px native offline OCR matches (find_text), and a calibrated [0..1000] ruler-grid screenshot.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"include_screenshot":  map[string]any{"type": "boolean", "description": "Default true."},
					"draw_grid":           map[string]any{"type": "boolean", "description": "Overlay [0..1000] coordinate ruler grid + cursor crosshair on image (default true)."},
					"find_text":           map[string]any{"type": "string", "description": "Optional substring to locate to 1px precision via built-in OS offline OCR (Apple Vision / Windows.Media.Ocr)."},
					"privacy_app":         map[string]any{"type": "string", "description": "Optional app name to isolate with black-out privacy mask during observation."},
					"clear_privacy":       map[string]any{"type": "boolean", "description": "Clear active privacy mask."},
					"screenshot_out_file": map[string]any{"type": "string", "description": "Optional path to save JPEG instead of inline image block."},
				},
			},
		},
		{
			"name":        "niangao_act",
			"description": "Execute one safety-guarded GUI action on macOS or Windows. Supports element_id (silent background click), target_text (1px native offline OCR click for self-drawn UIs), or norm1000/pixel coordinates.",
			"inputSchema": map[string]any{
				"type":       "object",
				"properties": actionProps,
				"required":   []string{"kind", "target_label"},
			},
		},
		{
			"name":        "niangao_batch",
			"description": "Execute a predictable multi-step combo (2..8 steps, e.g. click search -> type query -> key 'return') locally in <60ms with zero intermediate agent round-trips.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"steps": map[string]any{
						"type": "array",
						"items": map[string]any{
							"type":       "object",
							"properties": actionProps,
							"required":   []string{"kind", "target_label"},
						},
					},
				},
				"required": []string{"steps"},
			},
		},
		{
			"name":        "niangao_inspect_roi",
			"description": "Crop a crisp high-resolution 2x close-up around (x, y) to read tiny text, dense lists, or icons.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"x":           map[string]any{"type": "number"},
					"y":           map[string]any{"type": "number"},
					"w":           map[string]any{"type": "number"},
					"h":           map[string]any{"type": "number"},
					"coord_space": map[string]any{"type": "string", "enum": []string{"norm1000", "pixel", "logical"}},
				},
				"required": []string{"x", "y"},
			},
		},
		{
			"name":        "niangao_annotate",
			"description": "Guide-only visual collaboration: draw capture-excluded transparent highlight boxes/arrows/labels or move the 2s auto-hiding virtual AI cursor on screen without clicking or stealing focus.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"clear": map[string]any{"type": "boolean"},
					"virtual_cursor": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"x":           map[string]any{"type": "number"},
							"y":           map[string]any{"type": "number"},
							"label":       map[string]any{"type": "string"},
							"color":       map[string]any{"type": "string"},
							"visible":     map[string]any{"type": "boolean"},
							"pulse":       map[string]any{"type": "boolean"},
							"coord_space": map[string]any{"type": "string", "enum": []string{"norm1000", "pixel", "logical"}},
						},
						"required": []string{"x", "y"},
					},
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
			},
		},
		{
			"name":        "niangao_stop",
			"description": "Emergency stop: immediately clears all screen overlays/virtual cursors and releases any held modifier or mouse keys.",
			"inputSchema": map[string]any{
				"type":       "object",
				"properties": map[string]any{},
			},
		},
		{
			"name":        "niangao_doctor",
			"description": "Cross-platform diagnostics: reports OS, DPI scaling, Screen Recording & Accessibility permissions, native offline OCR backend, active privacy mask, and safety gate latency.",
			"inputSchema": map[string]any{
				"type":       "object",
				"properties": map[string]any{},
			},
		},
	}
}
