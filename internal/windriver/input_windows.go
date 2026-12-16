//go:build windows

package windriver

import (
	"fmt"
	"math"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf16"
	"unsafe"

	"github.com/guix4ever/niangao/internal/protocol"
)

type winInputEngine struct {
	mu                sync.Mutex
	preempted         bool
	armedMousePreempt bool
	anchorX           int32
	anchorY           int32
	hasAnchor         bool
	lastEscTime       time.Time
	dryRun            bool

	hookThreadID atomic.Uint32
	onPreempted  func(reason string, x, y float64, released bool)
}

func newWinInputEngine(dryRun bool, onPreempted func(reason string, x, y float64, released bool)) *winInputEngine {
	return &winInputEngine{
		dryRun:      dryRun,
		onPreempted: onPreempted,
	}
}

func (e *winInputEngine) setDryRun(v bool) {
	e.mu.Lock()
	e.dryRun = v
	e.mu.Unlock()
}

func (e *winInputEngine) isDryRun() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.dryRun
}

func (e *winInputEngine) isPreempted() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.preempted
}

func (e *winInputEngine) resumeControl() {
	var pt winPOINT
	procGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
	e.mu.Lock()
	e.preempted = false
	e.armedMousePreempt = true
	e.anchorX = pt.X
	e.anchorY = pt.Y
	e.hasAnchor = true
	e.mu.Unlock()
}

func (e *winInputEngine) startLowLevelHooks() {
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()

		tid, _, _ := procGetCurrentThreadId.Call()
		e.hookThreadID.Store(uint32(tid))

		hMod, _, _ := procGetModuleHandleW.Call(0)

		var mouseHook, kbdHook uintptr
		mouseCb := syscall.NewCallback(func(nCode int, wParam uintptr, lParam uintptr) uintptr {
			if nCode >= 0 && lParam != 0 {
				info := (*winMSLLHOOKSTRUCT)(unsafe.Pointer(lParam))
				if info.DwExtraInfo != kNiangaoWinMagic {
					e.observePhysicalMouse(wParam, info.Pt.X, info.Pt.Y)
				}
			}
			r, _, _ := procCallNextHookEx.Call(mouseHook, uintptr(nCode), wParam, lParam)
			return r
		})
		kbdCb := syscall.NewCallback(func(nCode int, wParam uintptr, lParam uintptr) uintptr {
			if nCode >= 0 && lParam != 0 && (wParam == WM_KEYDOWN || wParam == WM_SYSKEYDOWN) {
				info := (*winKBDLLHOOKSTRUCT)(unsafe.Pointer(lParam))
				if info.DwExtraInfo != kNiangaoWinMagic && info.VkCode == 0x1B { // VK_ESCAPE
					e.observePhysicalEscape()
				}
			}
			r, _, _ := procCallNextHookEx.Call(kbdHook, uintptr(nCode), wParam, lParam)
			return r
		})

		mouseHook, _, _ = procSetWindowsHookExW.Call(WH_MOUSE_LL, mouseCb, hMod, 0)
		kbdHook, _, _ = procSetWindowsHookExW.Call(WH_KEYBOARD_LL, kbdCb, hMod, 0)
		defer func() {
			if mouseHook != 0 {
				procUnhookWindowsHookEx.Call(mouseHook)
			}
			if kbdHook != 0 {
				procUnhookWindowsHookEx.Call(kbdHook)
			}
		}()

		var msg winMSG
		for {
			ret, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0)
			if int32(ret) <= 0 {
				break
			}
			procTranslateMessage.Call(uintptr(unsafe.Pointer(&msg)))
			procDispatchMessageW.Call(uintptr(unsafe.Pointer(&msg)))
		}
	}()
}

func (e *winInputEngine) stopLowLevelHooks() {
	tid := e.hookThreadID.Load()
	if tid != 0 {
		procPostThreadMessageW.Call(uintptr(tid), WM_QUIT, 0, 0)
	}
}

