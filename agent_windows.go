//go:build windows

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

const uninstallKey = `HKLM\Software\Microsoft\Windows\CurrentVersion\Uninstall\WildLink`

func agentDataDir() string {
	pd := os.Getenv("ProgramData")
	if pd == "" {
		pd = `C:\ProgramData`
	}
	return filepath.Join(pd, appName)
}

// runAgentProcess is "WildLink.exe --agent", started as SYSTEM by the WildLinkAgent task.
func runAgentProcess() {
	dir := agentDataDir()
	os.MkdirAll(dir, 0o755)
	logPath := filepath.Join(dir, "agent.log")
	if st, err := os.Stat(logPath); err == nil && st.Size() > 2<<20 {
		os.Rename(logPath, logPath+".1")
	}
	if f, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); err == nil {
		log.SetOutput(f)
	}
	cleanupOldExes()
	ag := newAgent(dir, localAppHosts)
	if err := ag.serve(); err != nil {
		log.Printf("agent not started: %v", err)
	}
}

func installDir() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	return filepath.Dir(exe)
}

// cleanupOldExes removes program files left over from earlier updates.
func cleanupOldExes() {
	matches, _ := filepath.Glob(filepath.Join(installDir(), "WildLink.old*.exe"))
	for _, m := range matches {
		os.Remove(m)
	}
	os.Remove(filepath.Join(installDir(), "WildLink.new.exe"))
}

func stagingPath(ag *Agent) string { return filepath.Join(installDir(), "WildLink.new.exe") }

func updatePreflight() error {
	if !isInstalled() {
		return errors.New("this copy isn't installed in Program Files, so it can't update itself")
	}
	return nil
}

// applyUpdate swaps the program file. Windows lets you rename an exe that is running,
// so the running app and agent carry on until they restart into the new file.
func applyUpdate(staged string, man *Manifest, ag *Agent) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	dir := filepath.Dir(exe)
	old := filepath.Join(dir, "WildLink.old.exe")
	if _, err := os.Stat(old); err == nil {
		if os.Remove(old) != nil { // still in use by a process that hasn't restarted yet
			old = filepath.Join(dir, fmt.Sprintf("WildLink.old-%d.exe", time.Now().UnixNano()))
		}
	}
	if err := os.Rename(exe, old); err != nil {
		return fmt.Errorf("move current program aside: %v", err)
	}
	if err := os.Rename(staged, exe); err != nil {
		os.Rename(old, exe)
		return fmt.Errorf("put new program in place: %v", err)
	}
	hidden(exec.Command("reg", "add", uninstallKey, "/v", "DisplayVersion", "/t", "REG_SZ", "/d", man.Version, "/f")).Run()
	log.Printf("installed %s, restarting", man.Version)
	notifyAppUpdated()
	restartAgent()
	return nil
}

// restartAgent starts the agent task again a few seconds from now (after this
// process has exited, since the task ignores a second copy) and exits.
func restartAgent() {
	line := `cmd.exe /c ping -n 4 127.0.0.1 >nul & schtasks /run /tn "` + agentTaskName + `"`
	start := func(flags uint32) error {
		c := exec.Command(filepath.Join(os.Getenv("SystemRoot"), "System32", "cmd.exe"))
		c.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CmdLine: line, CreationFlags: flags}
		return c.Start()
	}
	const noWindow, newGroup, breakaway = 0x08000000, 0x00000200, 0x01000000
	if err := start(noWindow | newGroup | breakaway); err != nil {
		if err := start(noWindow | newGroup); err != nil {
			log.Printf("couldn't schedule agent restart: %v (the task's 5-minute trigger will restart it)", err)
		}
	}
	go func() {
		time.Sleep(300 * time.Millisecond)
		os.Exit(0)
	}()
}

// relaunchApp starts the (new) program for the signed-in user; it asks this older copy to quit.
func relaunchApp(withWindow bool) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	// os.Executable reports the path we were started from, which now holds the new program.
	if strings.Contains(strings.ToLower(filepath.Base(exe)), ".old") {
		exe = filepath.Join(filepath.Dir(exe), "WildLink.exe")
	}
	args := []string{"--background"}
	if withWindow {
		args = nil
	}
	return exec.Command(exe, args...).Start()
}
