//go:build windows

package windriver

import (
	"fmt"
	"image"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"unsafe"

	"github.com/guix4ever/niangao/internal/protocol"
)

var dpiOnce sync.Once

func enablePerMonitorDPIV2() {
	dpiOnce.Do(func() {
		// DPI_AWARENESS_CONTEXT_PER_MONITOR_AWARE_V2 = (DPI_AWARENESS_CONTEXT)-4
		if procSetProcessDpiAwarenessContext.Find() == nil {
			neg4 := ^uintptr(3)
			r, _, _ := procSetProcessDpiAwarenessContext.Call(neg4)
			if r != 0 {
				return
			}
		}
		// PROCESS_PER_MONITOR_DPI_AWARE = 2
		if procSetProcessDpiAwareness.Find() == nil {
			r, _, _ := procSetProcessDpiAwareness.Call(2)
			if r == 0 {
				return
			}
		}
		if procSetProcessDPIAware.Find() == nil {
			_, _, _ = procSetProcessDPIAware.Call()
		}
	})
}

type displayGeometry struct {
	primaryW int
	primaryH int
	virtX    int
	virtY    int
	virtW    int
	virtH    int
	scale    float64
}

func queryDisplayGeometry(synthetic bool) displayGeometry {
	if synthetic {
		return displayGeometry{
			primaryW: 1280,
			primaryH: 800,
			virtX:    0,
			virtY:    0,
			virtW:    1280,
			virtH:    800,
			scale:    1.25,
		}
	}
	enablePerMonitorDPIV2()

	getMetric := func(idx uintptr) int {
		v, _, _ := procGetSystemMetrics.Call(idx)
		return int(int32(v))
	}
	pw := getMetric(SM_CXSCREEN)
	ph := getMetric(SM_CYSCREEN)
	vx := getMetric(SM_XVIRTUALSCREEN)
	vy := getMetric(SM_YVIRTUALSCREEN)
	vw := getMetric(SM_CXVIRTUALSCREEN)
	vh := getMetric(SM_CYVIRTUALSCREEN)

	if pw <= 0 {
		pw = 1920
	}
	if ph <= 0 {
		ph = 1080
	}
	if vw <= 0 {
		vw = pw
	}
	if vh <= 0 {
		vh = ph
	}

	scale := 1.0
	if procGetDpiForSystem.Find() == nil {
		dpi, _, _ := procGetDpiForSystem.Call()
		if dpi > 0 {
			scale = float64(dpi) / 96.0
		}
	}
	return displayGeometry{
		primaryW: pw,
		primaryH: ph,
		virtX:    vx,
		virtY:    vy,
		virtW:    vw,
		virtH:    vh,
		scale:    scale,
	}
}

func capturePrimaryScreenRGBA(synthetic bool, phase int) (*image.RGBA, error) {
	geom := queryDisplayGeometry(synthetic)
	w, h := geom.primaryW, geom.primaryH
	if synthetic {
		return makeSyntheticDesktopRGBA(w, h, phase), nil
	}

	hdcScreen, _, _ := procGetDC.Call(0)
	if hdcScreen == 0 {
		return nil, fmt.Errorf("GetDC(0) failed")
	}
	defer procReleaseDC.Call(0, hdcScreen)

	hdcMem, _, _ := procCreateCompatibleDC.Call(hdcScreen)
	if hdcMem == 0 {
		return nil, fmt.Errorf("CreateCompatibleDC failed")
	}
	defer procDeleteDC.Call(hdcMem)

	var bi winBITMAPINFO
	bi.BmiHeader.BiSize = uint32(unsafe.Sizeof(bi.BmiHeader))
	bi.BmiHeader.BiWidth = int32(w)
	bi.BmiHeader.BiHeight = -int32(h) // top-down DIB
	bi.BmiHeader.BiPlanes = 1
	bi.BmiHeader.BiBitCount = 32
	bi.BmiHeader.BiCompression = BI_RGB

	var bitsPtr unsafe.Pointer
	hDib, _, _ := procCreateDIBSection.Call(
		hdcMem,
		uintptr(unsafe.Pointer(&bi)),
		0,
		uintptr(unsafe.Pointer(&bitsPtr)),
		0,
		0,
	)
	if hDib == 0 || bitsPtr == nil {
		return nil, fmt.Errorf("CreateDIBSection(%dx%d) failed", w, h)
	}
	defer procDeleteObject.Call(hDib)

	oldObj, _, _ := procSelectObject.Call(hdcMem, hDib)
	defer procSelectObject.Call(hdcMem, oldObj)

	ok, _, _ := procBitBlt.Call(
		hdcMem,
		0, 0,
		uintptr(w), uintptr(h),
		hdcScreen,
		0, 0,
		SRCCOPY|CAPTUREBLT,
	)
	if ok == 0 {
		return nil, fmt.Errorf("BitBlt failed")
	}

	totalBytes := w * h * 4
	srcBGRA := unsafe.Slice((*byte)(bitsPtr), totalBytes)
	out := image.NewRGBA(image.Rect(0, 0, w, h))
	// Convert BGRA -> RGBA
	for i := 0; i < totalBytes; i += 4 {
		out.Pix[i] = srcBGRA[i+2]
		out.Pix[i+1] = srcBGRA[i+1]
		out.Pix[i+2] = srcBGRA[i]
		out.Pix[i+3] = 255
	}
	return out, nil
}

