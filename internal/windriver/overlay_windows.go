//go:build windows

package windriver

import (
	"image/color"
	"math"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"github.com/guix4ever/niangao/internal/protocol"
)

type timedAnnotation struct {
	spec      protocol.AnnotationSpec
	expiresAt time.Time
}

type winOverlay struct {
	headless bool

	mu            sync.Mutex
	annotations   []timedAnnotation
	cursor        protocol.VirtualCursorSpec
	cursorExpires time.Time

	guiThreadID atomic.Uint32
	hwnd        atomic.Uintptr
	dirtyCh     chan struct{}
	stopCh      chan struct{}
}

func newWinOverlay(headless bool) *winOverlay {
	ov := &winOverlay{
		headless: headless,
		dirtyCh:  make(chan struct{}, 1),
		stopCh:   make(chan struct{}),
	}
	if !headless {
		ov.startWindowThread()
	}
	return ov
}

func (o *winOverlay) startWindowThread() {
	ready := make(chan struct{})
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()

		enablePerMonitorDPIV2()
		tid, _, _ := procGetCurrentThreadId.Call()
		o.guiThreadID.Store(uint32(tid))

		hMod, _, _ := procGetModuleHandleW.Call(0)
		clsName, _ := syscall.UTF16PtrFromString("NiangaoOverlayWindowClass")
		winTitle, _ := syscall.UTF16PtrFromString("NiangaoOverlay")

		wndProc := syscall.NewCallback(func(hwnd uintptr, msg uint32, wParam, lParam uintptr) uintptr {
			r, _, _ := procDefWindowProcW.Call(hwnd, uintptr(msg), wParam, lParam)
			return r
		})

		var wc winWNDCLASSEXW
		wc.CbSize = uint32(unsafe.Sizeof(wc))
		wc.LpfnWndProc = wndProc
		wc.HInstance = hMod
		wc.LpszClassName = clsName
		procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))

		geom := queryDisplayGeometry(false)
		exStyle := uintptr(WS_EX_TOPMOST | WS_EX_LAYERED | WS_EX_TRANSPARENT | WS_EX_TOOLWINDOW | WS_EX_NOACTIVATE)
		hwnd, _, _ := procCreateWindowExW.Call(
			exStyle,
			uintptr(unsafe.Pointer(clsName)),
			uintptr(unsafe.Pointer(winTitle)),
			WS_POPUP,
			0, 0,
			uintptr(geom.primaryW), uintptr(geom.primaryH),
			0, 0, hMod, 0,
		)
		if hwnd != 0 {
			o.hwnd.Store(hwnd)
			// Exclude overlay from all Windows 10/11 screen captures (zero feedback loop!)
			if procSetWindowDisplayAffin.Find() == nil {
				procSetWindowDisplayAffin.Call(hwnd, WDA_EXCLUDEFROMCAPTURE)
			}
			procShowWindow.Call(hwnd, SW_SHOWNOACTIVATE)
		}
		close(ready)

		// Render loop + TTL expiry sweep
		ticker := time.NewTicker(120 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-o.stopCh:
				if hwnd != 0 {
					procDestroyWindow.Call(hwnd)
				}
				return
			case <-o.dirtyCh:
				o.renderLayeredFrame(hwnd, geom.primaryW, geom.primaryH)
			case <-ticker.C:
				if o.pruneExpired() {
					o.renderLayeredFrame(hwnd, geom.primaryW, geom.primaryH)
				}
			}
		}
	}()
	select {
	case <-ready:
	case <-time.After(800 * time.Millisecond):
	}
}

func (o *winOverlay) close() {
	select {
	case <-o.stopCh:
	default:
		close(o.stopCh)
	}
}

func (o *winOverlay) markDirty() {
	select {
	case o.dirtyCh <- struct{}{}:
	default:
	}
}

