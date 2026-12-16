//go:build windows

package windriver

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"io"
	"math"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/guix4ever/niangao/internal/protocol"
)

type winChildEntry struct {
	spec protocol.IndexedUIElement
	hwnd uintptr
	cls  string
}

type winElementIndexer struct {
	mu              sync.Mutex
	synthetic       bool
	targetAppFilter string
	entries         map[int]winChildEntry
	lastList        []protocol.IndexedUIElement
	lastRefresh     time.Time
}

func newWinElementIndexer(synthetic bool) *winElementIndexer {
	return &winElementIndexer{
		synthetic: synthetic,
		entries:   make(map[int]winChildEntry),
	}
}

func (idx *winElementIndexer) setTargetAppFilter(app string) {
	idx.mu.Lock()
	idx.targetAppFilter = strings.TrimSpace(app)
	idx.lastRefresh = time.Time{}
	idx.mu.Unlock()
}

func (idx *winElementIndexer) snapshotElements(geom displayGeometry, force bool) []protocol.IndexedUIElement {
	idx.mu.Lock()
	if !force && time.Since(idx.lastRefresh) < 450*time.Millisecond && len(idx.lastList) > 0 {
		cp := make([]protocol.IndexedUIElement, len(idx.lastList))
		copy(cp, idx.lastList)
		idx.mu.Unlock()
		return cp
	}
	filter := strings.ToLower(idx.targetAppFilter)
	synth := idx.synthetic
	idx.mu.Unlock()

	if synth {
		elems := []protocol.IndexedUIElement{
			{
				ID:    1,
				Role:  "Button",
				Title: "Submit Order",
				NormX: 265,
				NormY: 272,
				Frame: protocol.LogicalRect{X: 300, Y: 200, W: 80, H: 36},
			},
			{
				ID:    2,
				Role:  "Edit",
				Title: "Search Input",
				NormX: 410,
				NormY: 120,
				Frame: protocol.LogicalRect{X: 420, Y: 80, W: 210, H: 32},
			},
		}
		idx.mu.Lock()
		idx.entries = map[int]winChildEntry{
			1: {spec: elems[0], cls: "Button"},
			2: {spec: elems[1], cls: "Edit"},
		}
		idx.lastList = elems
		idx.lastRefresh = time.Now()
		idx.mu.Unlock()
		return elems
	}

	var rootHwnd uintptr
	if filter != "" {
		for _, w := range listVisibleWindowsWin32(false) {
			if strings.Contains(strings.ToLower(w.AppName), filter) ||
				strings.Contains(strings.ToLower(w.BundleOrExe), filter) ||
				strings.Contains(strings.ToLower(w.Title), filter) {
				rootHwnd = uintptr(w.WindowID)
				break
			}
		}
	}
	if rootHwnd == 0 {
		rootHwnd, _, _ = procGetForegroundWindow.Call()
	}
	if rootHwnd == 0 {
		return nil
	}

	deadline := time.Now().Add(18 * time.Millisecond)
	newEntries := make(map[int]winChildEntry)
	var specs []protocol.IndexedUIElement
	nextID := 1
	visited := 0

	sw := math.Max(1.0, float64(geom.primaryW))
	sh := math.Max(1.0, float64(geom.primaryH))

	cb := syscall.NewCallback(func(child uintptr, lparam uintptr) uintptr {
		visited++
		if visited > 240 || nextID > 48 || time.Now().After(deadline) {
			return 0
		}
		vis, _, _ := procIsWindowVisible.Call(child)
		en, _, _ := procIsWindowEnabled.Call(child)
		if vis == 0 || en == 0 {
			return 1
		}
		var r winRECT
		ok, _, _ := procGetWindowRect.Call(child, uintptr(unsafe.Pointer(&r)))
		if ok == 0 {
			return 1
		}
		w := float64(r.Right - r.Left)
		h := float64(r.Bottom - r.Top)
		if w < 10 || h < 10 || w > sw*0.95 || h > sh*0.95 {
			return 1
		}

		cls := readClassName(child)
		role, actionable := classifyWinControlRole(cls)
		title := strings.TrimSpace(readWindowText(child))
		if !actionable && title == "" {
			return 1
		}

		cx := float64(r.Left) + w/2.0
		cy := float64(r.Top) + h/2.0
		nx := int(math.Round((cx / sw) * 1000.0))
		ny := int(math.Round((cy / sh) * 1000.0))

		elem := protocol.IndexedUIElement{
			ID:    nextID,
			Role:  role,
			Title: title,
			NormX: nx,
			NormY: ny,
			Frame: protocol.LogicalRect{
				X: float64(r.Left),
				Y: float64(r.Top),
				W: w,
				H: h,
			},
		}
		newEntries[nextID] = winChildEntry{
			spec: elem,
			hwnd: child,
			cls:  cls,
		}
		specs = append(specs, elem)
		nextID++
		return 1
	})

	procEnumChildWindows.Call(rootHwnd, cb, 0)

	idx.mu.Lock()
	idx.entries = newEntries
	idx.lastList = specs
	idx.lastRefresh = time.Now()
	idx.mu.Unlock()
	return specs
}

