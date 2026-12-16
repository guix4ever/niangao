//go:build windows

package windriver

import (
	"syscall"
	"unsafe"
)

var (
	modUser32   = syscall.NewLazyDLL("user32.dll")
	modGdi32    = syscall.NewLazyDLL("gdi32.dll")
	modShcore   = syscall.NewLazyDLL("shcore.dll")
	modDwmapi   = syscall.NewLazyDLL("dwmapi.dll")
	modKernel32 = syscall.NewLazyDLL("kernel32.dll")

	procSetProcessDpiAwarenessContext = modUser32.NewProc("SetProcessDpiAwarenessContext")
	procSetProcessDPIAware            = modUser32.NewProc("SetProcessDPIAware")
	procSetProcessDpiAwareness        = modShcore.NewProc("SetProcessDpiAwareness")
	procGetDpiForSystem               = modUser32.NewProc("GetDpiForSystem")
	procGetSystemMetrics              = modUser32.NewProc("GetSystemMetrics")

	procGetDC                  = modUser32.NewProc("GetDC")
	procReleaseDC              = modUser32.NewProc("ReleaseDC")
	procCreateCompatibleDC     = modGdi32.NewProc("CreateCompatibleDC")
	procDeleteDC               = modGdi32.NewProc("DeleteDC")
	procCreateDIBSection       = modGdi32.NewProc("CreateDIBSection")
	procSelectObject           = modGdi32.NewProc("SelectObject")
	procDeleteObject           = modGdi32.NewProc("DeleteObject")
	procBitBlt                 = modGdi32.NewProc("BitBlt")

	procEnumWindows              = modUser32.NewProc("EnumWindows")
	procEnumChildWindows         = modUser32.NewProc("EnumChildWindows")
	procIsWindowVisible          = modUser32.NewProc("IsWindowVisible")
	procIsWindowEnabled          = modUser32.NewProc("IsWindowEnabled")
	procGetWindowTextLengthW     = modUser32.NewProc("GetWindowTextLengthW")
	procGetWindowTextW           = modUser32.NewProc("GetWindowTextW")
	procGetClassNameW            = modUser32.NewProc("GetClassNameW")
	procGetWindowRect            = modUser32.NewProc("GetWindowRect")
	procGetForegroundWindow      = modUser32.NewProc("GetForegroundWindow")
	procSetForegroundWindow      = modUser32.NewProc("SetForegroundWindow")
	procGetWindowThreadProcessId = modUser32.NewProc("GetWindowThreadProcessId")
	procWindowFromPoint          = modUser32.NewProc("WindowFromPoint")
	procScreenToClient           = modUser32.NewProc("ScreenToClient")
	procSendMessageTimeoutW      = modUser32.NewProc("SendMessageTimeoutW")
	procPostMessageW             = modUser32.NewProc("PostMessageW")
	procDwmGetWindowAttribute    = modDwmapi.NewProc("DwmGetWindowAttribute")

	procOpenProcess               = modKernel32.NewProc("OpenProcess")
	procCloseHandle               = modKernel32.NewProc("CloseHandle")
	procQueryFullProcessImageName = modKernel32.NewProc("QueryFullProcessImageNameW")
	procGetCurrentThreadId        = modKernel32.NewProc("GetCurrentThreadId")
	procGetModuleHandleW          = modKernel32.NewProc("GetModuleHandleW")

	procSendInput             = modUser32.NewProc("SendInput")
	procGetCursorPos          = modUser32.NewProc("GetCursorPos")
	procSetWindowsHookExW     = modUser32.NewProc("SetWindowsHookExW")
	procUnhookWindowsHookEx   = modUser32.NewProc("UnhookWindowsHookEx")
	procCallNextHookEx        = modUser32.NewProc("CallNextHookEx")
	procGetMessageW           = modUser32.NewProc("GetMessageW")
	procTranslateMessage      = modUser32.NewProc("TranslateMessage")
	procDispatchMessageW      = modUser32.NewProc("DispatchMessageW")
	procPostThreadMessageW    = modUser32.NewProc("PostThreadMessageW")
	procRegisterClassExW      = modUser32.NewProc("RegisterClassExW")
	procCreateWindowExW       = modUser32.NewProc("CreateWindowExW")
	procDestroyWindow         = modUser32.NewProc("DestroyWindow")
	procDefWindowProcW        = modUser32.NewProc("DefWindowProcW")
	procShowWindow            = modUser32.NewProc("ShowWindow")
	procUpdateLayeredWindow   = modUser32.NewProc("UpdateLayeredWindow")
	procSetWindowDisplayAffin = modUser32.NewProc("SetWindowDisplayAffinity")
	procMessageBoxW           = modUser32.NewProc("MessageBoxW")
)