func (o *winOverlay) setAnnotations(anns []protocol.AnnotationSpec) {
	now := time.Now()
	o.mu.Lock()
	for _, a := range anns {
		ttl := a.TTLMs
		if ttl <= 0 {
			ttl = 4000
		}
		exp := now.Add(time.Duration(ttl) * time.Millisecond)
		replaced := false
		for i := range o.annotations {
			if o.annotations[i].spec.ID == a.ID && a.ID != "" {
				o.annotations[i] = timedAnnotation{spec: a, expiresAt: exp}
				replaced = true
				break
			}
		}
		if !replaced {
			o.annotations = append(o.annotations, timedAnnotation{spec: a, expiresAt: exp})
		}
	}
	o.mu.Unlock()
	o.markDirty()
}

func (o *winOverlay) clearAnnotations() {
	o.mu.Lock()
	o.annotations = nil
	o.mu.Unlock()
	o.markDirty()
}

func (o *winOverlay) activeAnnotationsSnapshot() []protocol.AnnotationSpec {
	o.pruneExpired()
	o.mu.Lock()
	defer o.mu.Unlock()
	out := make([]protocol.AnnotationSpec, len(o.annotations))
	for i, ta := range o.annotations {
		out[i] = ta.spec
	}
	return out
}

func (o *winOverlay) updateVirtualCursor(vc protocol.VirtualCursorSpec) protocol.VirtualCursorSpec {
	o.mu.Lock()
	vis := true
	if vc.Visible != nil {
		vis = *vc.Visible
	}
	vc.Visible = &vis
	o.cursor = vc
	if vis {
		// Auto-hide after 2.0s of inactivity so zero ghost cursor ever lingers on desktop!
		o.cursorExpires = time.Now().Add(2000 * time.Millisecond)
	} else {
		o.cursorExpires = time.Time{}
	}
	snap := o.cursor
	o.mu.Unlock()
	o.markDirty()
	return snap
}

func (o *winOverlay) hideVirtualCursor() {
	f := false
	o.mu.Lock()
	o.cursor.Visible = &f
	o.cursorExpires = time.Time{}
	o.mu.Unlock()
	o.markDirty()
}

func (o *winOverlay) latestCursorSnapshot() *protocol.VirtualCursorSpec {
	o.pruneExpired()
	o.mu.Lock()
	defer o.mu.Unlock()
	cp := o.cursor
	return &cp
}

func (o *winOverlay) pruneExpired() bool {
	now := time.Now()
	changed := false
	o.mu.Lock()
	if len(o.annotations) > 0 {
		kept := o.annotations[:0]
		for _, ta := range o.annotations {
			if now.Before(ta.expiresAt) {
				kept = append(kept, ta)
			} else {
				changed = true
			}
		}
		o.annotations = kept
	}
	if o.cursor.Visible != nil && *o.cursor.Visible && !o.cursorExpires.IsZero() && now.After(o.cursorExpires) {
		f := false
		o.cursor.Visible = &f
		o.cursorExpires = time.Time{}
		changed = true
	}
	o.mu.Unlock()
	return changed
}

