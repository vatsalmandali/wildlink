package main

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func unreadOf(a *App) map[string]int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.unreadCountsLocked()
}

// seenTexts lists the messages a person sent that the other side has looked at.
func seenTexts(a *App) []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []string
	for _, m := range a.history {
		if m.Seen != 0 {
			out = append(out, m.Text)
		}
	}
	return out
}

// queuedFor counts everything waiting for one person, notices included.
func queuedFor(a *App, peer string) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.outQ[peer])
}

func read(t *testing.T, srv *httptest.Server, conv string) {
	t.Helper()
	if s := post(t, srv.URL+"/api/read", map[string]any{"conv": conv}).StatusCode; s != 204 {
		t.Fatalf("marking %s read: status %d", conv, s)
	}
}

func TestSenderIsToldWhenTheirMessagesAreSeenAndItSurvivesARestart(t *testing.T) {
	a, b := newTestApp(t, "Asha"), newTestApp(t, "Bilal")
	asrv, bsrv := serve(t, a, nil), serve(t, b, nil)
	link(a, b, bsrv, appVersion)
	link(b, a, asrv, appVersion)
	events := make(chan []byte, 64)
	a.subs[events] = struct{}{}

	sendText(t, asrv, b.cfg.ID, "one")
	sendText(t, asrv, b.cfg.ID, "two")
	eventually(t, "Bilal has two unread from Asha", func() bool { return unreadOf(b)[a.cfg.ID] == 2 })
	if got := seenTexts(a); len(got) != 0 {
		t.Fatalf("nothing has been looked at yet, but Asha shows %v as seen", got)
	}

	read(t, bsrv, a.cfg.ID)
	if n := len(unreadOf(b)); n != 0 {
		t.Errorf("Bilal still has unread chats after opening it: %v", unreadOf(b))
	}
	eventually(t, "Asha sees both as seen", func() bool { return same(seenTexts(a), []string{"one", "two"}) })
	told := false
	for len(events) > 0 {
		if strings.Contains(string(<-events), `"type":"seen"`) {
			told = true
		}
	}
	if !told {
		t.Error("Asha's window was not told")
	}

	// A message sent afterwards is not seen until Bilal looks again.
	sendText(t, asrv, b.cfg.ID, "three")
	eventually(t, "Bilal has one unread", func() bool { return unreadOf(b)[a.cfg.ID] == 1 })
	time.Sleep(50 * time.Millisecond)
	if !same(seenTexts(a), []string{"one", "two"}) {
		t.Errorf("seen = %v, want only the first two", seenTexts(a))
	}

	// Both restart: Bilal's unread count and Asha's "seen" are still there.
	if n := unreadOf(reopen(t, b))[a.cfg.ID]; n != 1 {
		t.Errorf("Bilal has %d unread after a restart, want 1", n)
	}
	if got := seenTexts(reopen(t, a)); !same(got, []string{"one", "two"}) {
		t.Errorf("after a restart Asha shows %v as seen, want the first two", got)
	}
}

func TestSeenReceiptWaitsForASenderWhoWentOffline(t *testing.T) {
	a, b := newTestApp(t, "Asha"), newTestApp(t, "Bilal")
	asrv, bsrv := serve(t, a, nil), serve(t, b, nil)
	link(a, b, bsrv, appVersion)

	sendText(t, asrv, b.cfg.ID, "see you tomorrow")
	eventually(t, "Bilal gets it", func() bool { return unreadOf(b)[a.cfg.ID] == 1 })
	b.mu.Lock() // Asha has gone offline by the time Bilal reads it
	b.peers[a.cfg.ID] = &Peer{ID: a.cfg.ID, Name: "Asha"}
	b.mu.Unlock()
	read(t, bsrv, a.cfg.ID)
	read(t, bsrv, a.cfg.ID) // looking again sends nothing more
	if n := queuedFor(b, a.cfg.ID); n != 1 {
		t.Fatalf("%d receipts waiting for Asha, want 1", n)
	}
	b2 := reopen(t, b) // and it survives Bilal restarting
	arrives(b2, a, asrv)
	eventually(t, "Asha learns it was seen", func() bool { return same(seenTexts(a), []string{"see you tomorrow"}) })
	eventually(t, "nothing is left waiting", func() bool { return queuedFor(b2, a.cfg.ID) == 0 })
}