func (e *winInputEngine) observePhysicalMouse(wParam uintptr, x, y int32) {
	shouldTrip := false
	e.mu.Lock()
	if e.armedMousePreempt && !e.preempted {
		if wParam == WM_LBUTTONDOWN || wParam == WM_RBUTTONDOWN {
			e.preempted = true
			e.armedMousePreempt = false
			shouldTrip = true
		} else if e.hasAnchor {
			dist := math.Hypot(float64(x-e.anchorX), float64(y-e.anchorY))
			if dist >= 22.0 {
				e.preempted = true
				e.armedMousePreempt = false
				shouldTrip = true
			}
		} else {
			e.anchorX = x
			e.anchorY = y
			e.hasAnchor = true
		}
	}
	e.mu.Unlock()

	if shouldTrip {
		rel := e.releaseAllHeldInputs()
		if e.onPreempted != nil {
			e.onPreempted("physical_mouse_move", float64(x), float64(y), rel)
		}
	}
}

func (e *winInputEngine) observePhysicalEscape() {
	now := time.Now()
	shouldTrip := false
	e.mu.Lock()
	if !e.lastEscTime.IsZero() && now.Sub(e.lastEscTime) <= 450*time.Millisecond && !e.preempted {
		e.preempted = true
		e.armedMousePreempt = false
		shouldTrip = true
	}
	e.lastEscTime = now
	e.mu.Unlock()

	if shouldTrip {
		var pt winPOINT
		procGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
		rel := e.releaseAllHeldInputs()
		if e.onPreempted != nil {
			e.onPreempted("double_escape", float64(pt.X), float64(pt.Y), rel)
		}
	}
}

func (e *winInputEngine) releaseAllHeldInputs() bool {
	if e.isDryRun() {
		return true
	}
	modVKs := []uint16{0x10, 0x11, 0x12, 0x5B, 0x5C, 0xA0, 0xA1, 0xA2, 0xA3, 0xA4, 0xA5} // Shift, Ctrl, Alt, Win
	inputs := make([]winINPUT, 0, len(modVKs)+2)
	for _, vk := range modVKs {
		inputs = append(inputs, makeKeyboardInput(winKEYBDINPUT{
			WVk:         vk,
			DwFlags:     KEYEVENTF_KEYUP,
			DwExtraInfo: kNiangaoWinMagic,
		}))
	}
	inputs = append(inputs,
		winINPUT{
			Type: INPUT_MOUSE,
			Mi: winMOUSEINPUT{
				DwFlags:     MOUSEEVENTF_LEFTUP,
				DwExtraInfo: kNiangaoWinMagic,
			},
		},
		winINPUT{
			Type: INPUT_MOUSE,
			Mi: winMOUSEINPUT{
				DwFlags:     MOUSEEVENTF_RIGHTUP,
				DwExtraInfo: kNiangaoWinMagic,
			},
		},
	)
	sendInputs(inputs)
	return true
}

func sendInputs(inputs []winINPUT) error {
	if len(inputs) == 0 {
		return nil
	}
	n, _, err := procSendInput.Call(
		uintptr(len(inputs)),
		uintptr(unsafe.Pointer(&inputs[0])),
		unsafe.Sizeof(inputs[0]),
	)
	if n == 0 {
		return fmt.Errorf("SendInput failed: %v", err)
	}
	return nil
}

func toVirtualDeskAbs(x, y float64, geom displayGeometry) (int32, int32) {
	vw := maxInt(1, geom.virtW-1)
	vh := maxInt(1, geom.virtH-1)
	nx := int32(math.Round(((x - float64(geom.virtX)) * 65535.0) / float64(vw)))
	ny := int32(math.Round(((y - float64(geom.virtY)) * 65535.0) / float64(vh)))
	if nx < 0 {
		nx = 0
	} else if nx > 65535 {
		nx = 65535
	}
	if ny < 0 {
		ny = 0
	} else if ny > 65535 {
		ny = 65535
	}
	return nx, ny
}