func (o *winOverlay) renderLayeredFrame(hwnd uintptr, w, h int) {
	if hwnd == 0 || w <= 0 || h <= 0 {
		return
	}

	o.mu.Lock()
	anns := make([]protocol.AnnotationSpec, len(o.annotations))
	for i, ta := range o.annotations {
		anns[i] = ta.spec
	}
	cur := o.cursor
	o.mu.Unlock()

	hdcScreen, _, _ := procGetDC.Call(0)
	if hdcScreen == 0 {
		return
	}
	defer procReleaseDC.Call(0, hdcScreen)

	hdcMem, _, _ := procCreateCompatibleDC.Call(hdcScreen)
	if hdcMem == 0 {
		return
	}
	defer procDeleteDC.Call(hdcMem)

	var bi winBITMAPINFO
	bi.BmiHeader.BiSize = uint32(unsafe.Sizeof(bi.BmiHeader))
	bi.BmiHeader.BiWidth = int32(w)
	bi.BmiHeader.BiHeight = -int32(h) // top-down
	bi.BmiHeader.BiPlanes = 1
	bi.BmiHeader.BiBitCount = 32
	bi.BmiHeader.BiCompression = BI_RGB

	var bitsPtr unsafe.Pointer
	hDib, _, _ := procCreateDIBSection.Call(
		hdcMem,
		uintptr(unsafe.Pointer(&bi)),
		0,
		uintptr(unsafe.Pointer(&bitsPtr)),
		0, 0,
	)
	if hDib == 0 || bitsPtr == nil {
		return
	}
	defer procDeleteObject.Call(hDib)

	oldObj, _, _ := procSelectObject.Call(hdcMem, hDib)
	defer procSelectObject.Call(hdcMem, oldObj)

	buf := unsafe.Slice((*byte)(bitsPtr), w*h*4)
	// DIB section starts zeroed (fully transparent ARGB)

	for _, a := range anns {
		col := parseHexColor(a.Color, color.RGBA{R: 0, G: 229, B: 255, A: 235})
		switch a.Kind {
		case "box":
			bw := 120.0
			bh := 44.0
			if a.W != nil && *a.W > 4 {
				bw = *a.W
			}
			if a.H != nil && *a.H > 4 {
				bh = *a.H
			}
			drawPremulRectOutline(buf, w, h, int(a.X), int(a.Y), int(bw), int(bh), 3, col)
			fillCol := col
			fillCol.A = 36
			drawPremulRectFill(buf, w, h, int(a.X)+3, int(a.Y)+3, int(bw)-6, int(bh)-6, fillCol)
		case "arrow":
			tx, ty := a.X+60, a.Y+60
			if a.ToX != nil {
				tx = *a.ToX
			}
			if a.ToY != nil {
				ty = *a.ToY
			}
			drawPremulArrow(buf, w, h, int(a.X), int(a.Y), int(tx), int(ty), col)
		default: // "point"
			drawPremulCircle(buf, w, h, int(a.X), int(a.Y), 12, col)
		}
	}

	if cur.Visible != nil && *cur.Visible {
		col := parseHexColor(cur.Color, color.RGBA{R: 0, G: 229, B: 255, A: 245})
		cx, cy := int(cur.X), int(cur.Y)
		drawPremulCircle(buf, w, h, cx, cy, 9, col)
		if cur.Pulse != nil && *cur.Pulse {
			ring := col
			ring.A = 160
			drawPremulRing(buf, w, h, cx, cy, 18, 2, ring)
		}
	}

	ptPos := winPOINT{X: 0, Y: 0}
	sz := winSIZE{CX: int32(w), CY: int32(h)}
	ptSrc := winPOINT{X: 0, Y: 0}
	blend := winBLENDFUNCTION{
		BlendOp:             AC_SRC_OVER,
		BlendFlags:          0,
		SourceConstantAlpha: 255,
		AlphaFormat:         AC_SRC_ALPHA,
	}

	procUpdateLayeredWindow.Call(
		hwnd,
		hdcScreen,
		uintptr(unsafe.Pointer(&ptPos)),
		uintptr(unsafe.Pointer(&sz)),
		hdcMem,
		uintptr(unsafe.Pointer(&ptSrc)),
		0,
		uintptr(unsafe.Pointer(&blend)),
		ULW_ALPHA,
	)
}

func promptConfirmDialogWin32(spec protocol.ConfirmPromptSpec) bool {
	title, _ := syscall.UTF16PtrFromString("Niangao 安全拦截确认 (" + spec.RuleID + ")")
	bodyText := "检测到高风险桌面操作：\n\n" + spec.ActionSummary + "\n\n原因：" + spec.Reason + "\n\n是否允许执行？"
	body, _ := syscall.UTF16PtrFromString(bodyText)
	flags := uintptr(MB_YESNO | MB_ICONWARNING | MB_SETFOREGROUND | MB_TOPMOST)
	ret, _, _ := procMessageBoxW.Call(0, uintptr(unsafe.Pointer(body)), uintptr(unsafe.Pointer(title)), flags)
	return ret == IDYES
}

