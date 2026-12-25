package main

import (
	"fmt"
	"net/http/httptest"
	"testing"
	"time"
)

// reactions lists the emoji on a message as "name:emoji", leaving out ones taken back.
func reactions(a *App, text string) []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []string
	for _, m := range a.history {
		if m.Text != text {
			continue
		}
		for _, r := range m.Reacts {
			if r.E != "" {
				out = append(out, r.Name+":"+r.E)
			}
		}
	}
	return out
}

func idOf(t *testing.T, a *App, text string) string {
	t.Helper()
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, m := range a.history {
		if m.Text == text {
			return m.ID
		}
	}
	t.Fatalf("%s has no message %q", a.cfg.Name, text)
	return ""
}

func react(t *testing.T, srv *httptest.Server, id, emoji string) int {
	t.Helper()
	return post(t, srv.URL+"/api/react", map[string]any{"id": id, "emoji": emoji}).StatusCode
}

func TestReactionReachesTheOtherPersonAndCanBeChangedOrTakenBack(t *testing.T) {
	a, b := newTestApp(t, "Asha"), newTestApp(t, "Bilal")
	asrv, bsrv := serve(t, a, nil), serve(t, b, nil)
	link(a, b, bsrv, appVersion)
	link(b, a, asrv, appVersion)

	sendText(t, asrv, b.cfg.ID, "Lunch at one?")
	eventually(t, "Bilal gets the message", func() bool { return same(texts(b), []string{"Lunch at one?"}) })
	id := idOf(t, b, "Lunch at one?")

	if s := react(t, bsrv, id, "👍"); s != 204 {
		t.Fatalf("reacting: status %d", s)
	}
	eventually(t, "Asha sees Bilal's thumbs up", func() bool { return same(reactions(a, "Lunch at one?"), []string{"Bilal:👍"}) })

	react(t, asrv, id, "❤️")
	eventually(t, "both see both reactions", func() bool {
		return len(reactions(a, "Lunch at one?")) == 2 && len(reactions(b, "Lunch at one?")) == 2
	})

	react(t, bsrv, id, "😂") // another emoji replaces the first: one each, as in WhatsApp
	eventually(t, "Bilal's reaction changed for both", func() bool {
		want := []string{"Asha:❤️", "Bilal:😂"}
		return same(reactions(a, "Lunch at one?"), want) && same(reactions(b, "Lunch at one?"), want)
	})

	react(t, bsrv, id, "😂") // the same emoji again takes it back
	eventually(t, "Bilal's reaction is gone for both", func() bool {
		want := []string{"Asha:❤️"}
		return same(reactions(a, "Lunch at one?"), want) && same(reactions(b, "Lunch at one?"), want)
	})

	if s := react(t, bsrv, id, "nice"); s != 400 {
		t.Fatalf("words are not a reaction: status %d", s)
	}
	if s := react(t, bsrv, "no-such-message", "👍"); s != 404 {
		t.Fatalf("reacting to nothing: status %d", s)
	}
}

func TestReactionWaitsForSomeoneOfflineAndSurvivesARestart(t *testing.T) {
	a, b := newTestApp(t, "Asha"), newTestApp(t, "Bilal")
	asrv, bsrv := serve(t, a, nil), serve(t, b, nil)
	knows(a, b) // Bilal's Wild Link is closed

	sendText(t, asrv, b.cfg.ID, "See you tomorrow")
	id := idOf(t, a, "See you tomorrow")
	react(t, asrv, id, "🔥")
	react(t, asrv, id, "⭐") // changed her mind before he was back: only the last one waits
	if n := waitingCount(a); n != 2 {
		t.Fatalf("want the message and one reaction waiting, got %d", n)
	}

	a = reopen(t, a) // Asha's computer restarts overnight
	if !same(reactions(a, "See you tomorrow"), []string{"Asha:⭐"}) {
		t.Fatalf("Asha's own reaction after a restart: %v", reactions(a, "See you tomorrow"))
	}
	asrv2 := serve(t, a, nil)
	link(b, a, asrv2, appVersion)
	arrives(a, b, bsrv)
	eventually(t, "Bilal gets the message with its reaction", func() bool {
		return same(reactions(b, "See you tomorrow"), []string{"Asha:⭐"})
	})
	eventually(t, "nothing is left waiting", func() bool { return waitingCount(a) == 0 })

	b = reopen(t, b)
	if !same(reactions(b, "See you tomorrow"), []string{"Asha:⭐"}) {
		t.Fatalf("Bilal's copy after a restart: %v", reactions(b, "See you tomorrow"))
	}
}

func TestReactionThatArrivesBeforeItsMessageIsKept(t *testing.T) {
	a, b := newTestApp(t, "Asha"), newTestApp(t, "Bilal")
	bsrv := serve(t, b, nil)
	now := time.Now().UnixMilli()
	msg := Message{ID: "m1", From: a.cfg.ID, FromName: "Asha", To: "all", Text: "Good morning", TS: now}
	early := Message{ID: "r1", From: "someone-else", FromName: "Chen", To: "all", Kind: "react", Ref: "m1", Text: "👋", TS: now + 5}

	post(t, bsrv.URL+"/peer/msg", early)
	post(t, bsrv.URL+"/peer/msg", msg)
	eventually(t, "the early reaction lands on its message", func() bool {
		return same(reactions(b, "Good morning"), []string{"Chen:👋"})
	})
	post(t, bsrv.URL+"/peer/msg", early) // sent twice
	time.Sleep(50 * time.Millisecond)
	if got := reactions(b, "Good morning"); !same(got, []string{"Chen:👋"}) {
		t.Fatalf("a repeated notice changed things: %v", got)
	}
}

