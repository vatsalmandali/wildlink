package main

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
)

// Forwarding: send a message that is in one chat on to other people, as a new message
// from this person marked as forwarded. Text and built-in stickers travel as they are.
// A photo, video, GIF or file is sent again from where it already sits on this
// computer, without making another copy; if it has been moved or deleted since, there
// is nothing left to forward and the person is told so.

// maxForwardTo caps how many chats one forward can go to.
const maxForwardTo = 50

func (a *App) handleForward(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID string   `json:"id"`
		To []string `json:"to"`
	}
	if json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req) != nil || req.ID == "" {
		http.Error(w, "nothing to forward", 400)
		return
	}
	var to []string
	seen := map[string]bool{}
	for _, id := range req.To {
		if id != "" && !seen[id] {
			seen[id] = true
			to = append(to, id)
		}
	}
	if len(to) == 0 || len(to) > maxForwardTo {
		http.Error(w, "choose who to forward it to", 400)
		return
	}

	a.mu.Lock()
	var orig Message
	found := false
	for i := range a.history {
		if a.history[i].ID == req.ID {
			orig, found = a.history[i], true // copy: the slice moves when messages arrive
		}
	}
	a.mu.Unlock()
	if !found || orig.Deleted || orig.Kind != "" {
		http.Error(w, "That message isn't here any more.", 404)
		return
	}

	var path string
	var size int64
	switch {
	case orig.File != "":
		p, ok := a.resolveLocal(orig.SavedAs)
		st, err := os.Stat(p)
		if !ok || err != nil || !st.Mode().IsRegular() {
			http.Error(w, "That file isn't on this computer any more, so it can't be forwarded.", 410)
			return
		}
		path, size = p, st.Size()
	case orig.Sticker != "":
		if _, ok := builtinSticker(orig.Sticker); !ok {
			http.Error(w, "That sticker can't be forwarded.", 400)
			return
		}
	case strings.TrimSpace(orig.Text) == "":
		http.Error(w, "There is nothing in that message to forward.", 400)
		return
	}
	for _, id := range to {
		if _, _, err := a.audience(id); err != nil {
			reply(w, 409, err.Error())
			return
		}
	}
	w.WriteHeader(202)
	go func() {
		for _, id := range to {
			a.forwardTo(orig, id, path, size)
		}
	}()
}

// forwardTo sends one copy of a message to one chat ("all" or a person's ID).
func (a *App) forwardTo(orig Message, to, path string, size int64) {
	m := a.newMessage(to)
	m.Fwd = true
	if orig.File == "" {
		m.Text, m.Sticker = orig.Text, orig.Sticker
		a.deliver(m)
		return
	}
	f, err := os.Open(path)
	if err != nil {
		a.publish(map[string]any{"type": "toast", "text": "Couldn't open " + orig.File})
		return
	}
	defer f.Close()
	m.File, m.FileSize, m.Sticker, m.SavedAs = orig.File, size, orig.Sticker, "@ref:"+m.ID
	a.addRef(m.ID, path)
	peers, later, err := a.audience(to)
	if err != nil {
		a.dropRef(m.ID)
		return
	}
	if code, msg := a.sendMessageFile(peers, later, m, plainSrc{f}, path, orig.Sticker != ""); code >= 300 {
		a.dropRef(m.ID)
		if code != 499 {
			a.publish(map[string]any{"type": "toast", "text": msg})
		}
	}
}
