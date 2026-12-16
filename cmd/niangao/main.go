package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/guix4ever/niangao/internal/engine"
	"github.com/guix4ever/niangao/internal/ipc"
	"github.com/guix4ever/niangao/internal/protocol"
	"github.com/guix4ever/niangao/internal/provider"
	"github.com/guix4ever/niangao/internal/safety"
	"github.com/guix4ever/niangao/internal/trajectory"
)

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "ctl":
			os.Exit(runCtl(os.Args[2:]))
		case "mcp":
			os.Exit(runMCP(os.Args[2:]))
		case "call":
			os.Exit(runOneShotTool(os.Args[2:]))
		case "doctor":
			os.Exit(runOneShotTool(append([]string{"niangao_doctor"}, os.Args[2:]...)))
		case "windows":
			os.Exit(runOneShotTool(append([]string{"niangao_list_windows"}, os.Args[2:]...)))
		}
	}

	var (
		providerFlag  = flag.String("provider", "auto", "Multimodal provider: auto | gemini-live | openai-compat | rehearsal")
		modelFlag     = flag.String("model", "", "Model ID (e.g. models/gemini-2.5-flash, gpt-4.1, or Volcengine Ark endpoint)")
		baseURLFlag   = flag.String("base-url", "", "OpenAI-compatible compatible base URL (default env NIANGAO_BASE_URL / OPENAI_BASE_URL)")
		geminiWSFlag  = flag.String("gemini-ws-url", "", "Custom Gemini Live WebSocket URL override")
		driverBinFlag = flag.String("driver-bin", "", "Path to compiled Swift niangao-driver executable")
		socketFlag    = flag.String("socket", "", "Unix domain socket path for Swift driver IPC")
		fpsFlag       = flag.Int("fps", 4, "Screen capture frame rate (1..30)")
		diffFlag      = flag.Float64("diff-threshold", 0.012, "16x16 spatial patch diff ratio threshold (0..1)")
		micFlag       = flag.Bool("mic", false, "Stream 16kHz PCM microphone audio (for gemini-live)")
		dryRunFlag    = flag.Bool("dry-run", false, "Visual overlay guide only (do not inject CGEvent clicks/keys)")
		headlessFlag  = flag.Bool("headless", false, "Disable transparent NSWindow overlay (for headless testing)")
		synthFlag     = flag.Bool("synthetic-frames", false, "Use synthetic moving desktop frames instead of ScreenCaptureKit")
		goalFlag          = flag.String("goal", "", "Optional initial goal to start immediately")
		logDirFlag        = flag.String("log-dir", "logs", "Directory for JSONL trajectory audit logs")
		safetyModelFlag   = flag.String("safety-model", "", "Optional Tier-2 fast safety model ID (default env NIANGAO_SAFETY_MODEL)")
		safetyBaseURLFlag = flag.String("safety-base-url", "", "Optional Tier-2 OpenAI-compatible/vLLM base URL (default env NIANGAO_SAFETY_BASE_URL)")
		safetyTimeoutFlag = flag.Int("safety-timeout-ms", 450, "Tier-2 fast safety monitor timeout in ms (Fail-Closed fallback on timeout)")
	)
	flag.Parse()

	ctx, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopSignals()

	driverBin := resolveDriverBinary(*driverBinFlag)
	if runtime.GOOS != "windows" && driverBin == "" && *socketFlag == "" {
		fmt.Fprintln(os.Stderr, "[niangao] Swift driver binary not found. Run: (cd driver-swift && swift build -c release)")
		os.Exit(1)
	}

	sess, err := buildProviderSession(*providerFlag, *modelFlag, *baseURLFlag, *geminiWSFlag)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[niangao] provider init error: %v\n", err)
		os.Exit(1)
	}

	client, err := ipc.SpawnAndConnect(ctx, ipc.LaunchOptions{
		DriverBinaryPath: driverBin,
		SocketPath:       *socketFlag,
		Headless:         *headlessFlag,
		SyntheticFrames:  *synthFlag,
		DryRun:           *dryRunFlag,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "[niangao] driver startup failed: %v\n", err)
		os.Exit(1)
	}
	defer client.Close()

	cfgCtx, cancelCfg := context.WithTimeout(ctx, 2*time.Second)
	_ = client.Configure(cfgCtx, protocol.DriverConfigSpec{
		FPS:           fpsFlag,
		DiffThreshold: diffFlag,
		EnableMic:     micFlag,
		DryRun:        dryRunFlag,
	})
	cancelCfg()

	sw, sh, scale, perms := client.ScreenGeometry()
	sessionID := time.Now().Format("20060102_150405")
	trajLogger, _ := trajectory.NewLogger(*logDirFlag, sessionID)
	defer trajLogger.Close()

	fmt.Printf("╭──────────────────────────────────────────────────────────────╮\n")
	fmt.Printf("│  Niangao macOS Clean-Room Prototype (Swift Driver + Go Core) │\n")
	fmt.Printf("╰──────────────────────────────────────────────────────────────╯\n")
	fmt.Printf(" • Provider      : %s\n", sess.Name())
	fmt.Printf(" • Display       : %dx%d pt (scale=%.1fx) | FPS=%d | PatchDiff=%.3f\n", sw, sh, scale, *fpsFlag, *diffFlag)
	if perms != nil {
		fmt.Printf(" • Permissions   : ScreenRecording=%v | Accessibility=%v\n", perms.ScreenRecording, perms.Accessibility)
	}
	fmt.Printf(" • Preemption    : Move physical mouse (>=22pt) or double-press Esc (<1ms yield)\n")
	fmt.Printf(" • Trajectory    : %s\n\n", trajLogger.Path())

	// Shared stdin line channel so terminal REPL and High-Impact Safety Confirmations don't fight over os.Stdin
	stdinLines := make(chan string, 4)
	go func() {
		sc := bufio.NewScanner(os.Stdin)
		for sc.Scan() {
			stdinLines <- sc.Text()
		}
		close(stdinLines)
	}()

	var awaitingConfirmCh chan chan bool
	awaitingConfirmCh = make(chan chan bool, 1)

	confirmFn := func(turnCtx context.Context, act protocol.GUIActionSpec, assess safety.Assessment) (bool, error) {
		fmt.Printf("\n⚠️  [HIGH-IMPACT SAFETY PAUSE] Rule=%s\n   Reason: %s\n   Approve action? [y/N]: ", assess.RuleID, assess.Reason)
		replyCh := make(chan bool, 1)
		awaitingConfirmCh <- replyCh
		select {
		case ok := <-replyCh:
			return ok, nil
		case <-turnCtx.Done():
			fmt.Println("\n   (confirmation cancelled due to preemption/interrupt)")
			return false, turnCtx.Err()
		}
	}

	gate := safety.NewGate(true)
	gate.SecondaryTimeout = time.Duration(*safetyTimeoutFlag) * time.Millisecond
	if *safetyModelFlag != "" {
		apiKey := os.Getenv("NIANGAO_SAFETY_API_KEY")
		if apiKey == "" {
			apiKey = os.Getenv("NIANGAO_API_KEY")
		}
		if apiKey == "" {
			apiKey = os.Getenv("OPENAI_API_KEY")
		}
		base := *safetyBaseURLFlag
		if base == "" {
			base = os.Getenv("NIANGAO_SAFETY_BASE_URL")
		}
		if base == "" {
			base = os.Getenv("NIANGAO_BASE_URL")
		}
		gate.SecondaryMonitor = safety.NewOpenAICompatMonitor(safety.OpenAIMonitorConfig{
			BaseURL:   base,
			APIKey:    apiKey,
			Model:     *safetyModelFlag,
			MaxTokens: 16,
		})
	} else {
		gate.SecondaryMonitor = safety.NewOpenAIMonitorFromEnv()
	}

	orch := engine.NewOrchestrator(engine.Config{
		Driver:      client,
		Provider:    sess,
		SafetyGate:  gate,
		Trajectory:  trajLogger,
		ConfirmFunc: confirmFn,
		LogOut:      os.Stdout,
	})

	go func() {
		if err := orch.Run(ctx); err != nil && ctx.Err() == nil {
			fmt.Fprintf(os.Stderr, "\n[niangao] orchestrator stopped: %v\n", err)
			stopSignals()
		}
	}()

	// Wait briefly for initial reference frame to arrive
	time.Sleep(150 * time.Millisecond)

	if *goalFlag != "" {
		fmt.Printf("niangao> %s\n", *goalFlag)
		_ = orch.SubmitUserGoal(ctx, *goalFlag)
	} else {
		fmt.Print("Enter desktop instruction (or type a new instruction anytime mid-flight to steer, 'quit' to exit):\nniangao> ")
	}

	var pendingReply chan bool
	for {
		select {
		case <-ctx.Done():
			frames, preempts, stale := orch.Stats()
			sStats := gate.Stats()
			fmt.Printf("\n[niangao] session closed (diff_frames_sent=%d, preemptions=%d, stale_coord_aborts=%d | safety_evals=%d tier1_p99=%.1fµs tier2_calls=%d tier2_p95=%.1fms)\n",
				frames, preempts, stale, sStats.TotalEvaluations, sStats.Tier1P99Us, sStats.Tier2EscalatedCount, sStats.Tier2P95Ms)
			return

		case req := <-awaitingConfirmCh:
			pendingReply = req

		case line, ok := <-stdinLines:
			if !ok {
				return
			}
			trimmed := strings.TrimSpace(line)
			if pendingReply != nil {
				ans := strings.ToLower(trimmed)
				pendingReply <- (ans == "y" || ans == "yes")
				pendingReply = nil
				continue
			}
			if trimmed == "" {
				fmt.Print("niangao> ")
				continue
			}
			if trimmed == "quit" || trimmed == "exit" {
				return
			}
			if err := orch.SubmitUserGoal(ctx, trimmed); err != nil {
				fmt.Fprintf(os.Stderr, "[niangao] submit error: %v\n", err)
			}
		}
	}
}

