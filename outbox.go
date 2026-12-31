package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"time"
)

// Messages and files for people who can't be reached right now wait here, per person
// and in the order they were sent, and go out by themselves as soon as that person's
// Wild Link is heard on the network again. The queue is kept on disk, so it survives
// a restart of this computer. A receiver ignores a message it already has, which
// makes a repeated delivery harmless.

const (
	outboxKeep     = 30 * 24 * time.Hour // a message that has waited this long is given up on
	outboxMax      = 5000                // messages kept waiting for one person
	outboxGroupMax = 500                 // of which "Everyone" messages
	outboxRetryMax = time.Minute         // longest pause between tries while the person is online
)

var (
	errFileGone  = errors.New("the file was moved, changed or deleted")
	errCancelled = errors.New("cancelled")
)

// ---------- who gets it now, who gets it later ----------

// audience splits the people a message is for into those reachable right now and
// those who get it when they are next online. Someone who already has messages
// waiting counts as "later", so theirs keep arriving in the order they were sent.
func (a *App) audience(to string) (now []Peer, later []string, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if to == "all" {
		for id, p := range a.peers {
			if p.Online && len(a.outQ[id]) == 0 {
				now = append(now, *p)
			} else {
				later = append(later, id)
			}
		}
		sort.Slice(now, func(i, j int) bool { return now[i].ID < now[j].ID })
		sort.Strings(later)
		return now, later, nil
	}
	p, ok := a.peers[to]
	if !ok {
		return nil, nil, errors.New("that person isn't known on this computer yet")
	}
	if p.Online && len(a.outQ[to]) == 0 {
		return []Peer{*p}, nil, nil
	}
	return nil, []string{to}, nil
}

// ---------- the queue ----------

func (a *App) loadOutbox() {
	a.outQ = map[string][]Message{}
	if b, err := os.ReadFile(filepath.Join(a.dataDir, "outbox.json")); err == nil {
		json.Unmarshal(b, &a.outQ)
	}
	if a.outQ == nil {
		a.outQ = map[string][]Message{}
	}
	for id, q := range a.outQ {
		if len(q) == 0 {
			delete(a.outQ, id)
		} else if a.peers[id] == nil {
			a.peers[id] = &Peer{ID: id, Name: "Someone"}
		}
	}
}

func (a *App) saveOutboxLocked() {
	if a.dataDir == "" {
		return
	}
	b, _ := json.Marshal(a.outQ)
	tmp := filepath.Join(a.dataDir, "outbox.json.tmp")
	if os.WriteFile(tmp, b, 0o644) == nil {
		os.Rename(tmp, filepath.Join(a.dataDir, "outbox.json"))
	}
}

// enqueue keeps m for each of these people until it can be delivered.
func (a *App) enqueue(m Message, ids ...string) {
	if len(ids) == 0 {
		return
	}
	m.Pending, m.Failed = false, false
	a.mu.Lock()
	if a.outQ == nil {
		a.outQ = map[string][]Message{}
	}
	var added []string
next:
	for _, id := range ids {
		q := a.outQ[id]
		if id == "" || id == a.cfg.ID || len(q) >= outboxMax {
			continue
		}
		group := 0
		for _, x := range q {
			if x.ID == m.ID {
				continue next
			}
			if x.To == "all" {
				group++
			}
		}
		if m.To == "all" && group >= outboxGroupMax {
			continue
		}
		a.outQ[id] = append(q, m)
		added = append(added, id)
	}
	if len(added) > 0 {
		a.saveOutboxLocked()
	}
	a.mu.Unlock()
	for _, id := range added {
		go a.flushPeer(id)
	}
}

// unqueue withdraws a message from one person's queue, or from everyone's when
// peer is "". It reports whose queue it was in.
func (a *App) unqueue(peer, msgID string) map[string]bool {
	out := map[string]bool{}
	a.mu.Lock()
	for id, q := range a.outQ {
		if peer != "" && id != peer {
			continue
		}
		for i := range q {
			if q[i].ID != msgID {
				continue
			}
			out[id] = true
			if q = append(q[:i:i], q[i+1:]...); len(q) == 0 {
				delete(a.outQ, id)
			} else {
				a.outQ[id] = q
			}
			break
		}
	}
	if len(out) > 0 {
		a.saveOutboxLocked()
	}
	a.mu.Unlock()
	return out
}

