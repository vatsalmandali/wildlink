//go:build darwin

package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// embedded is true when the native Mac app (WildLink.app) runs this program as its helper.
var embedded = os.Getenv("WILDLINK_EMBEDDED") == "1"

// openWindow brings up the chat. Inside the Mac app that means reopening the app
// (it shows its window); a bare helper falls back to an app-style browser window.
func openWindow() {
	if b, err := appBundle(); err == nil && embedded {
		exec.Command("/usr/bin/open", b).Start()
		return
	}
	home, _ := os.UserHomeDir()
	browsers := []string{
		"Google Chrome.app/Contents/MacOS/Google Chrome",
		"Microsoft Edge.app/Contents/MacOS/Microsoft Edge",
		"Brave Browser.app/Contents/MacOS/Brave Browser",
		"Chromium.app/Contents/MacOS/Chromium",
	}
	for _, base := range []string{"/Applications", filepath.Join(home, "Applications")} {
		for _, b := range browsers {
			p := filepath.Join(base, b)
			if _, err := os.Stat(p); err == nil {
				if exec.Command(p, "--app="+uiURL, "--window-size=1100,760").Start() == nil {
					return
				}
			}
		}
	}
	exec.Command("open", uiURL).Start()
}

func openPath(p string)   { exec.Command("open", p).Start() }
func openURL(u string)    { exec.Command("/usr/bin/open", u).Start() }
func revealPath(p string) { exec.Command("open", "-R", p).Start() }

const loginLabel = "com.wildlink.app.login"

func agentPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "Library", "LaunchAgents", loginLabel+".plist")
}

func startupEnabled() bool {
	_, err := os.Stat(agentPath())
	return err == nil
}

// setStartup adds or removes a LaunchAgent that opens Wild Link in the background at login.
func setStartup(on bool) error {
	if !on {
		os.Remove(agentPath())
		return nil
	}
	var args []string
	if b, err := appBundle(); err == nil {
		args = []string{"/usr/bin/open", "-g", "-a", b, "--args", "--background"}
	} else {
		exe, err := os.Executable()
		if err != nil {
			return err
		}
		args = []string{exe, "--background"}
	}
	var items strings.Builder
	for _, a := range args {
		items.WriteString("<string>" + xmlEscape(a) + "</string>")
	}
	plist := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
  <key>Label</key><string>%s</string>
  <key>ProgramArguments</key><array>%s</array>
  <key>RunAtLoad</key><true/>
</dict></plist>
`, loginLabel, items.String())
	os.MkdirAll(filepath.Dir(agentPath()), 0o755)
	return os.WriteFile(agentPath(), []byte(plist), 0o644)
}

func xmlEscape(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
}

func showError(msg string) {
	msg = strings.ReplaceAll(strings.ReplaceAll(msg, `\`, `\\`), `"`, `\"`)
	exec.Command("osascript", "-e", `display alert "Wild Link" message "`+msg+`" as critical`).Run()
}

// isInstalled reports whether the app has been moved into an Applications folder.
func isInstalled() bool {
	exe, err := os.Executable()
	return err == nil && strings.Contains(exe, "/Applications/")
}

// cleanupLegacy removes the login item left by WildChat / Wild Link 2.
func cleanupLegacy() {
	home, _ := os.UserHomeDir()
	old := filepath.Join(home, "Library", "LaunchAgents", "com.wildchat.agent.plist")
	if _, err := os.Stat(old); err == nil {
		os.Remove(old)
		if !startupEnabled() {
			setStartup(true)
		}
	}
}

func markHidden(string) {}
func setVisible(string) {}

// showFinishedFiles is only needed on Windows, where part-finished transfers are hidden.
func showFinishedFiles(dirs ...string) {}

func hidden(c *exec.Cmd) *exec.Cmd { return c }