func makeSyntheticDesktopRGBA(w, h, phase int) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		row := y * img.Stride
		for x := 0; x < w; x++ {
			off := row + x*4
			img.Pix[off] = 24
			img.Pix[off+1] = 28
			img.Pix[off+2] = 36
			img.Pix[off+3] = 255
		}
	}
	bx := (phase * 73) % maxInt(1, w-160)
	by := (phase * 47) % maxInt(1, h-100)
	for y := by; y < minInt(h, by+90); y++ {
		row := y * img.Stride
		for x := bx; x < minInt(w, bx+150); x++ {
			off := row + x*4
			img.Pix[off] = 60
			img.Pix[off+1] = 180
			img.Pix[off+2] = 230
			img.Pix[off+3] = 255
		}
	}
	return img
}

func listVisibleWindowsWin32(synthetic bool) []protocol.WindowInfo {
	if synthetic {
		return []protocol.WindowInfo{
			{
				WindowID:    101,
				PID:         4100,
				AppName:     "WeChat",
				BundleOrExe: "WeChat.exe",
				Title:       "微信",
				Frame:       protocol.LogicalRect{X: 60, Y: 40, W: 540, H: 420},
				IsFrontmost: true,
			},
			{
				WindowID:    102,
				PID:         4200,
				AppName:     "Doubao",
				BundleOrExe: "Doubao.exe",
				Title:       "豆包",
				Frame:       protocol.LogicalRect{X: 380, Y: 90, W: 640, H: 520},
				IsFrontmost: false,
			},
		}
	}

	selfPID := os.Getpid()
	fgHwnd, _, _ := procGetForegroundWindow.Call()
	var results []protocol.WindowInfo
	exeCache := make(map[uint32]string)

	cb := syscall.NewCallback(func(hwnd uintptr, lparam uintptr) uintptr {
		vis, _, _ := procIsWindowVisible.Call(hwnd)
		if vis == 0 {
			return 1
		}
		// Skip DWM-cloaked background UWP shells
		if procDwmGetWindowAttribute.Find() == nil {
			var cloaked uint32
			hr, _, _ := procDwmGetWindowAttribute.Call(hwnd, DWMWA_CLOAKED, uintptr(unsafe.Pointer(&cloaked)), 4)
			if hr == 0 && cloaked != 0 {
				return 1
			}
		}

		var pid uint32
		procGetWindowThreadProcessId.Call(hwnd, uintptr(unsafe.Pointer(&pid)))
		if pid == 0 || int(pid) == selfPID {
			return 1
		}

		rect, ok := queryWindowBounds(hwnd)
		if !ok {
			return 1
		}
		w := int(rect.Right - rect.Left)
		h := int(rect.Bottom - rect.Top)
		if w < 48 || h < 48 {
			return 1
		}

		title := readWindowText(hwnd)
		exeName, cached := exeCache[pid]
		if !cached {
			exeName = queryProcessExeBase(pid)
			exeCache[pid] = exeName
		}
		if title == "" && exeName == "" {
			return 1
		}
		appName := strings.TrimSuffix(exeName, filepath.Ext(exeName))
		if appName == "" {
			appName = "App"
		}

		results = append(results, protocol.WindowInfo{
			WindowID:    uint32(hwnd),
			PID:         int(pid),
			AppName:     appName,
			BundleOrExe: exeName,
			Title:       title,
			Frame: protocol.LogicalRect{
				X: float64(rect.Left),
				Y: float64(rect.Top),
				W: float64(w),
				H: float64(h),
			},
			IsFrontmost: (hwnd == fgHwnd),
		})
		return 1
	})

	procEnumWindows.Call(cb, 0)
	return results
}

