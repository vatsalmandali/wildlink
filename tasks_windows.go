//go:build windows

package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// installTasks is run by the installer ("WildLink.exe --install-tasks", elevated).
func installTasks() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	var errs []string
	for name, xml := range map[string]string{agentTaskName: agentTaskXML(exe), launchTaskName: launchTaskXML(exe)} {
		f := filepath.Join(os.TempDir(), "wildlink-"+name+".xml")
		if err := os.WriteFile(f, utf16File(xml), 0o644); err != nil {
			errs = append(errs, err.Error())
			continue
		}
		out, err := hidden(exec.Command("schtasks", "/create", "/tn", name, "/xml", f, "/f")).CombinedOutput()
		os.Remove(f)
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v %s", name, err, strings.TrimSpace(string(out))))
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("%s", strings.Join(errs, "; "))
	}
	return nil
}

// uninstallTasks stops the agent and removes both tasks.
func uninstallTasks() {
	hidden(exec.Command("schtasks", "/end", "/tn", agentTaskName)).Run()
	for _, name := range []string{agentTaskName, launchTaskName} {
		hidden(exec.Command("schtasks", "/delete", "/tn", name, "/f")).Run()
	}
}

// launchTaskExists tells the app whether sign-in start is handled by the task.
func launchTaskExists() bool {
	return hidden(exec.Command("schtasks", "/query", "/tn", launchTaskName)).Run() == nil
}