func classifyWinControlRole(cls string) (string, bool) {
	lc := strings.ToLower(cls)
	switch {
	case strings.Contains(lc, "button"):
		return "Button", true
	case strings.Contains(lc, "edit") || strings.Contains(lc, "richedit") || strings.Contains(lc, "textbox"):
		return "Edit", true
	case strings.Contains(lc, "combobox"):
		return "ComboBox", true
	case strings.Contains(lc, "systabcontrol") || strings.Contains(lc, "tab"):
		return "Tab", true
	case strings.Contains(lc, "syslink") || strings.Contains(lc, "link"):
		return "Link", true
	case strings.Contains(lc, "toolbar"):
		return "Toolbar", true
	default:
		return cls, false
	}
}

func (idx *winElementIndexer) resolveAndAct(elementID int, kind string, text string, dryRun bool) (found bool, directDone bool, hit *protocol.AXHitInfo) {
	idx.mu.Lock()
	entry, ok := idx.entries[elementID]
	synth := idx.synthetic
	idx.mu.Unlock()
	if !ok {
		return false, false, nil
	}

	cx := entry.spec.Frame.X + entry.spec.Frame.W/2.0
	cy := entry.spec.Frame.Y + entry.spec.Frame.H/2.0
	frameCopy := entry.spec.Frame

	if synth || dryRun {
		t := true
		return true, (kind == "click"), &protocol.AXHitInfo{
			Role:              entry.spec.Role,
			Title:             entry.spec.Title,
			Frame:             &frameCopy,
			Snapped:           true,
			OriginalX:         cx,
			OriginalY:         cy,
			ResolvedX:         cx,
			ResolvedY:         cy,
			ProbeLatencyUs:    1.2,
			AXActionPerformed: &t,
		}
	}

	performed := false
	if entry.hwnd != 0 {
		switch kind {
		case "click":
			if strings.EqualFold(entry.spec.Role, "Button") {
				r, _, _ := procPostMessageW.Call(entry.hwnd, BM_CLICK, 0, 0)
				performed = (r != 0)
			} else {
				lParam := uintptr(uint16(entry.spec.Frame.W/2)) | (uintptr(uint16(entry.spec.Frame.H/2)) << 16)
				r1, _, _ := procPostMessageW.Call(entry.hwnd, WM_LBUTTONDOWN, 0x0001, lParam)
				r2, _, _ := procPostMessageW.Call(entry.hwnd, WM_LBUTTONUP, 0, lParam)
				performed = (r1 != 0 && r2 != 0)
			}
		case "type":
			if strings.EqualFold(entry.spec.Role, "Edit") && text != "" {
				u16, err := syscall.UTF16PtrFromString(text)
				if err == nil {
					var res uintptr
					r, _, _ := procSendMessageTimeoutW.Call(
						entry.hwnd,
						WM_SETTEXT,
						0,
						uintptr(unsafe.Pointer(u16)),
						SMTO_ABORTIFHUNG,
						60,
						uintptr(unsafe.Pointer(&res)),
					)
					performed = (r != 0)
				}
			}
		}
	}

	return true, performed, &protocol.AXHitInfo{
		Role:              entry.spec.Role,
		Title:             entry.spec.Title,
		Frame:             &frameCopy,
		Snapped:           true,
		OriginalX:         cx,
		OriginalY:         cy,
		ResolvedX:         cx,
		ResolvedY:         cy,
		ProbeLatencyUs:    4.5,
		AXActionPerformed: &performed,
	}
}

