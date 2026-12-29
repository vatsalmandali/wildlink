package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

// Read state: which messages this person hasn't looked at yet, and telling the sender
// once they have.
//
// A message from someone else is unread until its chat is open in a window that is in
// front; the window then calls /api/read. The unread list is kept in unread.json, so
// the counts survive closing the window or restarting the computer.
//
// For a chat with one person, reading also sends them a small notice (Kind "seen": Ref
// is the newest message of theirs that was looked at, and everything they sent before
// it counts as seen too). It travels like a reaction: now, or when they are next
// online. The sender writes it to the history, so "Seen" is still there after a
// restart. Versions before 4.1.9 ignore the notice, and never send one, so a message
// to someone on an older version stays at "Delivered". Everyone has no receipts.

func (a *App) loadUnread() {
	a.unread = map[string]string{}
	b, err := os.ReadFile(filepath.Join(a.dataDir, "unread.json"))
	if err != nil {
		return
	}
	var saved map[string]string
	if json.Unmarshal(b, &saved) != nil {
		return
	}
	theirs := map[string]bool{}
	for _, m := range a.history {
		if m.From != a.cfg.ID {
			theirs[m.ID] = true
		}
	}
	for id, conv := range saved {
		if theirs[id] && conv != "" { // cleared, deleted or too old to be in the window any more
			a.unread[id] = conv
		}
	}
}

func (a *App) saveUnreadLocked() {
	if a.dataDir == "" {
		return
	}
	b, _ := json.Marshal(a.unread)
	tmp := filepath.Join(a.dataDir, "unread.json.tmp")
	if os.WriteFile(tmp, b, 0o644) == nil {
		os.Rename(tmp, filepath.Join(a.dataDir, "unread.json"))
	}
}

// unreadCountsLocked is how many unread messages each conversation has.
func (a *App) unreadCountsLocked() map[string]int {
	counts := map[string]int{}
	for _, conv := range a.unread {
		counts[conv]++
	}
	return counts
}

// noteUnreadLocked records a message that has just arrived from someone else.
func (a *App) noteUnreadLocked(m Message) {
	if a.unread == nil {
		a.unread = map[string]string{}
	}
	a.unread[m.ID] = conversationOf(m, a.cfg.ID)
	a.saveUnreadLocked()
}

// dropUnreadLocked forgets unread marks, by message or (with conv) for a whole
// conversation. It reports whether there were any.
func (a *App) dropUnreadLocked(conv string, ids ...string) bool {
	n := len(a.unread)
	for _, id := range ids {
		delete(a.unread, id)
	}
	if conv != "" {
		for id, c := range a.unread {
			if c == conv {
				delete(a.unread, id)
			}
		}
	}
	if len(a.unread) == n {
		return false
	}
	a.saveUnreadLocked()
	return true
}

// publishUnread tells the window the current counts.
func (a *App) publishUnread() {
	a.mu.Lock()
	counts := a.unreadCountsLocked()
	a.mu.Unlock()
	a.publish(map[string]any{"type": "unread", "counts": counts})
}

// handleRead: the window has this conversation open and in front.
func (a *App) handleRead(w http.ResponseWriter, r *http.Request) {
	var req struct{ Conv string }
	json.NewDecoder(r.Body).Decode(&req)
	if req.Conv != "" {
		a.markRead(req.Conv)
	}
	w.WriteHeader(204)
}

// markRead clears a conversation's unread messages and lets the sender know.
func (a *App) markRead(conv string) {
	a.mu.Lock()
	if !a.dropUnreadLocked(conv) {
		a.mu.Unlock()
		return
	}
	me, name, ref := a.cfg.ID, a.cfg.Name, ""
	if conv != "all" {
		for i := len(a.history) - 1; i >= 0; i-- {
			if m := a.history[i]; m.From == conv && m.To == me {
				ref = m.ID
				break
			}
		}
	}
	a.mu.Unlock()
	a.publishUnread()
	if ref == "" {
		return
	}
	notice := Message{ID: randID(), From: me, FromName: name, To: conv, Kind: "seen", Ref: ref, TS: time.Now().UnixMilli()}
	now, later, err := a.audience(conv)
	if err != nil {
		return
	}
	a.dropQueuedSeen(conv)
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

// dropQueuedSeen forgets receipts still waiting for someone: the new one covers them.
func (a *App) dropQueuedSeen(peer string) {
	a.mu.Lock()
	q := a.outQ[peer]
	keep := q[:0:0]
	for _, x := range q {
		if x.Kind != "seen" {
			keep = append(keep, x)
		}
	}
	if len(keep) != len(q) {
		if len(keep) == 0 {
			delete(a.outQ, peer)
		} else {
			a.outQ[peer] = keep
		}
		a.saveOutboxLocked()
	}
	a.mu.Unlock()
}

// applySeenLocked marks my messages to one person as seen, up to and including the
// one a receipt names. It returns the messages it marked.
func (a *App) applySeenLocked(n Message, at int64) []string {
	upTo := -1
	for i := range a.history {
		if m := a.history[i]; m.ID == n.Ref && m.From == a.cfg.ID && m.To == n.From {
			upTo = i
		}
	}
	var marked []string
	for i := 0; i <= upTo; i++ {
		if m := &a.history[i]; m.From == a.cfg.ID && m.To == n.From && m.Seen == 0 && !m.Failed {
			if m.Seen = at; m.Seen < m.TS {
				m.Seen = m.TS // their clock is behind ours: nothing is seen before it is sent
			}
			marked = append(marked, m.ID)
		}
	}
	return marked
}

// receiveSeen takes a receipt that came from another computer.
func (a *App) receiveSeen(n Message) {
	if n.Ref == "" || n.To != a.cfg.ID {
		return
	}
	at := time.Now().UnixMilli()
	if n.TS > 0 && n.TS < at { // one that waited for us to come online says when it was really seen
		at = n.TS
	}
	a.mu.Lock()
	if a.seen[n.ID] {
		a.mu.Unlock()
		return
	}
	marked := a.applySeenLocked(n, at)
	if len(marked) > 0 {
		a.seen[n.ID] = true
	}
	a.mu.Unlock()
	if len(marked) == 0 {
		return
	}
	a.appendHistory(Message{ID: n.ID, From: n.From, To: n.To, Kind: "seen", Ref: n.Ref, TS: at})
	a.publish(map[string]any{"type": "seen", "ids": marked, "at": at})
}
