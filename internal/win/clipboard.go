//go:build windows

package win

import (
	"syscall"
	"unsafe"
)

// Clipboard bindings. Everything that touches the clipboard goes through these
// helpers: opening it, enumerating formats, copying one format into Go memory
// and putting a block back. The clipboard is owned by the whole session, so a
// failed OpenClipboard is normal and the caller retries.

const (
	CF_TEXT        = 1
	CF_BITMAP      = 2
	CF_DIB         = 8
	CF_UNICODETEXT = 13
	CF_HDROP       = 15
	CF_DIBV5       = 17

	GMEM_MOVEABLE      = 0x0042
	WM_CLIPBOARDUPDATE = 0x031D
)

var (
	dllUser32Clip   = syscall.NewLazyDLL("user32.dll")
	dllKernel32Clip = syscall.NewLazyDLL("kernel32.dll")

	pOpenClipboard        = dllUser32Clip.NewProc("OpenClipboard")
	pCloseClipboard       = dllUser32Clip.NewProc("CloseClipboard")
	pEmptyClipboard       = dllUser32Clip.NewProc("EmptyClipboard")
	pGetClipboardData     = dllUser32Clip.NewProc("GetClipboardData")
	pSetClipboardData     = dllUser32Clip.NewProc("SetClipboardData")
	pEnumClipboardFormats = dllUser32Clip.NewProc("EnumClipboardFormats")
	pIsClipboardFormat    = dllUser32Clip.NewProc("IsClipboardFormatAvailable")
	pRegisterClipFormat   = dllUser32Clip.NewProc("RegisterClipboardFormatW")
	pAddClipboardListener = dllUser32Clip.NewProc("AddClipboardFormatListener")
	pDelClipboardListener = dllUser32Clip.NewProc("RemoveClipboardFormatListener")
	pClipboardSequence    = dllUser32Clip.NewProc("GetClipboardSequenceNumber")
	pGetClipboardOwner    = dllUser32Clip.NewProc("GetClipboardOwner")

	pGlobalAlloc  = dllKernel32Clip.NewProc("GlobalAlloc")
	pGlobalFree   = dllKernel32Clip.NewProc("GlobalFree")
	pGlobalLock   = dllKernel32Clip.NewProc("GlobalLock")
	pGlobalUnlock = dllKernel32Clip.NewProc("GlobalUnlock")
	pGlobalSize   = dllKernel32Clip.NewProc("GlobalSize")
)

// RegisterClipboardFormat registers (or looks up) a named clipboard format.
func RegisterClipboardFormat(name string) uint32 {
	r, _, _ := pRegisterClipFormat.Call(uintptr(unsafe.Pointer(UTF16Ptr(name))))
	return uint32(r)
}

func OpenClipboard() bool {
	r, _, _ := pOpenClipboard.Call(0)
	return r != 0
}

func CloseClipboard() { pCloseClipboard.Call() }

func EmptyClipboard() bool {
	r, _, _ := pEmptyClipboard.Call()
	return r != 0
}

// ClipboardFormats lists every format currently on the clipboard. The caller
// must hold the clipboard open.
func ClipboardFormats() []uint32 {
	out := make([]uint32, 0, 16)
	var f uint32
	for {
		r, _, _ := pEnumClipboardFormats.Call(uintptr(f))
		if r == 0 {
			break
		}
		f = uint32(r)
		out = append(out, f)
	}
	return out
}

func ClipboardHasFormat(format uint32) bool {
	r, _, _ := pIsClipboardFormat.Call(uintptr(format))
	return r != 0
}

// ClipboardData copies one format into a new byte slice. The clipboard must be
// open. It returns nil when the format is missing or the handle is not memory
// backed.
func ClipboardData(format uint32) []byte {
	h, _, _ := pGetClipboardData.Call(uintptr(format))
	if h == 0 {
		return nil
	}
	size, _, _ := pGlobalSize.Call(h)
	// Sanity bound: an HGLOBAL from the clipboard is never this large, and a
	// bogus size means the format is not a memory block at all.
	if size == 0 || size > 256<<20 {
		return nil
	}
	p, _, _ := pGlobalLock.Call(h)
	if p == 0 {
		return nil
	}
	defer pGlobalUnlock.Call(h)
	out := make([]byte, size)
	copy(out, unsafe.Slice((*byte)(unsafe.Pointer(p)), size))
	return out
}

// ClipboardSetData puts one block on the clipboard. The clipboard must be
// open and empty. Ownership of the block moves to the system on success.
func ClipboardSetData(format uint32, data []byte) bool {
	if len(data) == 0 {
		return false
	}
	h, _, _ := pGlobalAlloc.Call(GMEM_MOVEABLE, uintptr(len(data)))
	if h == 0 {
		return false
	}
	p, _, _ := pGlobalLock.Call(h)
	if p == 0 {
		pGlobalFree.Call(h)
		return false
	}
	copy(unsafe.Slice((*byte)(unsafe.Pointer(p)), len(data)), data)
	pGlobalUnlock.Call(h)
	r, _, _ := pSetClipboardData.Call(uintptr(format), h)
	if r == 0 {
		pGlobalFree.Call(h)
		return false
	}
	return true
}

// ClipboardSequence changes every time the clipboard content changes.
func ClipboardSequence() uint32 {
	r, _, _ := pClipboardSequence.Call()
	return uint32(r)
}

func GetClipboardOwner() HWND {
	r, _, _ := pGetClipboardOwner.Call()
	return HWND(r)
}

// AddClipboardListener asks Windows to post WM_CLIPBOARDUPDATE to the window.
func AddClipboardListener(h HWND) bool {
	r, _, _ := pAddClipboardListener.Call(uintptr(h))
	return r != 0
}

func RemoveClipboardListener(h HWND) bool {
	r, _, _ := pDelClipboardListener.Call(uintptr(h))
	return r != 0
}

// ClipboardSnapshot copies the requested formats while holding the clipboard
// open for as short a time as possible. Only memory backed formats may be
// listed: CF_BITMAP, CF_METAFILEPICT and CF_PALETTE are handles, and passing
// them to GlobalSize would corrupt the process heap. Retries cover the moments
// another process is finishing a copy.
func ClipboardSnapshot(formats []uint32) (map[uint32][]byte, uint32) {
	for attempt := 0; attempt < 8; attempt++ {
		if !OpenClipboard() {
			Sleep(12)
			continue
		}
		seq := ClipboardSequence()
		out := make(map[uint32][]byte, len(formats))
		for _, f := range formats {
			if d := ClipboardData(f); d != nil {
				out[f] = d
			}
		}
		CloseClipboard()
		if len(out) > 0 {
			return out, seq
		}
		Sleep(12)
	}
	return nil, 0
}
