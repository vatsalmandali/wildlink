//go:build windows

package main

import (
	"strconv"
	"strings"
	"syscall"
	"unsafe"
)

// The unread count on the taskbar button: a red badge with the number on the corner of
// the icon, the way Teams and Outlook show it. Windows calls it an overlay icon and
// lets any program set one for any window, which matters because the window belongs
// to the browser. The count is read from the window's title, where the page already
// puts it ("(3) Wild Link"), so the badge always says what the window says.

var (
	ole32             = syscall.NewLazyDLL("ole32.dll")
	gdi32             = syscall.NewLazyDLL("gdi32.dll")
	pCoInitializeEx   = ole32.NewProc("CoInitializeEx")
	pCoCreateInstance = ole32.NewProc("CoCreateInstance")
	pCreateCompatDC   = gdi32.NewProc("CreateCompatibleDC")
	pCreateDIBSection = gdi32.NewProc("CreateDIBSection")
	pCreateBitmap     = gdi32.NewProc("CreateBitmap")
	pCreateFontW      = gdi32.NewProc("CreateFontW")
	pSelectObject     = gdi32.NewProc("SelectObject")
	pDeleteObject     = gdi32.NewProc("DeleteObject")
	pDeleteDC         = gdi32.NewProc("DeleteDC")
	pSetTextColor     = gdi32.NewProc("SetTextColor")
	pSetBkMode        = gdi32.NewProc("SetBkMode")
	pGdiFlush         = gdi32.NewProc("GdiFlush")
	pDrawTextW        = user32.NewProc("DrawTextW")
	pCreateIconInd    = user32.NewProc("CreateIconIndirect")
)

type winGUID struct {
	a    uint32
	b, c uint16
	d    [8]byte
}

var (
	clsidTaskbarList = winGUID{0x56FDF344, 0xFD6D, 0x11D0, [8]byte{0x95, 0x8A, 0x00, 0x60, 0x97, 0xC9, 0xA0, 0x90}}
	iidTaskbarList3  = winGUID{0xEA1AFB91, 0x9E28, 0x4B86, [8]byte{0x90, 0xE9, 0x9E, 0x9F, 0x8A, 0x5E, 0xEF, 0xAF}}
)

