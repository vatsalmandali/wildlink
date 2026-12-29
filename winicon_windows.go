//go:build windows

package main

import (
	"log"
	"runtime"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

// Edge and Chrome build an app window's taskbar icon from the page's favicon, which
// they keep at 16 or 32 pixels and stretch, so on the taskbar it comes out soft.
// Windows lets a program hand any window an icon, so ours gets the real one from the
// .ico, at the size its screen wants. The browser puts its own back whenever the page
// loads and every time the title changes, which is why this keeps watching instead of
// doing it once. The title changes with every unread message ("(3) Wild Link"), so the
// window has to be recognised with a count in front as well: when it was not, the
// taskbar went back to the soft icon for as long as anything was unread.

var (
	pEnumWindows         = user32.NewProc("EnumWindows")
	pIsWindowVisible     = user32.NewProc("IsWindowVisible")
	pGetWindowTextW      = user32.NewProc("GetWindowTextW")
	pGetClassNameW       = user32.NewProc("GetClassNameW")
	pSendMessageTimeoutW = user32.NewProc("SendMessageTimeoutW")
	pGetDpiForWindow     = user32.NewProc("GetDpiForWindow") // Windows 10 1607 and later
)

const appWindowClass = "Chrome_WidgetWin" // Edge and Chrome top-level windows

// appWindowTitle is the page's <title>: an app window shows only that. (A variable so a
// test build can watch a window of its own and leave the real one alone.)
var appWindowTitle = "Wild Link"

// isAppWindowTitle reports whether a window title is ours: the bare title, or the title
// with the unread count the page puts in front, "(3) Wild Link" or "(99+) Wild Link".
// A browser tab that merely mentions Wild Link does not match: an ordinary browser
// window ends its title with the browser's name.
func isAppWindowTitle(t string) bool {
	if t == appWindowTitle {
		return true
	}
	count, ok := strings.CutSuffix(t, ") "+appWindowTitle)
	if !ok || !strings.HasPrefix(count, "(") {
		return false
	}
	digits := strings.TrimSuffix(count[1:], "+")
	if digits == "" || len(digits) > 6 {
		return false
	}
	for _, c := range digits {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

func keepWindowIcon(iconPath string) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("window icon: %v", r)
		}
	}()
	runtime.LockOSThread() // the taskbar badge is set through COM, which is tied to a thread
	badges := newTaskbarBadges()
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
	var unread []int // the count in each found window's title
	text := func(p *syscall.LazyProc, hwnd uintptr) string {
		var buf [128]uint16
		n, _, _ := p.Call(hwnd, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
		return syscall.UTF16ToString(buf[:n])
	}
	each := syscall.NewCallback(func(hwnd, _ uintptr) uintptr {
		if v, _, _ := pIsWindowVisible.Call(hwnd); v != 0 {
			if title := text(pGetWindowTextW, hwnd); isAppWindowTitle(title) &&
				strings.HasPrefix(text(pGetClassNameW, hwnd), appWindowClass) {
				found, unread = append(found, hwnd), append(unread, unreadInTitle(title))
			}
		}
		return 1 // keep going
	})
	hasDPI := pGetDpiForWindow.Find() == nil

	for {
		found, unread = found[:0], unread[:0]
		pEnumWindows.Call(each, 0)
		badges.forget(found)
		for i, hwnd := range found {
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
			badges.show(hwnd, unread[i], dpi)
		}
		time.Sleep(300 * time.Millisecond) // short: the browser's icon is back after every new message
	}
}
