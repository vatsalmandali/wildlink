//go:build windows

package main

import (
	"log"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

// Edge and Chrome build an app window's taskbar icon from the page's favicon, which
// they keep at 16 or 32 pixels and stretch, so on the taskbar it comes out soft.
// Windows lets a program hand any window an icon, so ours gets the real one from the
// .ico, at the size its screen wants. The browser puts its own back whenever the page
// loads, which is why this keeps watching instead of doing it once.

var (
	pEnumWindows         = user32.NewProc("EnumWindows")
	pIsWindowVisible     = user32.NewProc("IsWindowVisible")
	pGetWindowTextW      = user32.NewProc("GetWindowTextW")
	pGetClassNameW       = user32.NewProc("GetClassNameW")
	pSendMessageTimeoutW = user32.NewProc("SendMessageTimeoutW")
	pGetDpiForWindow     = user32.NewProc("GetDpiForWindow") // Windows 10 1607 and later
)

const (
	appWindowTitle = "Wild Link"        // the page's <title>: an app window shows only that
	appWindowClass = "Chrome_WidgetWin" // Edge and Chrome top-level windows
)

func keepWindowIcon(iconPath string) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("window icon: %v", r)
		}
	}()
	path := syscall.StringToUTF16Ptr(iconPath)
	loaded := map[uintptr]uintptr{} // pixel size -> icon handle, kept for as long as we run
	icon := func(px uintptr) uintptr {
		if h, ok := loaded[px]; ok {
			return h
		}
		h, _, _ := pLoadImageW.Call(0, uintptr(unsafe.Pointer(path)), 1 /*IMAGE_ICON*/, px, px, 0x10 /*LR_LOADFROMFILE*/)
		loaded[px] = h
		return h
	}
	send := func(hwnd, msg, wparam, lparam uintptr) uintptr {
		var result uintptr // a busy browser must never hold us up
		pSendMessageTimeoutW.Call(hwnd, msg, wparam, lparam, 0x0002 /*SMTO_ABORTIFHUNG*/, 300, uintptr(unsafe.Pointer(&result)))
		return result
	}

	var found []uintptr
	text := func(p *syscall.LazyProc, hwnd uintptr) string {
		var buf [128]uint16
		n, _, _ := p.Call(hwnd, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
		return syscall.UTF16ToString(buf[:n])
	}
	each := syscall.NewCallback(func(hwnd, _ uintptr) uintptr {
		if v, _, _ := pIsWindowVisible.Call(hwnd); v != 0 &&
			text(pGetWindowTextW, hwnd) == appWindowTitle &&
			strings.HasPrefix(text(pGetClassNameW, hwnd), appWindowClass) {
			found = append(found, hwnd)
		}
		return 1 // keep going
	})
	hasDPI := pGetDpiForWindow.Find() == nil

	for {
		found = found[:0]
		pEnumWindows.Call(each, 0)
		for _, hwnd := range found {
			dpi := uintptr(96)
			if hasDPI {
				if d, _, _ := pGetDpiForWindow.Call(hwnd); d != 0 {
					dpi = d
				}
			}
			// 1 = ICON_BIG (taskbar, Alt+Tab), 0 = ICON_SMALL
			for which, base := range map[uintptr]uintptr{1: 32, 0: 16} {
				want := icon(base * dpi / 96)
				if want != 0 && send(hwnd, 0x7F /*WM_GETICON*/, which, 0) != want {
					send(hwnd, 0x80 /*WM_SETICON*/, which, want)
				}
			}
		}
		time.Sleep(1500 * time.Millisecond)
	}
}