func probeWindowControlAtPoint(x, y float64, synthetic bool) *protocol.AXHitInfo {
	t0 := time.Now()
	if synthetic {
		f := protocol.LogicalRect{X: 300, Y: 200, W: 80, H: 36}
		if x >= 288 && x <= 392 && y >= 188 && y <= 248 {
			return &protocol.AXHitInfo{
				Role:           "Button",
				Title:          "Submit Order",
				Frame:          &f,
				Snapped:        true,
				OriginalX:      x,
				OriginalY:      y,
				ResolvedX:      340,
				ResolvedY:      218,
				ProbeLatencyUs: float64(time.Since(t0).Nanoseconds()) / 1000.0,
			}
		}
		return nil
	}

	pt := winPOINT{X: int32(math.Round(x)), Y: int32(math.Round(y))}
	packed := uintptr(uint32(pt.X)) | (uintptr(uint32(pt.Y)) << 32)
	hwnd, _, _ := procWindowFromPoint.Call(packed)
	if hwnd == 0 {
		return nil
	}
	var r winRECT
	ok, _, _ := procGetWindowRect.Call(hwnd, uintptr(unsafe.Pointer(&r)))
	if ok == 0 {
		return nil
	}
	w := float64(r.Right - r.Left)
	h := float64(r.Bottom - r.Top)
	cls := readClassName(hwnd)
	role, actionable := classifyWinControlRole(cls)
	title := strings.TrimSpace(readWindowText(hwnd))
	frame := protocol.LogicalRect{X: float64(r.Left), Y: float64(r.Top), W: w, H: h}

	rx, ry := x, y
	snapped := false
	if actionable && w <= 420 && h <= 120 {
		rx = frame.X + w/2.0
		ry = frame.Y + h/2.0
		snapped = true
	}
	return &protocol.AXHitInfo{
		Role:           role,
		Title:          title,
		Frame:          &frame,
		Snapped:        snapped,
		OriginalX:      x,
		OriginalY:      y,
		ResolvedX:      rx,
		ResolvedY:      ry,
		ProbeLatencyUs: float64(time.Since(t0).Nanoseconds()) / 1000.0,
	}
}

// winMediaOCR drives Windows 10/11 built-in offline Windows.Media.Ocr.OcrEngine via a persistent warm PowerShell worker
// (0MB model download, supports user's installed languages including zh-CN / en-US).
type winMediaOCR struct {
	mu      sync.Mutex
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	scanner *bufio.Scanner
}