// isWaitingLocked reports whether a message of ours to one person hasn't reached them yet.
func (a *App) isWaitingLocked(m Message) bool {
	if m.Kind != "" || m.To == "all" || m.From != a.cfg.ID {
		return false
	}
	for _, x := range a.outQ[m.To] {
		if x.ID == m.ID {
			return true
		}
	}
	return false
}

// waitingLocked lists our person-to-person messages that are still waiting.
func (a *App) waitingLocked() map[string]bool {
	w := map[string]bool{}
	for id, q := range a.outQ {
		for _, m := range q {
			if m.To == id && m.Kind == "" {
				w[m.ID] = true
			}
		}
	}
	return w
}

// ---------- delivery ----------

// wake starts delivery to someone who has just come online.
func (a *App) wake(id string) {
	a.mu.Lock()
	n := len(a.outQ[id])
	delete(a.outNext, id)
	delete(a.outFail, id)
	if a.outGen == nil {
		a.outGen = map[string]int{}
	}
	a.outGen[id]++
	a.mu.Unlock()
	if n > 0 {
		go a.flushPeer(id)
	}
}

// flushPeer delivers what is waiting for one person, oldest first, for as long as
// they are online. Only one runs per person at a time.
func (a *App) flushPeer(id string) {
	a.mu.Lock()
	if a.outBusy == nil {
		a.outBusy, a.outNext, a.outFail, a.outGen = map[string]bool{}, map[string]time.Time{}, map[string]int{}, map[string]int{}
	}
	if a.outBusy[id] {
		a.mu.Unlock()
		return
	}
	a.outBusy[id] = true
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		delete(a.outBusy, id)
		a.mu.Unlock()
	}()

	for {
		a.mu.Lock()
		p, q := a.peers[id], a.outQ[id]
		if p == nil || !p.Online || len(q) == 0 {
			a.mu.Unlock()
			return
		}
		peer, m, gen := *p, q[0], a.outGen[id]
		a.mu.Unlock()

		if time.Since(time.UnixMilli(m.TS)) > outboxKeep {
			if a.unqueue(id, m.ID)[id] {
				a.giveUp(m, peer.Name, nil)
			}
			continue
		}
		err := a.sendQueued(peer, m)
		switch {
		case err == nil:
			if a.unqueue(id, m.ID)[id] && m.Kind == "" && m.To != "all" {
				a.publish(map[string]any{"type": "delivered", "id": m.ID})
			}
			a.mu.Lock()
			delete(a.outNext, id)
			delete(a.outFail, id)
			a.mu.Unlock()
		case errors.Is(err, errFileGone), errors.Is(err, errCancelled):
			if a.unqueue(id, m.ID)[id] {
				a.giveUp(m, peer.Name, err)
			}
		default:
			a.mu.Lock()
			if a.outGen[id] != gen { // they came (back) online while this try was failing: go again now
				a.mu.Unlock()
				continue
			}
			a.outFail[id]++
			wait := 5 * time.Second << min(a.outFail[id]-1, 4)
			a.outNext[id] = time.Now().Add(min(wait, outboxRetryMax))
			a.mu.Unlock()
			log.Printf("waiting message for %s: %v", peer.Name, err)
			return // outboxLoop tries again
		}
	}
}

// sendQueued makes one attempt to deliver a waiting message.
func (a *App) sendQueued(p Peer, m Message) error {
	if m.File == "" {
		body, _ := json.Marshal(m)
		return postJSON(p, body)
	}
	path, ok := a.resolveLocal(m.SavedAs)
	if !ok {
		return errFileGone
	}
	f, err := os.Open(path)
	if err != nil {
		return errFileGone
	}
	defer f.Close()
	if st, err := f.Stat(); err != nil || st.Size() != m.FileSize {
		return errFileGone
	}

	// A file for one person shows its progress and can be cancelled like any other.
	show := m.To != "all" && m.Sticker == ""
	key := m.ID
	if !show {
		key += ">" + p.ID
	}
	ctx, cancel := context.WithCancel(context.Background())
	a.mu.Lock()
	a.cancels[key] = cancel
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		delete(a.cancels, key)
		a.mu.Unlock()
		cancel()
	}()

	wire := m
	wire.SavedAs = ""
	meta, _ := json.Marshal(wire)
	var progress int64
	finish := func(string) {}
	if show {
		finish = a.track(transfer{ID: m.ID, Dir: "out", Conv: conversationOf(m, a.cfg.ID), Who: p.Name, Name: m.File, Size: m.FileSize, FileSize: m.FileSize},
			func() int64 { return atomic.LoadInt64(&progress) })
	}
	err = a.sendFileOnce(ctx, p, m, meta, plainSrc{f}, path, &progress)
	switch {
	case ctx.Err() != nil:
		a.abortAt([]Peer{p}, m.ID)
		finish("cancelled")
		return errCancelled
	case err != nil:
		finish("waiting")
		return err
	}
	finish("done")
	return nil
}

