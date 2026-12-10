//go:build !windows

package main

import "errors"

func installTasks() error    { return errors.New("only used by the Windows installer") }
func uninstallTasks()        {}
func launchTaskExists() bool { return false }