// tryBackgroundPostClick posts client-relative WM_LBUTTONDOWN / WM_LBUTTONUP directly to the child HWND at (x, y)
// without moving the user's physical pointer or stealing foreground focus!
func tryBackgroundPostClick(x, y float64, rightButton bool) (bool, string) {
	pt := winPOINT{X: int32(math.Round(x)), Y: int32(math.Round(y))}
	packedPt := uintptr(uint32(pt.X)) | (uintptr(uint32(pt.Y)) << 32)
	hwnd, _, _ := procWindowFromPoint.Call(packedPt)
	if hwnd == 0 {
		return false, ""
	}
	cls := readClassName(hwnd)
	if !rightButton && strings.EqualFold(cls, "Button") {
		procPostMessageW.Call(hwnd, BM_CLICK, 0, 0)
		return true, "win32_bm_click"
	}
	clientPt := pt
	procScreenToClient.Call(hwnd, uintptr(unsafe.Pointer(&clientPt)))
	lParam := uintptr(uint16(clientPt.X)) | (uintptr(uint16(clientPt.Y)) << 16)
	downMsg := uintptr(WM_LBUTTONDOWN)
	upMsg := uintptr(WM_LBUTTONUP)
	wParam := uintptr(0x0001) // MK_LBUTTON
	if rightButton {
		downMsg = WM_RBUTTONDOWN
		upMsg = WM_RBUTTONUP
		wParam = 0x0002 // MK_RBUTTON
	}
	r1, _, _ := procPostMessageW.Call(hwnd, downMsg, wParam, lParam)
	r2, _, _ := procPostMessageW.Call(hwnd, upMsg, 0, lParam)
	if r1 != 0 && r2 != 0 {
		return true, "win32_postmessage_background"
	}
	return false, ""
}

