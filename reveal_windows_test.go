//go:build windows

package main

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestTheExplorerWindowToBringForwardIsTheOneExplorerUsed(t *testing.T) {
	dir := `C:\Users\Asha\Downloads\WildLink Files`
	before := map[uintptr]string{10: "Documents - File Explorer", 11: "Pictures"}

	// a brand-new window wins, whatever it is called so far
	if got := pickExplorerWindow(before, map[uintptr]string{10: "Documents - File Explorer", 11: "Pictures", 12: ""}, dir, false); got != 12 {
		t.Errorf("new window: got %d", got)
	}
	// Windows 11 can open the folder as a new tab in a window that was already there
	if got := pickExplorerWindow(before, map[uintptr]string{10: "WildLink Files - File Explorer", 11: "Pictures"}, dir, false); got != 10 {
		t.Errorf("new tab in an old window: got %d", got)
	}
	// nothing has happened yet: don't grab an unrelated window
	if got := pickExplorerWindow(before, before, dir, false); got != 0 {
		t.Errorf("nothing changed: got %d", got)
	}
	if got := pickExplorerWindow(before, before, dir, true); got != 0 {
		t.Errorf("nothing changed and no window shows the folder: got %d", got)
	}
	// the folder was already open (perhaps minimised) and Explorer reused it
	open := map[uintptr]string{10: "Documents - File Explorer", 11: "WildLink Files"}
	if got := pickExplorerWindow(open, open, dir, false); got != 0 {
		t.Errorf("already open, too early to tell: got %d", got)
	}
	if got := pickExplorerWindow(open, open, dir, true); got != 11 {
		t.Errorf("already open: got %d", got)
	}

	for title, want := range map[string]bool{
		"WildLink Files":                 true,
		"wildlink files - File Explorer": true,
		dir:                              true,
		dir + " - File Explorer":         true,
		"WildLink Files 2":               false,
		"Downloads":                      false,
		"":                               false,
	} {
		if got := showsFolder(title, dir); got != want {
			t.Errorf("showsFolder(%q) = %v, want %v", title, got, want)
		}
	}
}

func TestFinishedFilesAreNoLongerHiddenButTransfersUnderWayStayHidden(t *testing.T) {
	dir := t.TempDir()
	attrs := func(name string) uint32 {
		p, _ := syscall.UTF16PtrFromString(filepath.Join(dir, name))
		a, err := syscall.GetFileAttributes(p)
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	set := func(name string, a uint32) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		p, _ := syscall.UTF16PtrFromString(filepath.Join(dir, name))
		if err := syscall.SetFileAttributes(p, a); err != nil {
			t.Fatal(err)
		}
	}
	const hiddenFlag, system, archive = syscall.FILE_ATTRIBUTE_HIDDEN, syscall.FILE_ATTRIBUTE_SYSTEM, syscall.FILE_ATTRIBUTE_ARCHIVE
	set("old video.mp4", hiddenFlag|archive)
	set("old photo.jpg", hiddenFlag) // hidden and nothing else
	set("normal.png", archive)
	set(partPrefix+"abc123", hiddenFlag|archive)
	set(partPrefix+"abc123.map", hiddenFlag)
	set("desktop.ini", hiddenFlag|system)

	showFinishedFiles(dir, filepath.Join(dir, "no such folder"))

	for _, name := range []string{"old video.mp4", "old photo.jpg", "normal.png"} {
		if attrs(name)&hiddenFlag != 0 {
			t.Errorf("%s is still hidden", name)
		}
	}
	for _, name := range []string{partPrefix + "abc123", partPrefix + "abc123.map", "desktop.ini"} {
		if attrs(name)&hiddenFlag == 0 {
			t.Errorf("%s should have stayed hidden", name)
		}
	}

	set("just arrived.zip", hiddenFlag)
	setVisible(filepath.Join(dir, "just arrived.zip"))
	if attrs("just arrived.zip")&hiddenFlag != 0 {
		t.Error("setVisible left a hidden-only file hidden")
	}
}
