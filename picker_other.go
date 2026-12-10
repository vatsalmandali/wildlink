//go:build !windows

package main

import "net/http"

// On the Mac the window's own file picker is used (files are streamed in as they are sent).
const nativePickerAvailable = false

func (a *App) handlePickFiles(w http.ResponseWriter, r *http.Request) {
	http.Error(w, "not available on this system", 501)
}