// unreadInTitle reads the count out of a window title: 3 for "(3) Wild Link", and 0
// for the bare title or anything else.
func unreadInTitle(t string) int {
	count, ok := strings.CutSuffix(t, ") "+appWindowTitle)
	if !ok || !strings.HasPrefix(count, "(") {
		return 0
	}
	n, err := strconv.Atoi(strings.TrimSuffix(count[1:], "+"))
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// badgeText is what the badge says for a count.
func badgeText(n int) string {
	if n > 99 {
		return "99+"
	}
	return strconv.Itoa(n)
}

// badgePixels draws the badge: a red disc with the number in white, px by px, as
// BGRA with the colour already multiplied by its opacity (what Windows icons want).
// ink is how much of each pixel the number covers, 0 to 255, as drawn by Windows; the
// number is moved so that its ink, not its line box, sits in the middle of the disc.
func badgePixels(px int, ink []byte) []byte {
	minX, minY, maxX, maxY := px, px, -1, -1
	for y := 0; y < px; y++ {
		for x := 0; x < px; x++ {
			if ink[y*px+x] > 24 {
				minX, minY, maxX, maxY = min(minX, x), min(minY, y), max(maxX, x), max(maxY, y)
			}
		}
	}
	dx, dy := 0, 0
	if maxX >= 0 {
		dx, dy = (px-1-minX-maxX)/2, (px-1-minY-maxY)/2
	}
	out := make([]byte, px*px*4)
	c, r := float64(px)/2, float64(px)/2
	const sub = 4 // each pixel is sampled 4x4 for a smooth edge
	for y := 0; y < px; y++ {
		for x := 0; x < px; x++ {
			inside := 0
			for sy := 0; sy < sub; sy++ {
				for sx := 0; sx < sub; sx++ {
					fx, fy := float64(x)+(float64(sx)+.5)/sub-c, float64(y)+(float64(sy)+.5)/sub-c
					if fx*fx+fy*fy <= r*r {
						inside++
					}
				}
			}
			alpha := float64(inside) / (sub * sub)
			t := 0.0
			if sx, sy := x-dx, y-dy; sx >= 0 && sx < px && sy >= 0 && sy < px {
				t = float64(ink[sy*px+sx]) / 255
			}
			// red (255, 59, 48) under white
			red, green, blue := 255.0, 59+(255-59)*t, 48+(255-48)*t
			i := (y*px + x) * 4
			out[i], out[i+1], out[i+2], out[i+3] = byte(blue*alpha+.5), byte(green*alpha+.5), byte(red*alpha+.5), byte(255*alpha+.5)
		}
	}
	return out
}

// makeBadgeIcon builds the badge as a Windows icon.
func makeBadgeIcon(text string, px int) uintptr {
	type bitmapInfo struct {
		size          uint32
		width, height int32
		planes, bits  uint16
		compression   uint32
		rest          [5]uint32
		colors        [3]uint32
	}
	bi := bitmapInfo{size: 40, width: int32(px), height: -int32(px), planes: 1, bits: 32}
	var bits unsafe.Pointer
	dc, _, _ := pCreateCompatDC.Call(0)
	color, _, _ := pCreateDIBSection.Call(dc, uintptr(unsafe.Pointer(&bi)), 0, uintptr(unsafe.Pointer(&bits)), 0, 0)
	if dc == 0 || color == 0 || bits == nil {
		pDeleteDC.Call(dc)
		return 0
	}
	defer pDeleteObject.Call(color)
	pix := unsafe.Slice((*byte)(bits), px*px*4)

	// the number, white on black, drawn by Windows so it is properly smoothed
	height := map[int]int{1: 76, 2: 64}[len(text)]
	if height == 0 {
		height = 48
	}
	face, _ := syscall.UTF16PtrFromString("Segoe UI")
	font, _, _ := pCreateFontW.Call(uintptr(-(px * height / 100)), 0, 0, 0, 700, 0, 0, 0, 0 /*ANSI_CHARSET*/, 0, 0, 4 /*ANTIALIASED_QUALITY*/, 0, uintptr(unsafe.Pointer(face)))
	oldBmp, _, _ := pSelectObject.Call(dc, color)
	oldFont, _, _ := pSelectObject.Call(dc, font)
	pSetBkMode.Call(dc, 1 /*TRANSPARENT*/)
	pSetTextColor.Call(dc, 0xFFFFFF)
	rect := [4]int32{0, 0, int32(px), int32(px)}
	label, _ := syscall.UTF16FromString(text)
	pDrawTextW.Call(dc, uintptr(unsafe.Pointer(&label[0])), uintptr(len(label)-1), uintptr(unsafe.Pointer(&rect[0])), 0x1|0x4|0x20|0x100 /*CENTER|VCENTER|SINGLELINE|NOCLIP*/)
	pGdiFlush.Call()
	ink := make([]byte, px*px)
	for i := range ink {
		ink[i] = pix[i*4+1]
	}
	copy(pix, badgePixels(px, ink))
	pSelectObject.Call(dc, oldFont)
	pSelectObject.Call(dc, oldBmp)
	pDeleteObject.Call(font)
	pDeleteDC.Call(dc)

	mask, _, _ := pCreateBitmap.Call(uintptr(px), uintptr(px), 1, 1, 0)
	defer pDeleteObject.Call(mask)
	info := struct {
		icon        int32
		x, y        uint32
		mask, color uintptr
	}{1, 0, 0, mask, color}
	h, _, _ := pCreateIconInd.Call(uintptr(unsafe.Pointer(&info)))
	return h
}

// taskbarBadges puts the count on taskbar buttons. It belongs to one thread: the one
// that made it.
type taskbarBadges struct {
	list  unsafe.Pointer     // ITaskbarList3
	icons map[string]uintptr // "3@24" -> icon, kept for as long as we run
	shown map[uintptr]int    // window -> the count its button shows
	age   map[uintptr]int    // window -> checks since the badge was last set
}

func newTaskbarBadges() *taskbarBadges {
	b := &taskbarBadges{icons: map[string]uintptr{}, shown: map[uintptr]int{}, age: map[uintptr]int{}}
	pCoInitializeEx.Call(0, 2 /*COINIT_APARTMENTTHREADED*/)
	hr, _, _ := pCoCreateInstance.Call(uintptr(unsafe.Pointer(&clsidTaskbarList)), 0, 1 /*CLSCTX_INPROC_SERVER*/, uintptr(unsafe.Pointer(&iidTaskbarList3)), uintptr(unsafe.Pointer(&b.list)))
	if int32(hr) < 0 || b.list == nil {
		b.list = nil
		return b
	}
	b.call(3) // HrInit
	return b
}

// call runs one of the taskbar list's methods, by its place in the interface.
func (b *taskbarBadges) call(method int, args ...uintptr) uintptr {
	vtable := *(**[21]uintptr)(b.list)
	r, _, _ := syscall.SyscallN(vtable[method], append([]uintptr{uintptr(b.list)}, args...)...)
	return r
}

// show makes a window's taskbar button carry this count (0 takes the badge off).
// Called on every check: it only talks to Windows when the count changes, and now and
// then in case Explorer restarted and forgot.
func (b *taskbarBadges) show(hwnd uintptr, count int, dpi uintptr) {
	if b.list == nil {
		return
	}
	was, known := b.shown[hwnd]
	b.age[hwnd]++
	if known && was == count && (count == 0 || b.age[hwnd] < 40) {
		return
	}
	var icon uintptr
	if count > 0 {
		px := int(16 * dpi / 96)
		key := badgeText(count) + "@" + strconv.Itoa(px)
		if icon = b.icons[key]; icon == 0 {
			icon = makeBadgeIcon(badgeText(count), px)
			b.icons[key] = icon
		}
		if icon == 0 {
			return
		}
	} else if !known {
		b.shown[hwnd] = 0
		return // a window we have never badged has nothing to take off
	}
	what := "No unread messages"
	if count == 1 {
		what = "1 unread message"
	} else if count > 1 {
		what = badgeText(count) + " unread messages"
	}
	desc, _ := syscall.UTF16PtrFromString(what)
	if int32(b.call(18 /*SetOverlayIcon*/, hwnd, icon, uintptr(unsafe.Pointer(desc)))) >= 0 {
		b.shown[hwnd], b.age[hwnd] = count, 0
	}
}

// forget drops windows that have closed.
func (b *taskbarBadges) forget(open []uintptr) {
	if len(b.shown) <= len(open) {
		return
	}
	still := map[uintptr]bool{}
	for _, h := range open {
		still[h] = true
	}
	for h := range b.shown {
		if !still[h] {
			delete(b.shown, h)
			delete(b.age, h)
		}
	}
}