func parseHexColor(s string, fallback color.RGBA) color.RGBA {
	s = strings.TrimPrefix(strings.TrimSpace(s), "#")
	if len(s) != 6 {
		return fallback
	}
	v, err := strconv.ParseUint(s, 16, 32)
	if err != nil {
		return fallback
	}
	return color.RGBA{
		R: uint8((v >> 16) & 0xFF),
		G: uint8((v >> 8) & 0xFF),
		B: uint8(v & 0xFF),
		A: fallback.A,
	}
}

func putPremulBGRA(buf []byte, w, h, x, y int, c color.RGBA) {
	if x < 0 || y < 0 || x >= w || y >= h {
		return
	}
	off := (y*w + x) * 4
	a := uint32(c.A)
	pr := uint8((uint32(c.R) * a) / 255)
	pg := uint8((uint32(c.G) * a) / 255)
	pb := uint8((uint32(c.B) * a) / 255)
	buf[off] = pb
	buf[off+1] = pg
	buf[off+2] = pr
	buf[off+3] = c.A
}

func drawPremulRectFill(buf []byte, w, h, rx, ry, rw, rh int, c color.RGBA) {
	for y := maxInt(0, ry); y < minInt(h, ry+rh); y++ {
		for x := maxInt(0, rx); x < minInt(w, rx+rw); x++ {
			putPremulBGRA(buf, w, h, x, y, c)
		}
	}
}

func drawPremulRectOutline(buf []byte, w, h, rx, ry, rw, rh, thick int, c color.RGBA) {
	drawPremulRectFill(buf, w, h, rx, ry, rw, thick, c)
	drawPremulRectFill(buf, w, h, rx, ry+rh-thick, rw, thick, c)
	drawPremulRectFill(buf, w, h, rx, ry, thick, rh, c)
	drawPremulRectFill(buf, w, h, rx+rw-thick, ry, thick, rh, c)
}

func drawPremulCircle(buf []byte, w, h, cx, cy, r int, c color.RGBA) {
	r2 := r * r
	for dy := -r; dy <= r; dy++ {
		for dx := -r; dx <= r; dx++ {
			if dx*dx+dy*dy <= r2 {
				putPremulBGRA(buf, w, h, cx+dx, cy+dy, c)
			}
		}
	}
}

func drawPremulRing(buf []byte, w, h, cx, cy, r, thick int, c color.RGBA) {
	outer2 := r * r
	inner := maxInt(0, r-thick)
	inner2 := inner * inner
	for dy := -r; dy <= r; dy++ {
		for dx := -r; dx <= r; dx++ {
			d2 := dx*dx + dy*dy
			if d2 <= outer2 && d2 >= inner2 {
				putPremulBGRA(buf, w, h, cx+dx, cy+dy, c)
			}
		}
	}
}

func drawPremulLine(buf []byte, w, h, x0, y0, x1, y1, thick int, c color.RGBA) {
	steps := int(math.Max(math.Abs(float64(x1-x0)), math.Abs(float64(y1-y0))))
	if steps < 1 {
		steps = 1
	}
	for i := 0; i <= steps; i++ {
		px := x0 + ((x1-x0)*i)/steps
		py := y0 + ((y1-y0)*i)/steps
		for ty := -thick / 2; ty <= thick/2; ty++ {
			for tx := -thick / 2; tx <= thick/2; tx++ {
				putPremulBGRA(buf, w, h, px+tx, py+ty, c)
			}
		}
	}
}

func drawPremulArrow(buf []byte, w, h, x0, y0, x1, y1 int, c color.RGBA) {
	drawPremulLine(buf, w, h, x0, y0, x1, y1, 3, c)
	angle := math.Atan2(float64(y1-y0), float64(x1-x0))
	headLen := 14.0
	a1 := angle + 2.65
	a2 := angle - 2.65
	drawPremulLine(buf, w, h, x1, y1, x1+int(headLen*math.Cos(a1)), y1+int(headLen*math.Sin(a1)), 3, c)
	drawPremulLine(buf, w, h, x1, y1, x1+int(headLen*math.Cos(a2)), y1+int(headLen*math.Sin(a2)), 3, c)
}