const winRTPSWorkerScript = `
$ErrorActionPreference = 'Stop'
[Console]::InputEncoding = [System.Text.Encoding]::UTF8
[Console]::OutputEncoding = [System.Text.Encoding]::UTF8
Add-Type -AssemblyName System.Runtime.WindowsRuntime

$null = [Windows.Media.Ocr.OcrEngine, Windows.Foundation, ContentType = WindowsRuntime]
$null = [Windows.Graphics.Imaging.BitmapDecoder, Windows.Foundation, ContentType = WindowsRuntime]
$null = [Windows.Storage.Streams.InMemoryRandomAccessStream, Windows.Foundation, ContentType = WindowsRuntime]
$null = [Windows.Storage.Streams.DataWriter, Windows.Foundation, ContentType = WindowsRuntime]

$asTaskGeneric = ([System.WindowsRuntimeSystemExtensions].GetMethods() | Where-Object {
    $_.Name -eq 'AsTask' -and $_.GetParameters().Count -eq 1 -and $_.GetParameters()[0].ParameterType.Name -eq 'IAsyncOperation` + "`1" + `'
})[0]

function Await-WinRT($op, [Type]$resType) {
    $m = $asTaskGeneric.MakeGenericMethod($resType)
    $t = $m.Invoke($null, @($op))
    $t.Wait() | Out-Null
    return $t.Result
}

$engine = [Windows.Media.Ocr.OcrEngine]::TryCreateFromUserProfileLanguages()

while ($null -ne ($line = [Console]::In.ReadLine())) {
    if ($line -eq 'QUIT') { break }
    try {
        if ($null -eq $engine) {
            Write-Output '{"ok":false,"error":"Windows.Media.Ocr language pack not available"}'
            continue
        }
        $bytes = [Convert]::FromBase64String($line)
        $stream = New-Object Windows.Storage.Streams.InMemoryRandomAccessStream
        $writer = New-Object Windows.Storage.Streams.DataWriter($stream)
        $writer.WriteBytes($bytes)
        $null = Await-WinRT ($writer.StoreAsync()) ([uint32])
        $null = $writer.DetachStream()
        $writer.Dispose()
        $stream.Seek(0)

        $decoder = Await-WinRT ([Windows.Graphics.Imaging.BitmapDecoder]::CreateAsync($stream)) ([Windows.Graphics.Imaging.BitmapDecoder])
        $bmp = Await-WinRT ($decoder.GetSoftwareBitmapAsync()) ([Windows.Graphics.Imaging.SoftwareBitmap])
        $res = Await-WinRT ($engine.RecognizeAsync($bmp)) ([Windows.Media.Ocr.OcrResult])
        $stream.Dispose()

        $items = @()
        foreach ($ln in $res.Lines) {
            if ($ln.Words.Count -eq 0) { continue }
            $minX = 999999.0; $minY = 999999.0; $maxX = 0.0; $maxY = 0.0
            foreach ($wd in $ln.Words) {
                $r = $wd.BoundingRect
                if ($r.X -lt $minX) { $minX = $r.X }
                if ($r.Y -lt $minY) { $minY = $r.Y }
                if (($r.X + $r.Width) -gt $maxX) { $maxX = $r.X + $r.Width }
                if (($r.Y + $r.Height) -gt $maxY) { $maxY = $r.Y + $r.Height }
            }
            $items += @{
                text = $ln.Text
                x = $minX
                y = $minY
                w = ($maxX - $minX)
                h = ($maxY - $minY)
            }
        }
        Write-Output (@{ ok = $true; items = $items } | ConvertTo-Json -Compress)
    } catch {
        Write-Output (@{ ok = $false; error = $_.Exception.Message } | ConvertTo-Json -Compress)
    }
}
`

func (o *winMediaOCR) ensureWorkerLocked() error {
	if o.cmd != nil && o.stdin != nil && o.scanner != nil {
		return nil
	}
	cmd := exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-Command", winRTPSWorkerScript)
	inPipe, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	outPipe, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	sc := bufio.NewScanner(outPipe)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	o.cmd = cmd
	o.stdin = inPipe
	o.scanner = sc
	return nil
}

func (o *winMediaOCR) close() {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.stdin != nil {
		_, _ = io.WriteString(o.stdin, "QUIT\n")
		_ = o.stdin.Close()
	}
	if o.cmd != nil && o.cmd.Process != nil {
		_ = o.cmd.Process.Kill()
	}
	o.cmd = nil
	o.stdin = nil
	o.scanner = nil
}