func resolveDriverBinary(explicit string) string {
	if runtime.GOOS == "windows" {
		return ""
	}
	if explicit != "" {
		if _, err := os.Stat(explicit); err == nil {
			return explicit
		}
	}
	if envBin := os.Getenv("NIANGAO_DRIVER_BIN"); envBin != "" {
		if _, err := os.Stat(envBin); err == nil {
			return envBin
		}
	}
	var candidates []string
	if exe, err := os.Executable(); err == nil {
		if realExe, err := filepath.EvalSymlinks(exe); err == nil {
			exe = realExe
		}
		dir := filepath.Dir(exe)
		candidates = append(candidates,
			filepath.Join(dir, "NiangaoDriver.app", "Contents", "MacOS", "niangao-driver"),
			filepath.Join(dir, "niangao-driver"),
			filepath.Join(dir, "..", "driver-swift", ".build", "release", "niangao-driver"),
		)
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		candidates = append(candidates,
			filepath.Join(home, ".niangao", "bin", "NiangaoDriver.app", "Contents", "MacOS", "niangao-driver"),
			filepath.Join(home, ".niangao", "bin", "niangao-driver"),
		)
	}
	candidates = append(candidates,
		"bin/NiangaoDriver.app/Contents/MacOS/niangao-driver",
		"bin/niangao-driver",
		"driver-swift/.build/release/niangao-driver",
		"driver-swift/.build/debug/niangao-driver",
	)
	for _, c := range candidates {
		if st, err := os.Stat(c); err == nil && !st.IsDir() {
			abs, _ := filepath.Abs(c)
			return abs
		}
	}
	return ""
}

