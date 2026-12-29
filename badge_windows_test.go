//go:build windows

package main

import "testing"

func TestTheUnreadCountIsReadFromTheWindowTitle(t *testing.T) {
	for title, want := range map[string]int{
		"Wild Link":            0,
		"(1) Wild Link":        1,
		"(27) Wild Link":       27,
		"(99+) Wild Link":      99,
		"(x) Wild Link":        0,
		"() Wild Link":         0,
		"(3) Wild Link - Edge": 0,
		"":                     0,
	} {
		if got := unreadInTitle(title); got != want {
			t.Errorf("unreadInTitle(%q) = %d, want %d", title, got, want)
		}
	}
	for n, want := range map[int]string{1: "1", 9: "9", 42: "42", 99: "99", 100: "99+", 5000: "99+"} {
		if got := badgeText(n); got != want {
			t.Errorf("badgeText(%d) = %q, want %q", n, got, want)
		}
	}
}

func TestTheBadgeIsARedDiscWithAWhiteNumberInTheMiddle(t *testing.T) {
	const px = 24
	ink := make([]byte, px*px)
	for y := 2; y < 10; y++ { // a number drawn off-centre, towards the top left
		for x := 3; x < 7; x++ {
			ink[y*px+x] = 255
		}
	}
	pix := badgePixels(px, ink)
	at := func(x, y int) [4]byte { i := (y*px + x) * 4; return [4]byte{pix[i], pix[i+1], pix[i+2], pix[i+3]} }
	if c := at(0, 0); c != [4]byte{} {
		t.Errorf("corner should be fully see-through, is %v", c)
	}
	if c := at(12, 12); c != [4]byte{255, 255, 255, 255} {
		t.Errorf("the number should have been moved to the middle (white there), got %v", c)
	}
	if c := at(4, 12); c != [4]byte{48, 59, 255, 255} { // blue, green, red, opacity
		t.Errorf("left of the number should be solid red, got %v", c)
	}
	if c := at(4, 5); c[3] != 255 || c[2] != 255 || c[0] != 48 {
		t.Errorf("where the number was drawn should now be plain red, got %v", c)
	}
	if h := makeBadgeIcon("3", 24); h == 0 {
		t.Error("Windows would not make the badge icon")
	}
	if h := makeBadgeIcon("99+", 16); h == 0 {
		t.Error("Windows would not make the 99+ badge icon")
	}
}
