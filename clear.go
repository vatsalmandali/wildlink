package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sync"
)

// Clear chat empties one conversation on this computer only: nobody else is told and
// everyone else keeps their copy. The messages are taken out of history.jsonl too, not
// just hidden, so they are not still lying on the disk afterwards. Files that were
// received stay in the WildLink Files folder.
//
// A message of ours that is still waiting for someone who is offline, or a file that is
// still being sent, stays in the chat: it has not happened yet, and from there it can
// still be seen arriving or be withdrawn.

var (
	histMu      sync.Mutex          // one writer of history.jsonl at a time
	histCleared = map[string]bool{} // messages cleared since the program started (guarded by histMu)
)

// conversationOf names the conversation a message belongs to, as the window does.
func conversationOf(m Message, me string) string {
	switch {
	case m.To == "all":
		return "all"
	case m.From == me:
		return m.To
	}
	return m.From
}

func (a *App) handleClear(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", 405)
		return
	}
	var req struct{ Conv string }
	json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req)
	if req.Conv == "" {
		http.Error(w, "which chat?", 400)
		return
	}
	n, kept, err := a.clearConversation(req.Conv)
	if err != nil {
		log.Printf("clear chat: %v", err)
		http.Error(w, "The chat couldn't be cleared. Nothing was removed.", 500)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"cleared": n, "kept": len(kept)})
}

// clearConversation removes a conversation's messages here. It returns how many went
// from the chat and which stayed because they are still on their way.
func (a *App) clearConversation(conv string) (int, []string, error) {
	gone, keep, kept := map[string]bool{}, map[string]bool{}, []string{}
	a.mu.Lock()
	me := a.cfg.ID
	waiting := a.waitingLocked()
	for _, m := range a.history {
		if conversationOf(m, me) != conv {
			continue
		}
		if waiting[m.ID] || a.cancels[m.ID] != nil {
			keep[m.ID] = true
			kept = append(kept, m.ID)
		} else {
			gone[m.ID] = true
		}
	}
	a.mu.Unlock()
	// The file first: if it can't be rewritten, nothing has changed anywhere. It is
	// cleared by conversation, not by the list above, because it also holds messages the
	// window no longer shows (ones deleted "for me", and ones older than the newest 2000).
	dropped, err := a.forgetConversation(conv, me, keep, gone)
	if err != nil {
		return 0, nil, err
	}
	a.mu.Lock()
	n, left := 0, make([]Message, 0, len(a.history))
	for _, m := range a.history {
		if gone[m.ID] || dropped[m.ID] {
			n++
			continue
		}
		left = append(left, m)
	}
	a.history = left
	a.dropUnreadLocked(conv)
	for ref := range a.orphans {
		if gone[ref] || dropped[ref] {
			delete(a.orphans, ref)
		}
	}
	a.mu.Unlock()
	a.publish(map[string]any{"type": "cleared", "conv": conv, "kept": kept})
	return n, kept, nil
}

// forgetConversation rewrites history.jsonl without one conversation's messages (bar
// the ones to keep) and without the deletions, reactions and failure marks that point
// at them. It returns the messages it took out. also lists messages that may not have
// reached the file yet; they are remembered so they are not written afterwards.
func (a *App) forgetConversation(conv, me string, keep, also map[string]bool) (map[string]bool, error) {
	histMu.Lock()
	defer histMu.Unlock()
	dropped := map[string]bool{}
	remember := func() {
		for id := range also {
			histCleared[id] = true
		}
		for id := range dropped {
			histCleared[id] = true
		}
	}
	path := filepath.Join(a.dataDir, "history.jsonl")
	in, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			remember()
			return dropped, nil
		}
		return nil, err
	}
	tmp := path + ".tmp"
	out, err := os.Create(tmp)
	if err != nil {
		in.Close()
		return nil, err
	}
	fail := func(err error) (map[string]bool, error) {
		in.Close()
		out.Close()
		os.Remove(tmp)
		return nil, err
	}
	rd, wr := bufio.NewReaderSize(in, 256*1024), bufio.NewWriterSize(out, 256*1024)
	for {
		line, rerr := rd.ReadBytes('\n') // no length limit: one long line must not cut the rest off
		if body := bytes.TrimSpace(line); len(body) > 0 {
			var m Message
			drop := false
			if json.Unmarshal(body, &m) == nil {
				if m.Kind == "" {
					drop = m.ID != "" && !keep[m.ID] && conversationOf(m, me) == conv
					if drop {
						dropped[m.ID] = true
					}
				} else {
					drop = dropped[m.Ref] // a notice always follows its message in the file
				}
			}
			if !drop {
				if _, err := wr.Write(append(body, '\n')); err != nil {
					return fail(err)
				}
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return fail(rerr)
		}
	}
	if err := wr.Flush(); err != nil {
		return fail(err)
	}
	if err := out.Sync(); err != nil {
		return fail(err)
	}
	in.Close()
	if err := out.Close(); err != nil {
		os.Remove(tmp)
		return nil, err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return nil, err
	}
	remember()
	return dropped, nil
}