func queryWindowBounds(hwnd uintptr) (winRECT, bool) {
	var r winRECT
	if procDwmGetWindowAttribute.Find() == nil {
		hr, _, _ := procDwmGetWindowAttribute.Call(
			hwnd,
			DWMWA_EXTENDED_FRAME_BOUNDS,
			uintptr(unsafe.Pointer(&r)),
			unsafe.Sizeof(r),
		)
		if hr == 0 && r.Right > r.Left && r.Bottom > r.Top {
			return r, true
		}
	}
	ok, _, _ := procGetWindowRect.Call(hwnd, uintptr(unsafe.Pointer(&r)))
	if ok == 0 {
		return r, false
	}
	return r, r.Right > r.Left && r.Bottom > r.Top
}

func readWindowText(hwnd uintptr) string {
	n, _, _ := procGetWindowTextLengthW.Call(hwnd)
	if n > 0 && n < 2048 {
		buf := make([]uint16, n+1)
		copied, _, _ := procGetWindowTextW.Call(hwnd, uintptr(unsafe.Pointer(&buf[0])), n+1)
		if copied > 0 {
			return syscall.UTF16ToString(buf[:copied])
		}
	}
	var textLen uintptr
	r, _, _ := procSendMessageTimeoutW.Call(
		hwnd,
		WM_GETTEXTLEN,
		0, 0,
		SMTO_ABORTIFHUNG,
		25,
		uintptr(unsafe.Pointer(&textLen)),
	)
	if r != 0 && textLen > 0 && textLen < 1024 {
		buf := make([]uint16, textLen+1)
		var copied uintptr
		r2, _, _ := procSendMessageTimeoutW.Call(
			hwnd,
			WM_GETTEXT,
			textLen+1,
			uintptr(unsafe.Pointer(&buf[0])),
			SMTO_ABORTIFHUNG,
			25,
			uintptr(unsafe.Pointer(&copied)),
		)
		if r2 != 0 && copied > 0 {
			return syscall.UTF16ToString(buf[:copied])
		}
	}
	return ""
}

func readClassName(hwnd uintptr) string {
	buf := make([]uint16, 128)
	n, _, _ := procGetClassNameW.Call(hwnd, uintptr(unsafe.Pointer(&buf[0])), 128)
	if n == 0 {
		return ""
	}
	return syscall.UTF16ToString(buf[:n])
}

func queryProcessExeBase(pid uint32) string {
	hProc, _, _ := procOpenProcess.Call(PROCESS_QUERY_LIMITED_INFORMATION, 0, uintptr(pid))
	if hProc == 0 {
		return ""
	}
	defer procCloseHandle.Call(hProc)

	buf := make([]uint16, 512)
	sz := uint32(len(buf))
	ok, _, _ := procQueryFullProcessImageName.Call(hProc, 0, uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&sz)))
	if ok == 0 || sz == 0 {
		return ""
	}
	full := syscall.UTF16ToString(buf[:sz])
	return filepath.Base(full)
}

func matchingAllowedWindowRects(privacyApp string, privacyWinID uint32, synthetic bool) ([]protocol.LogicalRect, bool) {
	appNeedle := strings.ToLower(strings.TrimSpace(privacyApp))
	if appNeedle == "" && privacyWinID == 0 {
		return nil, false
	}
	wins := listVisibleWindowsWin32(synthetic)
	var rects []protocol.LogicalRect
	for _, w := range wins {
		matched := false
		if privacyWinID > 0 && w.WindowID == privacyWinID {
			matched = true
		} else if appNeedle != "" {
			if strings.Contains(strings.ToLower(w.AppName), appNeedle) ||
				strings.Contains(strings.ToLower(w.BundleOrExe), appNeedle) ||
				strings.Contains(strings.ToLower(w.Title), appNeedle) {
				matched = true
			}
		}
		if matched {
			rects = append(rects, w.Frame)
		}
	}
	return rects, true
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
