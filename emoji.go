package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"time"
)

// Emoji look the same on every computer: Macs draw Apple's own, and everywhere else
// the window uses the font built into this program (emojifont.go), Google's glossy
// Noto 3D set, which is free to ship (SIL Open Font License, emoji/LICENSE).
// The picker's list of emoji is emoji/list.json (see emoji/make_list.py).

var started = time.Now()

func handleEmojiList(w http.ResponseWriter, r *http.Request) {
	b, _ := uiFS.ReadFile("emoji/list.json")
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Write(b)
}

func handleEmojiFont(w http.ResponseWriter, r *http.Request) {
	if len(emojiFont) == 0 {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "font/ttf")
	w.Header().Set("Cache-Control", "max-age=31536000, immutable") // the window asks for it by its checksum
	http.ServeContent(w, r, "", started, bytes.NewReader(emojiFont))
}

// emojiFontTag is added to the font's address in the page, so a new font is never
// mistaken for the one the browser already keeps.
func emojiFontTag() string {
	if len(emojiFont) == 0 {
		return ""
	}
	sum := sha256.Sum256(emojiFont)
	return hex.EncodeToString(sum[:4])
}
