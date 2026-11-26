//go:build windows

package win

import (
	"syscall"
	"unsafe"
)

var (
	dllUser32Layout = syscall.NewLazyDLL("user32.dll")

	pGetKeyboardState   = dllUser32Layout.NewProc("GetKeyboardState")
	pToUnicodeEx        = dllUser32Layout.NewProc("ToUnicodeEx")
	pLoadKeyboardLayout = dllUser32Layout.NewProc("LoadKeyboardLayoutW")
)

// KeyToUnicode translates a virtual key plus scan code into the character the
// current keyboard layout and modifier state produce. The global hook sees VK
// codes only, so this is what makes typing Cyrillic (and any other layout)
// work in the search field.
//
// GetKeyboardState only reports the real state for the foreground thread, so
// the modifier state the hook already tracks is applied explicitly instead.
func KeyToUnicode(vk, scan uint32, shift bool, hkl uintptr) (rune, bool) {
	var state [256]byte
	pGetKeyboardState.Call(uintptr(unsafe.Pointer(&state[0])))
	if shift {
		state[VK_SHIFT] |= 0x80
	}
	if r, _, _ := pGetKeyState.Call(VK_CAPITAL); uint16(r)&1 != 0 {
		state[VK_CAPITAL] = 1
	}
	if hkl == 0 {
		hkl, _, _ = pGetKeyboardLayout.Call(0)
	}
	var out [8]uint16
	n, _, _ := pToUnicodeEx.Call(uintptr(vk), uintptr(scan),
		uintptr(unsafe.Pointer(&state[0])), uintptr(unsafe.Pointer(&out[0])),
		uintptr(len(out)), 0, hkl)
	if int32(n) != 1 {
		return 0, false
	}
	r := rune(out[0])
	if r < 0x20 || r == 0x7F {
		return 0, false
	}
	return r, true
}

var (
	dllKernel32Layout = syscall.NewLazyDLL("kernel32.dll")

	pMultiByteToWideChar = dllKernel32Layout.NewProc("MultiByteToWideChar")
)

// AnsiToUTF8 converts a CF_TEXT block (the system ANSI code page) into UTF-8.
func AnsiToUTF8(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	for len(b) > 0 && b[len(b)-1] == 0 {
		b = b[:len(b)-1]
	}
	if len(b) == 0 {
		return ""
	}
	n, _, _ := pMultiByteToWideChar.Call(0, 0,
		uintptr(unsafe.Pointer(&b[0])), uintptr(len(b)), 0, 0)
	if n == 0 {
		return string(b)
	}
	buf := make([]uint16, n)
	pMultiByteToWideChar.Call(0, 0,
		uintptr(unsafe.Pointer(&b[0])), uintptr(len(b)),
		uintptr(unsafe.Pointer(&buf[0])), n)
	return syscall.UTF16ToString(buf)
}

// ForegroundLayout returns the keyboard layout of the thread that owns the
// foreground window. The history window must call this before it takes the
// focus, so Cyrillic (and any other) input keeps the language the user was
// already typing in instead of the process default.
func ForegroundLayout() uintptr {
	fg := GetForegroundWindow()
	if tid := GetWindowThreadProcessId(fg); tid != 0 {
		if r, _, _ := pGetKeyboardLayout.Call(uintptr(tid)); r != 0 {
			return r
		}
	}
	r, _, _ := pGetKeyboardLayout.Call(0)
	return r
}

// LoadLayout activates a keyboard layout by its id ("00000419" for Russian).
// Used by the tests and available for diagnostics.
func LoadLayout(id string) uintptr {
	r, _, _ := pLoadKeyboardLayout.Call(uintptr(unsafe.Pointer(UTF16Ptr(id))), 1) // KLF_ACTIVATE
	return r
}