func (o *winMediaOCR) recognize(img *image.RGBA, screenW, screenH int, query string, synthetic bool) ([]protocol.OCRTextMatch, error) {
	if synthetic {
		all := []protocol.OCRTextMatch{
			{
				Text:       "文件传输助手",
				Confidence: 0.99,
				CenterX:    145,
				CenterY:    128,
				Frame:      protocol.LogicalRect{X: 95, Y: 114, W: 100, H: 28},
			},
			{
				Text:       "发送(S)",
				Confidence: 0.98,
				CenterX:    520,
				CenterY:    410,
				Frame:      protocol.LogicalRect{X: 485, Y: 394, W: 70, H: 32},
			},
		}
		return filterOCRMatches(all, query), nil
	}
	if img == nil {
		return nil, fmt.Errorf("no captured frame available for Windows.Media.Ocr")
	}

	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, img); err != nil {
		return nil, err
	}
	b64 := base64.StdEncoding.EncodeToString(pngBuf.Bytes())

	o.mu.Lock()
	defer o.mu.Unlock()
	if err := o.ensureWorkerLocked(); err != nil {
		return nil, fmt.Errorf("failed to start Windows.Media.Ocr worker: %w", err)
	}

	if _, err := io.WriteString(o.stdin, b64+"\n"); err != nil {
		o.cmd = nil
		return nil, fmt.Errorf("Windows.Media.Ocr write error: %w", err)
	}
	if !o.scanner.Scan() {
		o.cmd = nil
		return nil, fmt.Errorf("Windows.Media.Ocr worker closed unexpectedly")
	}

	var resp struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
		Items []struct {
			Text string  `json:"text"`
			X    float64 `json:"x"`
			Y    float64 `json:"y"`
			W    float64 `json:"w"`
			H    float64 `json:"h"`
		} `json:"items"`
	}
	if err := json.Unmarshal(o.scanner.Bytes(), &resp); err != nil {
		return nil, fmt.Errorf("Windows.Media.Ocr invalid JSON: %w", err)
	}
	if !resp.OK {
		return nil, fmt.Errorf("Windows.Media.Ocr error: %s", resp.Error)
	}

	imgW := math.Max(1.0, float64(img.Bounds().Dx()))
	imgH := math.Max(1.0, float64(img.Bounds().Dy()))
	scaleX := float64(screenW) / imgW
	scaleY := float64(screenH) / imgH

	var matches []protocol.OCRTextMatch
	for _, item := range resp.Items {
		txt := strings.TrimSpace(item.Text)
		if txt == "" {
			continue
		}
		lx := item.X * scaleX
		ly := item.Y * scaleY
		lw := item.W * scaleX
		lh := item.H * scaleY
		matches = append(matches, protocol.OCRTextMatch{
			Text:       txt,
			Confidence: 0.95,
			CenterX:    lx + lw/2.0,
			CenterY:    ly + lh/2.0,
			Frame:      protocol.LogicalRect{X: lx, Y: ly, W: lw, H: lh},
		})
	}
	return filterOCRMatches(matches, query), nil
}

func filterOCRMatches(all []protocol.OCRTextMatch, query string) []protocol.OCRTextMatch {
	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" {
		return all
	}
	// Strip spaces too because Windows.Media.Ocr sometimes inserts spaces between CJK glyphs!
	qNoSpace := strings.ReplaceAll(q, " ", "")
	var out []protocol.OCRTextMatch
	for _, m := range all {
		lc := strings.ToLower(m.Text)
		lcNoSpace := strings.ReplaceAll(lc, " ", "")
		if strings.Contains(lc, q) || strings.Contains(lcNoSpace, qNoSpace) {
			out = append(out, m)
		}
	}
	return out
}