func (e *winInputEngine) execute(act protocol.GUIActionSpec, geom displayGeometry) (string, error) {
	if e.isDryRun() {
		return "sendinput_dry_run", nil
	}

	switch act.Kind {
	case "move":
		if act.PhysicalMove == nil || !*act.PhysicalMove {
			return "virtual_cursor", nil
		}
		if act.X == nil || act.Y == nil {
			return "", fmt.Errorf("move requires x and y")
		}
		ax, ay := toVirtualDeskAbs(*act.X, *act.Y, geom)
		e.updateAnchor(*act.X, *act.Y)
		err := sendInputs([]winINPUT{{
			Type: INPUT_MOUSE,
			Mi: winMOUSEINPUT{
				Dx:          ax,
				Dy:          ay,
				DwFlags:     MOUSEEVENTF_MOVE | MOUSEEVENTF_ABSOLUTE | MOUSEEVENTF_VIRTUALDESK,
				DwExtraInfo: kNiangaoWinMagic,
			},
		}})
		return "sendinput", err

	case "click", "double_click", "right_click":
		if act.X == nil || act.Y == nil {
			return "", fmt.Errorf("%s requires x and y", act.Kind)
		}
		if act.Background != nil && *act.Background && act.Kind != "double_click" {
			if ok, method := tryBackgroundPostClick(*act.X, *act.Y, act.Kind == "right_click"); ok {
				return method, nil
			}
		}
		ax, ay := toVirtualDeskAbs(*act.X, *act.Y, geom)
		e.updateAnchor(*act.X, *act.Y)

		downFlag := uint32(MOUSEEVENTF_LEFTDOWN)
		upFlag := uint32(MOUSEEVENTF_LEFTUP)
		if act.Kind == "right_click" {
			downFlag = MOUSEEVENTF_RIGHTDOWN
			upFlag = MOUSEEVENTF_RIGHTUP
		}
		clicks := 1
		if act.Kind == "double_click" {
			clicks = 2
		}

		inputs := []winINPUT{{
			Type: INPUT_MOUSE,
			Mi: winMOUSEINPUT{
				Dx:          ax,
				Dy:          ay,
				DwFlags:     MOUSEEVENTF_MOVE | MOUSEEVENTF_ABSOLUTE | MOUSEEVENTF_VIRTUALDESK,
				DwExtraInfo: kNiangaoWinMagic,
			},
		}}
		for i := 0; i < clicks; i++ {
			inputs = append(inputs,
				winINPUT{
					Type: INPUT_MOUSE,
					Mi: winMOUSEINPUT{
						Dx:          ax,
						Dy:          ay,
						DwFlags:     downFlag | MOUSEEVENTF_ABSOLUTE | MOUSEEVENTF_VIRTUALDESK,
						DwExtraInfo: kNiangaoWinMagic,
					},
				},
				winINPUT{
					Type: INPUT_MOUSE,
					Mi: winMOUSEINPUT{
						Dx:          ax,
						Dy:          ay,
						DwFlags:     upFlag | MOUSEEVENTF_ABSOLUTE | MOUSEEVENTF_VIRTUALDESK,
						DwExtraInfo: kNiangaoWinMagic,
					},
				},
			)
		}
		return "sendinput", sendInputs(inputs)

	case "drag":
		if act.X == nil || act.Y == nil || act.ToX == nil || act.ToY == nil {
			return "", fmt.Errorf("drag requires x, y, to_x, to_y")
		}
		sx, sy := toVirtualDeskAbs(*act.X, *act.Y, geom)
		ex, ey := toVirtualDeskAbs(*act.ToX, *act.ToY, geom)
		e.updateAnchor(*act.ToX, *act.ToY)

		if err := sendInputs([]winINPUT{
			{
				Type: INPUT_MOUSE,
				Mi: winMOUSEINPUT{
					Dx:          sx,
					Dy:          sy,
					DwFlags:     MOUSEEVENTF_MOVE | MOUSEEVENTF_ABSOLUTE | MOUSEEVENTF_VIRTUALDESK,
					DwExtraInfo: kNiangaoWinMagic,
				},
			},
			{
				Type: INPUT_MOUSE,
				Mi: winMOUSEINPUT{
					Dx:          sx,
					Dy:          sy,
					DwFlags:     MOUSEEVENTF_LEFTDOWN | MOUSEEVENTF_ABSOLUTE | MOUSEEVENTF_VIRTUALDESK,
					DwExtraInfo: kNiangaoWinMagic,
				},
			},
		}); err != nil {
			return "", err
		}
		const steps = 6
		for s := 1; s <= steps; s++ {
			ix := sx + ((ex-sx)*int32(s))/steps
			iy := sy + ((ey-sy)*int32(s))/steps
			time.Sleep(8 * time.Millisecond)
			_ = sendInputs([]winINPUT{{
				Type: INPUT_MOUSE,
				Mi: winMOUSEINPUT{
					Dx:          ix,
					Dy:          iy,
					DwFlags:     MOUSEEVENTF_MOVE | MOUSEEVENTF_ABSOLUTE | MOUSEEVENTF_VIRTUALDESK,
					DwExtraInfo: kNiangaoWinMagic,
				},
			}})
		}
		err := sendInputs([]winINPUT{{
			Type: INPUT_MOUSE,
			Mi: winMOUSEINPUT{
				Dx:          ex,
				Dy:          ey,
				DwFlags:     MOUSEEVENTF_LEFTUP | MOUSEEVENTF_ABSOLUTE | MOUSEEVENTF_VIRTUALDESK,
				DwExtraInfo: kNiangaoWinMagic,
			},
		}})
		return "sendinput", err

	case "scroll":
		if act.X != nil && act.Y != nil {
			ax, ay := toVirtualDeskAbs(*act.X, *act.Y, geom)
			e.updateAnchor(*act.X, *act.Y)
			_ = sendInputs([]winINPUT{{
				Type: INPUT_MOUSE,
				Mi: winMOUSEINPUT{
					Dx:          ax,
					Dy:          ay,
					DwFlags:     MOUSEEVENTF_MOVE | MOUSEEVENTF_ABSOLUTE | MOUSEEVENTF_VIRTUALDESK,
					DwExtraInfo: kNiangaoWinMagic,
				},
			}})
		}
		dy := int32(-3)
		if act.DeltaY != nil {
			dy = *act.DeltaY
		}
		wheelDelta := uint32(int32(dy * 120))
		err := sendInputs([]winINPUT{{
			Type: INPUT_MOUSE,
			Mi: winMOUSEINPUT{
				MouseData:   wheelDelta,
				DwFlags:     MOUSEEVENTF_WHEEL,
				DwExtraInfo: kNiangaoWinMagic,
			},
		}})
		return "sendinput", err

	case "type":
		if act.Text == "" {
			return "sendinput_unicode", nil
		}
		// Direct UTF-16 KEYEVENTF_UNICODE injection bypasses Chinese/IME candidate windows cleanly!
		u16 := utf16.Encode([]rune(act.Text))
		inputs := make([]winINPUT, 0, len(u16)*2)
		for _, codeUnit := range u16 {
			inputs = append(inputs,
				makeKeyboardInput(winKEYBDINPUT{
					WScan:       codeUnit,
					DwFlags:     KEYEVENTF_UNICODE,
					DwExtraInfo: kNiangaoWinMagic,
				}),
				makeKeyboardInput(winKEYBDINPUT{
					WScan:       codeUnit,
					DwFlags:     KEYEVENTF_UNICODE | KEYEVENTF_KEYUP,
					DwExtraInfo: kNiangaoWinMagic,
				}),
			)
		}
		return "sendinput_unicode", sendInputs(inputs)

	case "key":
		vk, ok := lookupWinVK(act.Key)
		if !ok {
			return "", fmt.Errorf("unsupported Windows key %q", act.Key)
		}
		var modVKs []uint16
		for _, m := range act.Modifiers {
			if mvk, mok := lookupWinModifierVK(m); mok {
				modVKs = append(modVKs, mvk)
			}
		}
		inputs := make([]winINPUT, 0, len(modVKs)*2+2)
		for _, mvk := range modVKs {
			inputs = append(inputs, makeKeyboardInput(winKEYBDINPUT{
				WVk:         mvk,
				DwExtraInfo: kNiangaoWinMagic,
			}))
		}
		inputs = append(inputs,
			makeKeyboardInput(winKEYBDINPUT{
				WVk:         vk,
				DwExtraInfo: kNiangaoWinMagic,
			}),
			makeKeyboardInput(winKEYBDINPUT{
				WVk:         vk,
				DwFlags:     KEYEVENTF_KEYUP,
				DwExtraInfo: kNiangaoWinMagic,
			}),
		)
		for i := len(modVKs) - 1; i >= 0; i-- {
			inputs = append(inputs, makeKeyboardInput(winKEYBDINPUT{
				WVk:         modVKs[i],
				DwFlags:     KEYEVENTF_KEYUP,
				DwExtraInfo: kNiangaoWinMagic,
			}))
		}
		return "sendinput", sendInputs(inputs)

	default:
		return "", fmt.Errorf("unknown action kind %q", act.Kind)
	}
}

