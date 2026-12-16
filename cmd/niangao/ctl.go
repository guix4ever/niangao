package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/guix4ever/niangao/internal/ipc"
	"github.com/guix4ever/niangao/internal/protocol"
)

// runCtl implements `./bin/niangao ctl ...` allowing an external multimodal agent (such as Antigravity itself)
// to connect directly to a live running `niangao-driver` daemon, pull diff-filtered JPEG frames, render live
// transparent screen annotations, and dispatch guarded CGEvent actions.
func runCtl(args []string) int {
	fs := flag.NewFlagSet("ctl", flag.ContinueOnError)
	sock := fs.String("socket", "/tmp/niangao-live.sock", "Path to live niangao-driver Unix socket")
	outImg := fs.String("out", "", "Output JPEG file path for 'grab'")
	payload := fs.String("json", "", "JSON payload for 'annotate' or 'act'")
	hudText := fs.String("text", "", "HUD text for 'hud'")
	hudState := fs.String("state", "streaming", "HUD state for 'hud'")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	sub := "info"
	if fs.NArg() > 0 {
		sub = fs.Arg(0)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	client, err := ipc.SpawnAndConnect(ctx, ipc.LaunchOptions{
		SocketPath: *sock,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "[niangao ctl] connect %s failed: %v\n", *sock, err)
		return 1
	}
	// Note: Do NOT call client.Close() here because Close() sends "shutdown" to the daemon!
	// For ctl one-shot commands we keep the live daemon running.

	sw, sh, scale, perms := client.ScreenGeometry()

	switch sub {
	case "info":
		info := map[string]any{
			"screen_width":  sw,
			"screen_height": sh,
			"scale_factor":  scale,
			"permissions":   perms,
		}
		enc, _ := json.MarshalIndent(info, "", "  ")
		fmt.Println(string(enc))
		return 0

	case "grab":
		// Wait for the next diff-filtered or initial reference frame from ScreenCaptureKit
		select {
		case frame := <-client.Frames:
			raw, err := base64.StdEncoding.DecodeString(frame.JPEGBase64)
			if err != nil {
				fmt.Fprintf(os.Stderr, "[niangao ctl] base64 decode error: %v\n", err)
				return 1
			}
			if *outImg != "" {
				if err := os.WriteFile(*outImg, raw, 0o644); err != nil {
					fmt.Fprintf(os.Stderr, "[niangao ctl] write %s failed: %v\n", *outImg, err)
					return 1
				}
			}
			meta := map[string]any{
				"seq":           frame.Seq,
				"frame_width":   frame.FrameW,
				"frame_height":  frame.FrameH,
				"screen_width":  sw,
				"screen_height": sh,
				"changed_ratio": frame.ChangedRatio,
				"dirty_ tiles":  len(frame.DirtyRects),
				"saved_to":      *outImg,
				"jpeg_bytes":    len(raw),
			}
			enc, _ := json.MarshalIndent(meta, "", "  ")
			fmt.Println(string(enc))
			return 0
		case drvErr := <-client.DriverErrs:
			fmt.Fprintf(os.Stderr, "[niangao ctl] driver error: %s\n", drvErr)
			return 1
		case <-ctx.Done():
			fmt.Fprintln(os.Stderr, "[niangao ctl] timed out waiting for frame from ScreenCaptureKit")
			return 1
		}

	case "annotate":
		var anns []protocol.AnnotationSpec
		if err := json.Unmarshal([]byte(*payload), &anns); err != nil {
			fmt.Fprintf(os.Stderr, "[niangao ctl] invalid annotations JSON: %v\n", err)
			return 1
		}
		// Scale norm1000 -> logical points
		for i := range anns {
			anns[i].X = (anns[i].X / 1000.0) * float64(sw)
			anns[i].Y = (anns[i].Y / 1000.0) * float64(sh)
			if anns[i].W != nil {
				v := (*anns[i].W / 1000.0) * float64(sw)
				anns[i].W = &v
			}
			if anns[i].H != nil {
				v := (*anns[i].H / 1000.0) * float64(sh)
				anns[i].H = &v
			}
			if anns[i].ToX != nil {
				v := (*anns[i].ToX / 1000.0) * float64(sw)
				anns[i].ToX = &v
			}
			if anns[i].ToY != nil {
				v := (*anns[i].ToY / 1000.0) * float64(sh)
				anns[i].ToY = &v
			}
		}
		if err := client.Annotate(ctx, anns); err != nil {
			fmt.Fprintf(os.Stderr, "[niangao ctl] annotate failed: %v\n", err)
			return 1
		}
		fmt.Printf(`{"ok":true,"rendered":%d}`+"\n", len(anns))
		return 0

	case "hud":
		if err := client.UpdateHUD(ctx, *hudText, *hudState); err != nil {
			fmt.Fprintf(os.Stderr, "[niangao ctl] hud failed: %v\n", err)
			return 1
		}
		fmt.Println(`{"ok":true}`)
		return 0

	case "act":
		var act protocol.GUIActionSpec
		if err := json.Unmarshal([]byte(*payload), &act); err != nil {
			fmt.Fprintf(os.Stderr, "[niangao ctl] invalid action JSON: %v\n", err)
			return 1
		}
		resolved := act.ResolveLogicalCoords(sw, sh)
		ev, err := client.ExecuteAction(ctx, resolved)
		if err != nil {
			fmt.Fprintf(os.Stderr, "[niangao ctl] execute failed: %v\n", err)
			return 1
		}
		out, _ := json.Marshal(map[string]any{
			"ok":               true,
			"latency_ms":       ev.LatencyMs,
			"execution_method": ev.ExecutionMethod,
			"ax_hit":           ev.AXHit,
			"virtual_cursor":   ev.VirtualCursor,
		})
		fmt.Println(string(out))
		return 0

	case "crop-roi":
		var req protocol.ROICropRequest
		if err := json.Unmarshal([]byte(*payload), &req); err != nil {
			fmt.Fprintf(os.Stderr, "[niangao ctl] invalid crop-roi JSON: %v\n", err)
			return 1
		}
		resolved := req.ResolveLogicalCoords(sw, sh)
		res, err := client.CropROI(ctx, resolved)
		if err != nil || res == nil {
			fmt.Fprintf(os.Stderr, "[niangao ctl] crop-roi failed: %v\n", err)
			return 1
		}
		if *outImg != "" {
			if raw, err := base64.StdEncoding.DecodeString(res.JPEGBase64); err == nil {
				_ = os.WriteFile(*outImg, raw, 0o644)
			}
		}
		out, _ := json.MarshalIndent(map[string]any{
			"ok":           true,
			"logical_rect": res.LogicalRect,
			"pixel_width":  res.PixelWidth,
			"pixel_height": res.PixelHeight,
			"saved_to":     *outImg,
		}, "", "  ")
		fmt.Println(string(out))
		return 0

	case "launcher":
		if err := client.ToggleLauncher(ctx); err != nil {
			fmt.Fprintf(os.Stderr, "[niangao ctl] toggle_launcher failed: %v\n", err)
			return 1
		}
		fmt.Println(`{"ok":true}`)
		return 0

	case "elements":
		elems, err := client.ListElements(ctx)
		if err != nil {
			fmt.Fprintf(os.Stderr, "[niangao ctl] list_elements failed: %v\n", err)
			return 1
		}
		fmt.Print(protocol.FormatElementsForPrompt(elems))
		return 0

	case "cursor":
		var vc protocol.VirtualCursorSpec
		if err := json.Unmarshal([]byte(*payload), &vc); err != nil {
			fmt.Fprintf(os.Stderr, "[niangao ctl] invalid virtual cursor JSON: %v\n", err)
			return 1
		}
		resolved := vc.ResolveLogicalCoords(sw, sh)
		ev, err := client.MoveVirtualCursor(ctx, resolved)
		if err != nil {
			fmt.Fprintf(os.Stderr, "[niangao ctl] virtual_cursor failed: %v\n", err)
			return 1
		}
		out, _ := json.Marshal(map[string]any{"ok": true, "virtual_cursor": ev.VirtualCursor})
		fmt.Println(string(out))
		return 0

	case "ax-probe":
		var pt struct {
			X          float64 `json:"x"`
			Y          float64 `json:"y"`
			CoordSpace string  `json:"coord_space"`
		}
		if err := json.Unmarshal([]byte(*payload), &pt); err != nil {
			fmt.Fprintf(os.Stderr, "[niangao ctl] invalid ax-probe JSON: %v\n", err)
			return 1
		}
		lx, ly := pt.X, pt.Y
		if pt.CoordSpace != "logical" {
			lx = (pt.X / 1000.0) * float64(sw)
			ly = (pt.Y / 1000.0) * float64(sh)
		}
		hit, err := client.ProbeAXAtPoint(ctx, lx, ly)
		if err != nil {
			fmt.Fprintf(os.Stderr, "[niangao ctl] ax-probe failed: %v\n", err)
			return 1
		}
		out, _ := json.MarshalIndent(map[string]any{"ok": true, "ax_hit": hit}, "", "  ")
		fmt.Println(string(out))
		return 0

	case "resume":
		if err := client.ResumeControl(ctx); err != nil {
			fmt.Fprintf(os.Stderr, "[niangao ctl] resume failed: %v\n", err)
			return 1
		}
		fmt.Println(`{"ok":true}`)
		return 0

	case "request-permissions":
		ev, err := client.Call(ctx, protocol.DriverCommand{Cmd: "request_permissions"})
		if err != nil {
			fmt.Fprintf(os.Stderr, "[niangao ctl] request-permissions failed: %v\n", err)
			return 1
		}
		fmt.Printf(`{"ok":true,"detail":%q}`+"\n", ev.Error)
		return 0

	case "stop":
		_ = client.Close()
		fmt.Println(`{"ok":true,"stopped":true}`)
		return 0

	default:
		fmt.Fprintf(os.Stderr, "unknown ctl subcommand %q (expected info|grab|annotate|hud|act|resume|stop)\n", sub)
		return 2
	}
}