const (
	kNiangaoWinMagic uintptr = 0x534B5944 // "SKYD" stamped on dwExtraInfo

	SM_CXSCREEN        = 0
	SM_CYSCREEN        = 1
	SM_XVIRTUALSCREEN  = 76
	SM_YVIRTUALSCREEN  = 77
	SM_CXVIRTUALSCREEN = 78
	SM_CYVIRTUALSCREEN = 79

	SRCCOPY    = 0x00CC0020
	CAPTUREBLT = 0x40000000
	BI_RGB     = 0

	DWMWA_EXTENDED_FRAME_BOUNDS = 9
	DWMWA_CLOAKED               = 14

	PROCESS_QUERY_LIMITED_INFORMATION = 0x1000

	INPUT_MOUSE    = 0
	INPUT_KEYBOARD = 1

	MOUSEEVENTF_MOVE        = 0x0001
	MOUSEEVENTF_LEFTDOWN    = 0x0002
	MOUSEEVENTF_LEFTUP      = 0x0004
	MOUSEEVENTF_RIGHTDOWN   = 0x0008
	MOUSEEVENTF_RIGHTUP     = 0x0010
	MOUSEEVENTF_WHEEL       = 0x0800
	MOUSEEVENTF_HWHEEL      = 0x01000
	MOUSEEVENTF_VIRTUALDESK = 0x4000
	MOUSEEVENTF_ABSOLUTE    = 0x8000

	KEYEVENTF_KEYUP   = 0x0002
	KEYEVENTF_UNICODE = 0x0004

	WH_KEYBOARD_LL = 13
	WH_MOUSE_LL    = 14

	WM_QUIT        = 0x0012
	WM_SETTEXT     = 0x000C
	WM_GETTEXT     = 0x000D
	WM_GETTEXTLEN  = 0x000E
	WM_KEYDOWN     = 0x0100
	WM_SYSKEYDOWN  = 0x0104
	WM_MOUSEMOVE   = 0x0200
	WM_LBUTTONDOWN = 0x0201
	WM_LBUTTONUP   = 0x0202
	WM_RBUTTONDOWN = 0x0204
	WM_RBUTTONUP   = 0x0205
	BM_CLICK       = 0x00F5

	SMTO_ABORTIFHUNG = 0x0002

	WS_POPUP          = 0x80000000
	WS_EX_TOPMOST     = 0x00000008
	WS_EX_TRANSPARENT = 0x00000020
	WS_EX_TOOLWINDOW  = 0x00000080
	WS_EX_LAYERED     = 0x00080000
	WS_EX_NOACTIVATE  = 0x08000000

	SW_SHOWNOACTIVATE = 4
	ULW_ALPHA         = 0x00000002
	AC_SRC_OVER       = 0x00
	AC_SRC_ALPHA      = 0x01

	// WDA_EXCLUDEFROMCAPTURE hides the AI overlay window from all Windows 10 2004+ / Windows 11 screen captures!
	WDA_EXCLUDEFROMCAPTURE = 0x00000011

	MB_YESNO         = 0x00000004
	MB_ICONWARNING   = 0x00000030
	MB_SETFOREGROUND = 0x00010000
	MB_TOPMOST       = 0x00040000
	IDYES            = 6
)

type winPOINT struct {
	X int32
	Y int32
}

type winSIZE struct {
	CX int32
	CY int32
}

type winRECT struct {
	Left   int32
	Top    int32
	Right  int32
	Bottom int32
}

type winBITMAPINFOHEADER struct {
	BiSize          uint32
	BiWidth         int32
	BiHeight        int32
	BiPlanes        uint16
	BiBitCount      uint16
	BiCompression   uint32
	BiSizeImage     uint32
	BiXPelsPerMeter int32
	BiYPelsPerMeter int32
	BiClrUsed       uint32
	BiClrImportant  uint32
}

type winBITMAPINFO struct {
	BmiHeader winBITMAPINFOHEADER
	BmiColors [1]uint32
}

type winBLENDFUNCTION struct {
	BlendOp             byte
	BlendFlags          byte
	SourceConstantAlpha byte
	AlphaFormat         byte
}

// winMOUSEINPUT matches C MOUSEINPUT (32 bytes on 64-bit Windows, 24 bytes on 32-bit Windows).
type winMOUSEINPUT struct {
	Dx          int32
	Dy          int32
	MouseData   uint32
	DwFlags     uint32
	Time        uint32
	DwExtraInfo uintptr
}

type winKEYBDINPUT struct {
	WVk         uint16
	WScan       uint16
	DwFlags     uint32
	Time        uint32
	DwExtraInfo uintptr
}

// winINPUT matches C INPUT union size (40 bytes on amd64/arm64, 28 bytes on 386).
type winINPUT struct {
	Type uint32
	Mi   winMOUSEINPUT
}

func makeKeyboardInput(ki winKEYBDINPUT) winINPUT {
	var in winINPUT
	in.Type = INPUT_KEYBOARD
	*(*winKEYBDINPUT)(unsafe.Pointer(&in.Mi)) = ki
	return in
}

type winMSLLHOOKSTRUCT struct {
	Pt          winPOINT
	MouseData   uint32
	Flags       uint32
	Time        uint32
	DwExtraInfo uintptr
}

type winKBDLLHOOKSTRUCT struct {
	VkCode      uint32
	ScanCode    uint32
	Flags       uint32
	Time        uint32
	DwExtraInfo uintptr
}

type winMSG struct {
	Hwnd    uintptr
	Message uint32
	WParam  uintptr
	LParam  uintptr
	Time    uint32
	Pt      winPOINT
}

type winWNDCLASSEXW struct {
	CbSize        uint32
	Style         uint32
	LpfnWndProc   uintptr
	CbClsExtra    int32
	CbWndExtra    int32
	HInstance     uintptr
	HIcon         uintptr
	HCursor       uintptr
	HbrBackground uintptr
	LpszMenuName  *uint16
	LpszClassName *uint16
	HIconSm       uintptr
}