func TestOnlyPeopleInAConversationCanReactToIt(t *testing.T) {
	a, b := newTestApp(t, "Asha"), newTestApp(t, "Bilal")
	bsrv := serve(t, b, nil)
	now := time.Now().UnixMilli()
	post(t, bsrv.URL+"/peer/msg", Message{ID: "m1", From: a.cfg.ID, FromName: "Asha", To: b.cfg.ID, Text: "Just between us", TS: now})
	eventually(t, "Bilal gets the private message", func() bool { return same(texts(b), []string{"Just between us"}) })

	post(t, bsrv.URL+"/peer/msg", Message{ID: "r1", From: "outsider", FromName: "Mallory", To: b.cfg.ID, Kind: "react", Ref: "m1", Text: "👀", TS: now + 1})
	post(t, bsrv.URL+"/peer/msg", Message{ID: "r2", From: a.cfg.ID, FromName: "Asha", To: b.cfg.ID, Kind: "react", Ref: "m1", Text: "<b>hi</b>", TS: now + 2})
	post(t, bsrv.URL+"/peer/msg", Message{ID: "r3", From: a.cfg.ID, FromName: "Asha", To: b.cfg.ID, Kind: "react", Ref: "m1", Text: "🙂", TS: now + 3})
	eventually(t, "Asha's reaction arrives", func() bool { return len(reactions(b, "Just between us")) == 1 })
	if got := reactions(b, "Just between us"); !same(got, []string{"Asha:🙂"}) {
		t.Fatalf("only Asha's emoji should be there: %v", got)
	}
}

func TestNewestReactionWinsWhateverOrderTheyArriveIn(t *testing.T) {
	m := Message{ID: "m1"}
	newer := Message{From: "p", FromName: "Priya", Text: "❤️", TS: 200}
	older := Message{From: "p", FromName: "Priya", Text: "👍", TS: 100}
	if !setReaction(&m, newer) || setReaction(&m, older) {
		t.Fatal("an older reaction arriving late replaced a newer one")
	}
	gone := Message{From: "p", FromName: "Priya", Text: "", TS: 300}
	if !setReaction(&m, gone) || setReaction(&m, newer) {
		t.Fatal("a reaction that was taken back came back")
	}
	if len(m.Reacts) != 1 || m.Reacts[0].E != "" {
		t.Fatalf("want one taken-back mark, got %+v", m.Reacts)
	}
}

func TestWhatCountsAsAReaction(t *testing.T) {
	for e, want := range map[string]bool{
		"👍": true, "❤️": true, "👨‍👩‍👧": true, "🇮🇳": true, "👍🏽": true, "☺️": true, "⭐": true,
		"": false, "a": false, "7": false, "#": false, "ok 👍": false, "<script>": false, "\u200d": false, "\ufe0f": false,
		"👍👍👍👍👍👍👍👍👍👍👍👍👍": false,
	} {
		if validReaction(e) != want {
			t.Errorf("validReaction(%q) should be %v", e, want)
		}
	}
}

func TestDeletingAMessageForEveryoneTakesItsReactionsWithIt(t *testing.T) {
	a, b := newTestApp(t, "Asha"), newTestApp(t, "Bilal")
	asrv, bsrv := serve(t, a, nil), serve(t, b, nil)
	link(a, b, bsrv, appVersion)
	link(b, a, asrv, appVersion)
	sendText(t, asrv, "all", "Wrong chat")
	eventually(t, "Bilal gets it", func() bool { return same(texts(b), []string{"Wrong chat"}) })
	id := idOf(t, b, "Wrong chat")
	react(t, bsrv, id, "😂")
	eventually(t, "Asha sees the reaction", func() bool { return len(reactions(a, "Wrong chat")) == 1 })

	if s := post(t, asrv.URL+"/api/delete", map[string]any{"id": id, "scope": "all"}).StatusCode; s != 204 {
		t.Fatalf("deleting: status %d", s)
	}
	eventually(t, "it is gone for both", func() bool {
		return same(texts(a), []string{"(deleted)"}) && same(texts(b), []string{"(deleted)"})
	})
	for _, app := range []*App{a, b} {
		app.mu.Lock()
		left := fmt.Sprint(app.history[0].Reacts)
		app.mu.Unlock()
		if left != "[]" {
			t.Fatalf("%s still has reactions on a deleted message: %s", app.cfg.Name, left)
		}
	}
	if s := react(t, bsrv, id, "👍"); s != 404 {
		t.Fatalf("reacting to a deleted message: status %d", s)
	}
	b = reopen(t, b)
	if !same(texts(b), []string{"(deleted)"}) || len(b.history[0].Reacts) != 0 {
		t.Fatalf("after a restart the deleted message has %v", b.history[0].Reacts)
	}
}
