//go:build windows

package main

// The native Windows "Open" dialog. Files picked here are sent straight from where
// they are, with no copy and no wait, which matters for big videos.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"runtime"
	"sync"
	"syscall"
	"unsafe"
)

const nativePickerAvailable = true

var (
	comdlg32              = syscall.NewLazyDLL("comdlg32.dll")
	pGetOpenFileNameW     = comdlg32.NewProc("GetOpenFileNameW")
	pCommDlgExtendedError = comdlg32.NewProc("CommDlgExtendedError")
	pGetForegroundWindow  = user32.NewProc("GetForegroundWindow")
	pickMu                sync.Mutex
)

type openFileNameW struct {
	lStructSize       uint32
	hwndOwner         uintptr
	hInstance         uintptr
	lpstrFilter       *uint16
	lpstrCustomFilter *uint16
	nMaxCustFilter    uint32
	nFilterIndex      uint32
	lpstrFile         *uint16
	nMaxFile          uint32
	lpstrFileTitle    *uint16
	nMaxFileTitle     uint32
	lpstrInitialDir   *uint16
	lpstrTitle        *uint16
	flags             uint32
	nFileOffset       uint16
	nFileExtension    uint16
	lpstrDefExt       *uint16
	lCustData         uintptr
	lpfnHook          uintptr
	lpTemplateName    *uint16
	pvReserved        uintptr
	dwReserved        uint32
	flagsEx           uint32
}

// doubleNul builds a Windows filter string: "a\0b\0c\0d\0\0".
func doubleNul(parts ...string) []uint16 {
	var out []uint16
	for _, p := range parts {
		u, _ := syscall.UTF16FromString(p)
		out = append(out, u...)
	}
	return append(out, 0)
}

// splitMulti reads the dialog's result: a single path, or a folder followed by names.
func splitMulti(buf []uint16) []string {
	var parts []string
	start := 0
	for i := 0; i < len(buf); i++ {
		if buf[i] == 0 {
			if i == start {
				break
			}
			parts = append(parts, syscall.UTF16ToString(buf[start:i]))
			start = i + 1
		}
	}
	if len(parts) <= 1 {
		return parts
	}
	out := make([]string, 0, len(parts)-1)
	for _, n := range parts[1:] {
		out = append(out, filepath.Join(parts[0], n))
	}
	return out
}

func pickFiles(media bool) ([]string, error) {
	type result struct {
		paths []string
		err   error
	}
	ch := make(chan result, 1)
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		buf := make([]uint16, 1<<16)
		filter := doubleNul("All files", "*.*")
		title := "Send files"
		if media {
			filter = doubleNul("Photos and videos", "*.jpg;*.jpeg;*.png;*.gif;*.webp;*.heic;*.bmp;*.avif;*.mp4;*.mov;*.m4v;*.webm;*.mkv;*.avi;*.wmv",
				"All files", "*.*")
			title = "Send photos or videos"
		}
		titleW, _ := syscall.UTF16PtrFromString(title)
		owner, _, _ := pGetForegroundWindow.Call()
		ofn := openFileNameW{
			hwndOwner: owner, lpstrFilter: &filter[0], nFilterIndex: 1,
			lpstrFile: &buf[0], nMaxFile: uint32(len(buf)), lpstrTitle: titleW,
			// EXPLORER | ALLOWMULTISELECT | FILEMUSTEXIST | PATHMUSTEXIST | NOCHANGEDIR | HIDEREADONLY
			flags: 0x00080000 | 0x00000200 | 0x00001000 | 0x00000800 | 0x00000008 | 0x00000004,
		}
		ofn.lStructSize = uint32(unsafe.Sizeof(ofn))
		r, _, _ := pGetOpenFileNameW.Call(uintptr(unsafe.Pointer(&ofn)))
		runtime.KeepAlive(filter)
		runtime.KeepAlive(buf)
		if r == 0 {
			if code, _, _ := pCommDlgExtendedError.Call(); code != 0 {
				ch <- result{nil, fmt.Errorf("file dialog error %#x", code)}
				return
			}
			ch <- result{nil, nil} // cancelled
			return
		}
		ch <- result{splitMulti(buf), nil}
	}()
	r := <-ch
	return r.paths, r.err
}

func (a *App) handlePickFiles(w http.ResponseWriter, r *http.Request) {
	var req struct{ Media bool }
	json.NewDecoder(r.Body).Decode(&req)
	if !pickMu.TryLock() {
		http.Error(w, "a file dialog is already open", 409)
		return
	}
	defer pickMu.Unlock()
	paths, err := pickFiles(req.Media)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	if paths == nil {
		paths = []string{}
	}
	json.NewEncoder(w).Encode(map[string]any{"paths": paths})
}
