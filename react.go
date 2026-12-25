package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"
)

// Reactions: one emoji per person on a message, as in WhatsApp. A reaction travels
// as a small notice (Kind "react": Ref is the message, Text the emoji, empty to take
// it back) to everyone in that conversation, now or when they are next online, and is
// written to the history like a deletion is. Each person's newest notice wins, by
// that person's own clock, so notices that arrive out of order still end up right.
// Versions before 4.1.4 ignore the notice.

// Reaction is one person's emoji on a message. An empty E is a reaction that was
// taken back; it is kept so an older notice arriving late can't bring it back.
type Reaction struct {
	By   string `json:"by"`
	Name string `json:"name,omitempty"`
	E    string `json:"e"`
	TS   int64  `json:"ts,omitempty"`
}

const (
	reactionsMax = 300 // people on one message
	orphansMax   = 400 // reactions kept for messages that haven't arrived yet
)

// validReaction accepts one emoji (possibly a joined sequence), never text.
func validReaction(e string) bool {
	if e == "" || len(e) > 48 || !utf8.ValidString(e) {
		return false
	}
	picture := false
	for _, r := range e {
		switch {
		case r == 0x200D || r == 0xFE0F || (r >= 0x1F3FB && r <= 0x1F3FF) || (r >= 0xE0020 && r <= 0xE007F):
			// joiner, "show as emoji", skin tone, flag letters: parts of an emoji, not one by themselves
		case r == 0xA9 || r == 0xAE || r == 0x203C || r == 0x2049 || r == 0x2122 || r == 0x2139,
			r >= 0x2190 && r <= 0x2BFF, r == 0x3030 || r == 0x303D || r == 0x3297 || r == 0x3299,
			r >= 0x1F000 && r <= 0x1FAFF:
			picture = true
		default:
			return false
		}
	}
	return picture
}

// setReaction applies a notice to a message. It reports whether anything changed.
func setReaction(m *Message, n Message) bool {
	next := make([]Reaction, 0, len(m.Reacts)+1)
	for _, r := range m.Reacts {
		if r.By != n.From {
			next = append(next, r)
			continue
		}
		if r.TS > n.TS || (r.TS == n.TS && r.E == n.Text) {
			return false // we already know something newer from this person
		}
	}
	if len(next) >= reactionsMax {
		return false
	}
	m.Reacts = append(next, Reaction{By: n.From, Name: n.FromName, E: n.Text, TS: n.TS})
	return true
}

// inConversation reports whether someone is part of the conversation a message is in.
func inConversation(target Message, who string) bool {
	return target.To == "all" || target.From == who || target.To == who
}

// handleReact puts this person's emoji on a message; the same emoji again takes it back.
func (a *App) handleReact(w http.ResponseWriter, r *http.Request) {
	var req struct{ ID, Emoji string }
	json.NewDecoder(r.Body).Decode(&req)
	e := strings.TrimSpace(req.Emoji)
	if e != "" && !validReaction(e) {
		http.Error(w, "that isn't an emoji", 400)
		return
	}
	a.mu.Lock()
	var target Message
	found := false
	for i := range a.history {
		if a.history[i].ID == req.ID {
			target, found = a.history[i], true
		}
	}
	me, name := a.cfg.ID, a.cfg.Name
	a.mu.Unlock()
	if !found || target.Deleted {
		http.Error(w, "message not found", 404)
		return
	}
	for _, x := range target.Reacts {
		if x.By == me && x.E == e {
			e = ""
		}
	}
	conv := target.To
	if conv != "all" && target.From != me {
		conv = target.From
	}
	notice := Message{ID: randID(), From: me, FromName: name, To: conv, Kind: "react", Ref: target.ID, Text: e, TS: time.Now().UnixMilli()}
	for _, x := range target.Reacts {
		if x.By == me && x.TS >= notice.TS { // two taps in the same millisecond, or a clock set back
			notice.TS = x.TS + 1
		}
	}
	if !a.applyReact(notice) {
		w.WriteHeader(204)
		return
	}
	if now, later, err := a.audience(conv); err == nil {
		a.dropQueuedReacts(notice)
		body, _ := json.Marshal(notice)
		for _, p := range now {
			go func(p Peer) {
				if postJSON(p, body) != nil {
					a.enqueue(notice, p.ID)
				}
			}(p)
		}
		a.enqueue(notice, later...)
	}
	w.WriteHeader(204)
}