func TestOnlyThePersonAMessageWasForCanMarkItSeen(t *testing.T) {
	a, b, c := newTestApp(t, "Asha"), newTestApp(t, "Bilal"), newTestApp(t, "Chen")
	asrv, bsrv := serve(t, a, nil), serve(t, b, nil)
	link(a, b, bsrv, appVersion)
	sendText(t, asrv, b.cfg.ID, "for Bilal only")
	sendText(t, asrv, "all", "for everyone")
	eventually(t, "Bilal gets both", func() bool { return len(texts(b)) == 2 })

	forged := Message{ID: randID(), From: c.cfg.ID, FromName: "Chen", To: a.cfg.ID, Kind: "seen", Ref: idOf(t, a, "for Bilal only"), TS: time.Now().UnixMilli()}
	post(t, asrv.URL+"/peer/msg", forged)
	group := Message{ID: randID(), From: b.cfg.ID, FromName: "Bilal", To: a.cfg.ID, Kind: "seen", Ref: idOf(t, a, "for everyone"), TS: time.Now().UnixMilli()}
	post(t, asrv.URL+"/peer/msg", group)
	theirs := Message{ID: randID(), From: a.cfg.ID, FromName: "Asha", To: b.cfg.ID, Text: "claims to be seen already", Seen: 5, TS: time.Now().UnixMilli()}
	post(t, bsrv.URL+"/peer/msg", theirs)
	time.Sleep(50 * time.Millisecond)
	if got := seenTexts(a); len(got) != 0 {
		t.Errorf("Asha shows %v as seen; neither receipt should count", got)
	}
	if got := seenTexts(b); len(got) != 0 {
		t.Errorf("Bilal took a seen mark from another computer: %v", got)
	}
}

func TestUnreadCountsFollowDeletingAndClearing(t *testing.T) {
	a, b := newTestApp(t, "Asha"), newTestApp(t, "Bilal")
	asrv, bsrv := serve(t, a, nil), serve(t, b, nil)
	link(a, b, bsrv, appVersion)
	link(b, a, asrv, appVersion)

	sendText(t, asrv, b.cfg.ID, "oops")
	sendText(t, asrv, b.cfg.ID, "hello")
	sendText(t, asrv, "all", "team lunch")
	eventually(t, "Bilal has 2 from Asha and 1 in Everyone", func() bool { u := unreadOf(b); return u[a.cfg.ID] == 2 && u["all"] == 1 })
	if own := unreadOf(a); len(own) != 0 {
		t.Errorf("Asha's own messages count as unread for her: %v", own)
	}

	post(t, asrv.URL+"/api/delete", map[string]any{"id": idOf(t, a, "oops"), "scope": "all"})
	eventually(t, "the deleted one no longer counts", func() bool { return unreadOf(b)[a.cfg.ID] == 1 })

	read(t, bsrv, "all") // Everyone has no receipts, but its count clears
	if u := unreadOf(b); u["all"] != 0 || u[a.cfg.ID] != 1 {
		t.Errorf("after reading Everyone: %v", u)
	}
	clearChat(t, bsrv, a.cfg.ID)
	if u := unreadOf(b); len(u) != 0 {
		t.Errorf("after clearing the chat: %v", u)
	}
	time.Sleep(50 * time.Millisecond)
	if got := seenTexts(a); len(got) != 0 {
		t.Errorf("clearing or reading Everyone told Asha her messages were seen: %v", got)
	}
}