func buildProviderSession(mode, model, baseURL, geminiWSURL string) (provider.Session, error) {
	geminiKey := os.Getenv("GEMINI_API_KEY")
	openAIKey := os.Getenv("NIANGAO_API_KEY")
	if openAIKey == "" {
		openAIKey = os.Getenv("OPENAI_API_KEY")
	}
	if baseURL == "" {
		baseURL = os.Getenv("NIANGAO_BASE_URL")
		if baseURL == "" {
			baseURL = os.Getenv("OPENAI_BASE_URL")
		}
	}

	if mode == "auto" {
		switch {
		case geminiKey != "" || geminiWSURL != "":
			mode = "gemini-live"
		case openAIKey != "":
			mode = "openai-compat"
		default:
			mode = "rehearsal"
		}
	}

	switch mode {
	case "gemini-live":
		return provider.NewGeminiLiveSession(provider.GeminiLiveConfig{
			APIKey: geminiKey,
			Model:  model,
			WSURL:  geminiWSURL,
		}), nil
	case "openai-compat":
		return provider.NewOpenAICompatSession(provider.OpenAICompatConfig{
			BaseURL: baseURL,
			APIKey:  openAIKey,
			Model:   model,
		}), nil
	case "rehearsal":
		return provider.NewRehearsalSession(), nil
	default:
		return nil, fmt.Errorf("unknown --provider %q (expected auto|gemini-live|openai-compat|rehearsal)", mode)
	}
}