// dropQueuedReacts forgets my older reactions to the same message that are still
// waiting for someone: only the newest one matters.
func (a *App) dropQueuedReacts(n Message) {
	a.mu.Lock()
	changed := false
	for id, q := range a.outQ {
		keep := q[:0:0]
		for _, x := range q {
			if x.Kind == "react" && x.Ref == n.Ref && x.From == n.From && x.ID != n.ID {
				changed = true
				continue
			}
			keep = append(keep, x)
		}
		if len(keep) == 0 {
			delete(a.outQ, id)
		} else if len(keep) != len(q) {
			a.outQ[id] = keep
		}
	}
	if changed {
		a.saveOutboxLocked()
	}
	a.mu.Unlock()
}

// receiveReact takes a reaction that came from another computer.
func (a *App) receiveReact(n Message) {
	n.Text = strings.TrimSpace(n.Text)
	if n.Ref == "" || (n.Text != "" && !validReaction(n.Text)) {
		return
	}
	if r := []rune(n.FromName); len(r) > 60 {
		n.FromName = string(r[:60])
	}
	a.mu.Lock()
	known, allowed, mine := false, false, false
	var target Message
	for i := range a.history {
		if a.history[i].ID == n.Ref {
			target = a.history[i]
			known, allowed, mine = true, inConversation(target, n.From), target.From == a.cfg.ID
		}
	}
	if !known && !a.seen[n.ID] { // its message may still be on its way here from someone else
		if a.orphans == nil {
			a.orphans = map[string][]Message{}
		}
		if len(a.orphans) < orphansMax && len(a.orphans[n.Ref]) < 50 {
			a.orphans[n.Ref] = append(a.orphans[n.Ref], n)
		}
	}
	a.mu.Unlock()
	if !known || !allowed || target.Deleted {
		return
	}
	if a.applyReact(n) && mine && n.Text != "" && !a.chatFocused() {
		who := n.FromName
		if target.To == "all" {
			who += " (Everyone)"
		}
		go notifyOS(who, "Reacted "+n.Text+" to "+reactedTo(target))
	}
}

// reactedTo says which of my messages a reaction is about, for the notification.
func reactedTo(m Message) string {
	switch {
	case m.Sticker != "":
		return "your sticker"
	case m.File != "":
		switch kindOfFile(m.File) {
		case "image":
			return "your photo"
		case "video":
			return "your video"
		}
		return "your file"
	}
	t := []rune(strings.Join(strings.Fields(m.Text), " "))
	if len(t) > 60 {
		t = append(t[:60], '…')
	}
	return "“" + string(t) + "”"
}

// adoptOrphans applies reactions that arrived before their message did.
func (a *App) adoptOrphans(m Message) {
	a.mu.Lock()
	waiting := a.orphans[m.ID]
	delete(a.orphans, m.ID)
	a.mu.Unlock()
	for _, n := range waiting {
		if inConversation(m, n.From) {
			a.applyReact(n)
		}
	}
}

// applyReact records a reaction, persists it and tells the window.
func (a *App) applyReact(n Message) bool {
	a.mu.Lock()
	if a.seen[n.ID] {
		a.mu.Unlock()
		return false
	}
	var reacts []Reaction
	changed := false
	for i := range a.history {
		if m := &a.history[i]; m.ID == n.Ref && !m.Deleted {
			if changed = setReaction(m, n); changed {
				reacts = append([]Reaction(nil), m.Reacts...)
			}
			break
		}
	}
	if changed {
		a.seen[n.ID] = true
	}
	a.mu.Unlock()
	if !changed {
		return false
	}
	a.appendHistory(n)
	a.publish(map[string]any{"type": "react", "ref": n.Ref, "reacts": reacts})
	return true
}
