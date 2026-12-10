//go:build !windows && !darwin

package main

// Linux: not a supported desktop, but the agent runs here the same way as on
// Windows (a separate process that swaps the program file), which is how the
// update path is tested.

import (
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"
)

func runAgentProcess() {
	dir := os.Getenv("WILDLINK_AGENT_DATA")
	if dir == "" {
		base, _ := os.UserConfigDir()
		dir = filepath.Join(base, appName+"-agent")
	}
	os.MkdirAll(dir, 0o755)
	if f, err := os.OpenFile(filepath.Join(dir, "agent.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); err == nil {
		log.SetOutput(f)
	}
	ag := newAgent(dir, localAppHosts)
	if err := ag.serve(); err != nil {
		log.Printf("agent not started: %v", err)
	}
}

func stagingPath(ag *Agent) string {
	exe, _ := os.Executable()
	return exe + ".new"
}

func updatePreflight() error { return nil }

func applyUpdate(staged string, man *Manifest, ag *Agent) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	os.Chmod(staged, 0o755)
	if err := os.Rename(staged, exe); err != nil {
		return err
	}
	log.Printf("installed %s, restarting", man.Version)
	notifyAppUpdated()
	go func() {
		time.Sleep(200 * time.Millisecond)
		syscall.Exec(exe, os.Args, os.Environ())
	}()
	return nil
}

func relaunchApp(withWindow bool) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	c := exec.Command(exe, "--background")
	c.Env = os.Environ()
	return c.Start()
}