// giveUp is the end of a waiting message that can't be delivered any more.
func (a *App) giveUp(m Message, name string, why error) {
	if m.Kind != "" {
		return
	}
	if m.To != "all" {
		a.markFailed(m.ID)
	}
	if errors.Is(why, errFileGone) {
		a.publish(map[string]any{"type": "toast", "text": "Couldn't send " + m.File + " to " + name + ": " + why.Error() + "."})
	}
}

// markFailed records that one of our messages was never delivered, and tells the window.
func (a *App) markFailed(id string) {
	a.mu.Lock()
	found := false
	for i := range a.history {
		if a.history[i].ID == id {
			a.history[i].Failed, found = true, true
		}
	}
	me := a.cfg.ID
	a.mu.Unlock()
	if !found {
		return
	}
	a.appendHistory(Message{ID: randID(), From: me, Kind: "failed", Ref: id, TS: time.Now().UnixMilli()})
	a.publish(map[string]any{"type": "failed", "id": id})
}

// outboxLoop retries deliveries that didn't go through and drops what has waited too long.
func (a *App) outboxLoop() {
	var swept time.Time
	for {
		now := time.Now()
		if now.Sub(swept) > 10*time.Minute {
			swept = now
			a.expireOutbox(now)
		}
		var ids []string
		a.mu.Lock()
		for id, q := range a.outQ {
			if p := a.peers[id]; len(q) > 0 && p != nil && p.Online && !a.outBusy[id] && !now.Before(a.outNext[id]) {
				ids = append(ids, id)
			}
		}
		a.mu.Unlock()
		for _, id := range ids {
			go a.flushPeer(id)
		}
		time.Sleep(4 * time.Second)
	}
}

func (a *App) expireOutbox(now time.Time) {
	type gone struct {
		m    Message
		name string
	}
	var dropped []gone
	a.mu.Lock()
	for id, q := range a.outQ {
		keep := q[:0:0]
		for _, m := range q {
			if now.Sub(time.UnixMilli(m.TS)) > outboxKeep {
				name := ""
				if p := a.peers[id]; p != nil {
					name = p.Name
				}
				dropped = append(dropped, gone{m, name})
			} else {
				keep = append(keep, m)
			}
		}
		if len(keep) == 0 {
			delete(a.outQ, id)
		} else {
			a.outQ[id] = keep
		}
	}
	if len(dropped) > 0 {
		a.saveOutboxLocked()
	}
	a.mu.Unlock()
	for _, g := range dropped {
		a.giveUp(g.m, g.name, nil)
	}
}

// ---------- the people this computer knows ----------

// Names of everyone heard on the network are kept, so somebody who is offline is
// still listed, and can be written to, after Wild Link restarts.

type knownPeer struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

func (a *App) loadPeers() {
	b, err := os.ReadFile(filepath.Join(a.dataDir, "peers.json"))
	if err != nil {
		return
	}
	var list []knownPeer
	json.Unmarshal(b, &list)
	for _, k := range list {
		if k.ID == "" || k.ID == a.cfg.ID || strings.TrimSpace(k.Name) == "" {
			continue
		}
		if p := a.peers[k.ID]; p == nil {
			a.peers[k.ID] = &Peer{ID: k.ID, Name: k.Name}
		} else {
			p.Name = k.Name // newer than the name in an old message
		}
	}
}

func (a *App) savePeersLocked() {
	if a.dataDir == "" {
		return
	}
	list := make([]knownPeer, 0, len(a.peers))
	for _, p := range a.peers {
		if p.Name != "" {
			list = append(list, knownPeer{p.ID, p.Name})
		}
	}
	sort.Slice(list, func(i, j int) bool { return list[i].ID < list[j].ID })
	b, _ := json.Marshal(list)
	os.WriteFile(filepath.Join(a.dataDir, "peers.json"), b, 0o644)
}
