package main

// Profile photos. Each person's photo stays on their own computer; peers fetch it
// once when its hash (sent in the announcement) changes, and keep a cached copy.

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const maxAvatar = 600 << 10

func (a *App) avatarPath() string { return filepath.Join(a.dataDir, "avatar.img") }

func isImageBytes(b []byte) bool {
	return bytes.HasPrefix(b, []byte{0xFF, 0xD8, 0xFF}) || bytes.HasPrefix(b, []byte("\x89PNG\r\n\x1a\n")) ||
		(len(b) > 12 && string(b[:4]) == "RIFF" && string(b[8:12]) == "WEBP")
}

func shortHash(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:6])
}

// handleAvatarSet stores a new profile photo (the UI crops and shrinks it first), or
// removes it with ?clear=1.
func (a *App) handleAvatarSet(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Get("clear") == "1" {
		os.Remove(a.avatarPath())
		a.mu.Lock()
		a.cfg.AvatarHash = ""
		a.saveConfigLocked()
		a.mu.Unlock()
	} else {
		b, err := io.ReadAll(io.LimitReader(r.Body, maxAvatar+1))
		if err != nil || len(b) > maxAvatar || !isImageBytes(b) {
			http.Error(w, "Please choose a JPG, PNG or WebP photo.", 400)
			return
		}
		if err := os.WriteFile(a.avatarPath(), b, 0o644); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		a.mu.Lock()
		a.cfg.AvatarHash = shortHash(b)
		a.saveConfigLocked()
		a.mu.Unlock()
	}
	a.announce()
	a.publish(a.meEvent())
	w.WriteHeader(204)
}

// handlePeerAvatar serves this person's photo to colleagues.
func (a *App) handlePeerAvatar(w http.ResponseWriter, r *http.Request) {
	b, err := os.ReadFile(a.avatarPath())
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", http.DetectContentType(b))
	w.Write(b)
}

// handleAvatarLocal serves photos to the UI: /avatar/<peer id>?h=<hash>.
func (a *App) handleAvatarLocal(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/avatar/")
	a.mu.Lock()
	self := id == "me" || id == a.cfg.ID
	p := a.peers[id]
	var peer Peer
	if p != nil {
		peer = *p
	}
	a.mu.Unlock()
	serve := func(b []byte) {
		w.Header().Set("Content-Type", http.DetectContentType(b))
		w.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
		w.Write(b)
	}
	if self {
		if b, err := os.ReadFile(a.avatarPath()); err == nil {
			serve(b)
			return
		}
		http.NotFound(w, r)
		return
	}
	hash := r.URL.Query().Get("h")
	if hash == "" {
		hash = peer.Avatar
	}
	if p == nil || hash == "" || strings.ContainsAny(hash+id, `/\.`) {
		http.NotFound(w, r)
		return
	}
	dir := filepath.Join(a.dataDir, "avatars")
	cached := filepath.Join(dir, id+"-"+hash)
	if b, err := os.ReadFile(cached); err == nil {
		serve(b)
		return
	}
	if !peer.Online || peer.IP == "" {
		http.NotFound(w, r)
		return
	}
	c := &http.Client{Timeout: 5 * time.Second}
	resp, err := c.Get(fmt.Sprintf("http://%s:%d/peer/avatar", peer.IP, peer.Port))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxAvatar+1))
	if resp.StatusCode != 200 || err != nil || len(b) > maxAvatar || !isImageBytes(b) {
		http.NotFound(w, r)
		return
	}
	os.MkdirAll(dir, 0o755)
	if old, _ := filepath.Glob(filepath.Join(dir, id+"-*")); len(old) > 0 {
		for _, o := range old {
			os.Remove(o)
		}
	}
	os.WriteFile(filepath.Join(dir, id+"-"+shortHash(b)), b, 0o644)
	serve(b)
}
