//go:build darwin

package main

import (
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// On a Mac the agent runs inside the app (the app owns its own bundle), so there is
// no separate agent process.
func runAgentProcess() {
	fmt.Println("On macOS the update agent runs inside Wild Link itself.")
}

// appBundle finds the WildLink.app folder this program lives in.
func appBundle() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	exe, _ = filepath.EvalSymlinks(exe)
	for d := filepath.Dir(exe); d != "/" && d != "."; d = filepath.Dir(d) {
		if strings.HasSuffix(d, ".app") {
			return d, nil
		}
	}
	return "", errors.New("not running from an app bundle")
}

func stagingPath(ag *Agent) string { return filepath.Join(ag.dir, "update-mac.zip") }

func updatePreflight() error {
	b, err := appBundle()
	if err != nil {
		return err
	}
	if syscall.Access(filepath.Join(b, "Contents"), 2 /* W_OK */) != nil {
		return fmt.Errorf("%s belongs to another user, so it can't update itself (reinstall it once from the install link)", b)
	}
	return nil
}

// applyUpdate unpacks the new app, then a small detached script waits for this app
// to quit, copies the new bundle over the old one and reopens it.
func applyUpdate(staged string, man *Manifest, ag *Agent) error {
	bundle, err := appBundle()
	if err != nil {
		return err
	}
	stage := filepath.Join(ag.dir, "update-stage")
	os.RemoveAll(stage)
	os.MkdirAll(stage, 0o755)
	if out, err := exec.Command("/usr/bin/ditto", "-xk", staged, stage).CombinedOutput(); err != nil {
		return fmt.Errorf("unzip: %v %s", err, out)
	}
	os.Remove(staged)
	newApp := filepath.Join(stage, "WildLink.app")
	if _, err := os.Stat(filepath.Join(newApp, "Contents", "Info.plist")); err != nil {
		return errors.New("the update doesn't contain WildLink.app")
	}
	open := `/usr/bin/open -g "$APP" --args --background`
	if ag.app != nil && ag.app.windowOpen() {
		open = `/usr/bin/open "$APP"`
	}
	ppid := os.Getppid()
	parentIsUs := ppid > 1 && parentIsWildLink(ppid)
	if !parentIsUs {
		ppid = 0
	}
	script := fmt.Sprintf(`APP=%q; NEW=%q; STAGE=%q
for i in $(seq 1 100); do kill -0 %d 2>/dev/null || { [ %d -ne 0 ] && kill -0 %d 2>/dev/null; } || break; sleep 0.2; done
sleep 0.5
/usr/bin/rsync -a --delete "$NEW/" "$APP/" && /usr/bin/xattr -dr com.apple.quarantine "$APP" 2>/dev/null
/bin/rm -rf "$STAGE"
%s
`, bundle, newApp, stage, os.Getpid(), ppid, ppid, open)
	c := exec.Command("/bin/sh", "-c", script)
	c.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := c.Start(); err != nil {
		return err
	}
	log.Printf("installed %s, restarting", man.Version)
	go func() {
		time.Sleep(300 * time.Millisecond)
		if parentIsUs {
			syscall.Kill(ppid, syscall.SIGTERM)
		}
		os.Exit(0)
	}()
	return nil
}

func parentIsWildLink(pid int) bool {
	out, err := exec.Command("/bin/ps", "-o", "comm=", "-p", fmt.Sprint(pid)).Output()
	return err == nil && strings.Contains(strings.ToLower(string(out)), "wildlink")
}

// relaunchApp isn't needed on a Mac: the update script reopens the app.
func relaunchApp(withWindow bool) error { return nil }