func (e *winInputEngine) updateAnchor(x, y float64) {
	e.mu.Lock()
	e.anchorX = int32(math.Round(x))
	e.anchorY = int32(math.Round(y))
	e.hasAnchor = true
	e.mu.Unlock()
}

func lookupWinModifierVK(mod string) (uint16, bool) {
	switch strings.ToLower(strings.TrimSpace(mod)) {
	case "ctrl", "control", "cmd", "command": // Cross-platform note: map cmd -> ctrl on Windows unless explicit win/super
		return 0x11, true // VK_CONTROL
	case "shift":
		return 0x10, true // VK_SHIFT
	case "alt", "option", "opt":
		return 0x12, true // VK_MENU
	case "win", "windows", "super", "meta":
		return 0x5B, true // VK_LWIN
	default:
		return 0, false
	}
}

func lookupWinVK(key string) (uint16, bool) {
	k := strings.ToLower(strings.TrimSpace(key))
	if len(k) == 1 {
		ch := k[0]
		if ch >= 'a' && ch <= 'z' {
			return uint16(ch - 'a' + 'A'), true
		}
		if ch >= '0' && ch <= '9' {
			return uint16(ch), true
		}
	}
	switch k {
	case "return", "enter":
		return 0x0D, true
	case "tab":
		return 0x09, true
	case "space":
		return 0x20, true
	case "backspace", "back":
		return 0x08, true
	case "delete", "del":
		return 0x2E, true
	case "esc", "escape":
		return 0x1B, true
	case "left":
		return 0x25, true
	case "up":
		return 0x26, true
	case "right":
		return 0x27, true
	case "down":
		return 0x28, true
	case "home":
		return 0x24, true
	case "end":
		return 0x23, true
	case "pageup", "pgup":
		return 0x21, true
	case "pagedown", "pgdn":
		return 0x22, true
	case "f1":
		return 0x70, true
	case "f2":
		return 0x71, true
	case "f3":
		return 0x72, true
	case "f4":
		return 0x73, true
	case "f5":
		return 0x74, true
	case "f6":
		return 0x75, true
	case "f7":
		return 0x76, true
	case "f8":
		return 0x77, true
	case "f9":
		return 0x78, true
	case "f10":
		return 0x79, true
	case "f11":
		return 0x7A, true
	case "f12":
		return 0x7B, true
	case "-", "minus":
		return 0xBD, true
	case "=", "+", "plus", "equal":
		return 0xBB, true
	case "/":
		return 0xBF, true
	case ".":
		return 0xBE, true
	case ",":
		return 0xBC, true
	default:
		return 0, false
	}
}
