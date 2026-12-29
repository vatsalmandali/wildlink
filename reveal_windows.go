//go:build windows

package main

import (
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

// Show in folder, and opening the WildLink Files folder.
//
// Explorer does the showing, but Windows only lets the program in front put another
// window in front, and this program is never in front: its window belongs to the
// browser. Left alone, Explorer's window opens behind Wild Link (or, on Windows 11, as a
// new tab in an Explorer window that is minimised) and it looks as if nothing happened.
// So after asking Explorer, we find the window it used and bring it forward ourselves.

var (
	pSetForegroundWindow      = user32.NewProc("SetForegroundWindow")
	pGetWindowThreadProcessId = user32.NewProc("GetWindowThreadProcessId")
	pSendInput                = user32.NewProc("SendInput")
	pSetWindowPos             = user32.NewProc("SetWindowPos")
	pAttachThreadInput        = user32.NewProc("AttachThreadInput")
	pBringWindowToTop         = user32.NewProc("BringWindowToTop")
	pIsIconic                 = user32.NewProc("IsIconic")
	pShowWindow               = user32.NewProc("ShowWindow")
	pGetCurrentThreadId       = kernel32.NewProc("GetCurrentThreadId")
)

const explorerWindowClass = "CabinetWClass" // a File Explorer folder window

func windowText(p *syscall.LazyProc, hwnd uintptr) string {
	var buf [520]uint16
	n, _, _ := p.Call(hwnd, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	return syscall.UTF16ToString(buf[:n])
}

var (
	explorerScanMu  sync.Mutex
	explorerScanCB  uintptr // made once: Windows callbacks are never given back
	explorerScanOut map[uintptr]string
)

// explorerWindows lists the open Explorer folder windows (minimised ones too) with
// their titles.
func explorerWindows() map[uintptr]string {
	explorerScanMu.Lock()
	defer explorerScanMu.Unlock()
	if explorerScanCB == 0 {
		explorerScanCB = syscall.NewCallback(func(hwnd, _ uintptr) uintptr {
			if v, _, _ := pIsWindowVisible.Call(hwnd); v != 0 && windowText(pGetClassNameW, hwnd) == explorerWindowClass {
				explorerScanOut[hwnd] = windowText(pGetWindowTextW, hwnd)
			}
			return 1 // keep going
		})
	}
	explorerScanOut = map[uintptr]string{}
	pEnumWindows.Call(explorerScanCB, 0)
	return explorerScanOut
}

// showsFolder reports whether an Explorer window's title is that of a folder: its name
// or its full path, alone or followed by " - File Explorer".
func showsFolder(title, dir string) bool {
	t := strings.ToLower(title)
	for _, want := range []string{strings.ToLower(filepath.Base(dir)), strings.ToLower(dir)} {
		if want != "" && (t == want || strings.HasPrefix(t, want+" - ")) {
			return true
		}
	}
	return false
}

// pickExplorerWindow chooses the window Explorer used for a folder we just asked for:
// a window that wasn't there before, else one whose title has changed since (a new tab
// in it), else, once Explorer has had time (settled), one already showing that folder.
func pickExplorerWindow(before, now map[uintptr]string, dir string, settled bool) uintptr {
	var changed, same uintptr
	for h, title := range now {
		old, was := before[h]
		switch {
		case !was:
			return h
		case old != title:
			changed = h
		case showsFolder(title, dir):
			same = h
		}
	}
	if changed != 0 {
		return changed
	}
	if settled {
		return same
	}
	return 0
}

// bringToFront puts a window in front of everything, restoring it if it is minimised.
func bringToFront(hwnd uintptr) bool {
	if v, _, _ := pIsIconic.Call(hwnd); v != 0 {
		pShowWindow.Call(hwnd, 9 /*SW_RESTORE*/)
	}
	inFront := func() bool {
		front, _, _ := pGetForegroundWindow.Call()
		return front == hwnd
	}
	pSetForegroundWindow.Call(hwnd)
	if inFront() {
		return true
	}
	// Refused, because we are not the program in front. Windows does allow it from the
	// program that sent the last input, so send an input that does nothing (a mouse
	// move of zero) and ask again.
	var nothing struct {
		kind  uint32 // 0 = mouse
		mouse struct {
			dx, dy             int32
			data, flags, clock uint32
			extra              uintptr
		}
	}
	pSendInput.Call(1, uintptr(unsafe.Pointer(&nothing)), unsafe.Sizeof(nothing))
	pSetForegroundWindow.Call(hwnd)
	if inFront() {
		return true
	}
	// Still refused. Sharing input with the window in front, for a moment, makes the
	// request count as coming from it.
	front, _, _ := pGetForegroundWindow.Call()
	me, _, _ := pGetCurrentThreadId.Call()
	other, _, _ := pGetWindowThreadProcessId.Call(front, 0)
	if front != 0 && other != 0 && other != me {
		if ok, _, _ := pAttachThreadInput.Call(me, other, 1); ok != 0 {
			pBringWindowToTop.Call(hwnd)
			pSetForegroundWindow.Call(hwnd)
			pAttachThreadInput.Call(me, other, 0)
		}
	}
	return inFront()
}

// showOnTop lifts a window above the others without giving it the keyboard: always
// allowed, so the folder is at least in plain sight when Windows won't put it in front.
func showOnTop(hwnd uintptr) {
	const noSizeMoveActivate = 0x0001 | 0x0002 | 0x0010
	pSetWindowPos.Call(hwnd, ^uintptr(0) /*HWND_TOPMOST*/, 0, 0, 0, 0, noSizeMoveActivate)
	pSetWindowPos.Call(hwnd, ^uintptr(1) /*HWND_NOTOPMOST*/, 0, 0, 0, 0, noSizeMoveActivate)
}

// raiseExplorer waits for Explorer to show dir and brings that window to the front.
func raiseExplorer(before map[uintptr]string, dir string) {
	runtime.LockOSThread() // sharing input is per thread
	defer runtime.UnlockOSThread()
	defer func() {
		if r := recover(); r != nil {
			log.Printf("show in folder: %v", r)
		}
	}()
	start := time.Now()
	var target uintptr
	for target == 0 && time.Since(start) < 6*time.Second {
		time.Sleep(100 * time.Millisecond)
		target = pickExplorerWindow(before, explorerWindows(), dir, time.Since(start) > 1500*time.Millisecond)
	}
	if target == 0 {
		log.Printf("show in folder: Explorer opened no window for %s", dir)
		return
	}
	for i := 0; i < 8; i++ { // a window that is still opening can lose the front again
		if bringToFront(target) && i > 0 {
			return
		}
		time.Sleep(150 * time.Millisecond)
	}
	showOnTop(target)
	log.Printf("show in folder: Windows kept another window in front; put the folder on top instead")
}

// revealPath opens Explorer with the file selected, in front.
func revealPath(p string) {
	setVisible(p) // Explorer can't select a file it has been told to hide
	before := explorerWindows()
	c := exec.Command("explorer")
	c.SysProcAttr = &syscall.SysProcAttr{CmdLine: `explorer /select,"` + p + `"`}
	if c.Start() == nil {
		go raiseExplorer(before, filepath.Dir(p))
	}
}

// openPath opens a file with its usual program, or a folder in Explorer, in front.
func openPath(p string) {
	st, err := os.Stat(p)
	if err != nil || !st.IsDir() {
		setVisible(p)
		exec.Command("explorer", p).Start()
		return
	}
	before := explorerWindows()
	if exec.Command("explorer", p).Start() == nil {
		go raiseExplorer(before, p)
	}
}

// showFinishedFiles clears the hidden flag from finished files in the given folders.
// Earlier versions left some received files hidden, so on a computer that doesn't show
// hidden files they were missing from the folder altogether. Transfers still under way
// stay hidden, and so does anything Windows itself keeps there (desktop.ini).
func showFinishedFiles(dirs ...string) {
	for _, dir := range dirs {
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			if e.IsDir() || strings.HasPrefix(e.Name(), partPrefix) {
				continue
			}
			p, err := syscall.UTF16PtrFromString(filepath.Join(dir, e.Name()))
			if err != nil {
				continue
			}
			attrs, err := syscall.GetFileAttributes(p)
			if err != nil || attrs&syscall.FILE_ATTRIBUTE_HIDDEN == 0 || attrs&syscall.FILE_ATTRIBUTE_SYSTEM != 0 {
				continue
			}
			syscall.SetFileAttributes(p, visibleAttrs(attrs))
		}
	}
}

// visibleAttrs is a file's attributes without the hidden flag.
func visibleAttrs(attrs uint32) uint32 {
	if attrs &^= syscall.FILE_ATTRIBUTE_HIDDEN; attrs != 0 {
		return attrs
	}
	return syscall.FILE_ATTRIBUTE_NORMAL // "no attributes" has to be said this way
}
