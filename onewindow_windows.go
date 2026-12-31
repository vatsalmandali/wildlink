//go:build windows

package main

import (
	"fmt"
	"log"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

// One window. Opening Wild Link again (from the Start menu, the desktop, the tray icon
// or a notification) used to start another browser app window every time, and people
// ended up with a pile of identical windows. Now it looks for the window that is
// already open and brings that one to the front, restored if it was minimised; only
// when there is none does it start one.
//
// Two launches can come in the same second (a double click), before the first window
// is on screen. A lock shared by every copy of this program makes the second wait for
// the first one's window, and then show that.

var (
	pCreateMutexW = kernel32.NewProc("CreateMutexW")
	pReleaseMutex = kernel32.NewProc("ReleaseMutex")
)

var (
	appScanMu  sync.Mutex
	appScanCB  uintptr // made once: Windows callbacks are never given back
	appScanHit uintptr
)

// findAppWindow returns the Wild Link window nearest the front (a minimised one
// counts), or 0 when none is open.
func findAppWindow() uintptr {
	appScanMu.Lock()
	defer appScanMu.Unlock()
	if appScanCB == 0 {
		appScanCB = syscall.NewCallback(func(hwnd, _ uintptr) uintptr {
			if v, _, _ := pIsWindowVisible.Call(hwnd); v != 0 &&
				isAppWindowTitle(windowText(pGetWindowTextW, hwnd)) &&
				strings.HasPrefix(windowText(pGetClassNameW, hwnd), appWindowClass) {
				appScanHit = hwnd
				return 0 // windows come front to back, so the first is the one to show
			}
			return 1 // keep going
		})
	}
	appScanHit = 0
	pEnumWindows.Call(appScanCB, 0)
	return appScanHit
}

// showOneWindow brings the open Wild Link window to the front. If there is none it
// calls launch to start one, holds the lock until that window is on screen, and puts
// it in front (launch reports whether a window of ours is on its way).
func showOneWindow(launch func() bool) {
	runtime.LockOSThread() // a Windows lock belongs to the thread that took it
	defer runtime.UnlockOSThread()
	name, _ := syscall.UTF16PtrFromString(fmt.Sprintf(`Local\WildLinkWindow-%d`, httpPort))
	if h, _, _ := pCreateMutexW.Call(0, 0, uintptr(unsafe.Pointer(name))); h != 0 {
		defer syscall.CloseHandle(syscall.Handle(h))
		// Never wait for ever: without the lock the worst case is a second window.
		if r, _ := syscall.WaitForSingleObject(syscall.Handle(h), 12000); r == 0 || r == 0x80 /*abandoned*/ {
			defer pReleaseMutex.Call(h)
		}
	}
	if hwnd := findAppWindow(); hwnd != 0 {
		if !bringToFront(hwnd) {
			log.Printf("window: Windows kept the open window behind")
		}
		return
	}
	if !launch() {
		return
	}
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
		if hwnd := findAppWindow(); hwnd != 0 {
			// The browser sometimes opens it behind whatever is in front.
			if !bringToFront(hwnd) {
				log.Printf("window: Windows kept the new window behind")
			}
			return
		}
	}
}
