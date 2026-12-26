package main

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func clearChat(t *testing.T, srv *httptest.Server, conv string) (cleared, kept int) {
	t.Helper()
	resp := post(t, srv.URL+"/api/clear", map[string]any{"conv": conv})
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("clearing %q: status %d", conv, resp.StatusCode)
	}
	var out struct{ Cleared, Kept int }
	json.NewDecoder(resp.Body).Decode(&out)
	return out.Cleared, out.Kept
}

func onDisk(t *testing.T, a *App) string {
	t.Helper()
	histMu.Lock()
	defer histMu.Unlock()
	b, _ := os.ReadFile(filepath.Join(a.dataDir, "history.jsonl"))
	return string(b)
}

func TestClearChatEmptiesOneConversationOnThisComputerOnly(t *testing.T) {
	a, b := newTestApp(t, "Asha"), newTestApp(t, "Bilal")
	asrv, bsrv := serve(t, a, nil), serve(t, b, nil)
	link(a, b, bsrv, appVersion)
	link(b, a, asrv, appVersion)

	sendText(t, asrv, b.cfg.ID, "the door code is 4471")
	sendText(t, asrv, b.cfg.ID, "second private one")
	sendText(t, asrv, "all", "hello everyone")
	sendText(t, bsrv, a.cfg.ID, "thanks")
	want := []string{"the door code is 4471", "second private one", "hello everyone", "thanks"}
	eventually(t, "both have all four", func() bool { return len(texts(a)) == 4 && len(texts(b)) == 4 })
	react(t, bsrv, idOf(t, b, "second private one"), "👍")
	eventually(t, "the reaction is saved", func() bool { return len(reactions(a, "second private one")) == 1 })
	// One is deleted "for me" first: it is hidden, but its line is still in the file.
	post(t, bsrv.URL+"/api/delete", map[string]any{"id": idOf(t, b, "the door code is 4471"), "scope": "me"})
	eventually(t, "Bilal no longer sees it", func() bool { return len(texts(b)) == 3 })
	if !strings.Contains(onDisk(t, b), "4471") {
		t.Fatal("test setup: the hidden message should still be in the file before the clear")
	}

	if n, kept := clearChat(t, bsrv, a.cfg.ID); n != 2 || kept != 0 {
		t.Fatalf("want 2 shown messages cleared and none kept, got %d and %d", n, kept)
	}
	if got := texts(b); !same(got, []string{"hello everyone"}) {
		t.Fatalf("Bilal's other chats must be untouched: %v", got)
	}
	disk := onDisk(t, b)
	for _, gone := range []string{"4471", "second private one", "thanks", "👍"} {
		if strings.Contains(disk, gone) {
			t.Errorf("%q is still in Bilal's history file after the clear", gone)
		}
	}
	if !strings.Contains(disk, "hello everyone") {
		t.Error("the Everyone chat was taken out of the file too")
	}
	if got := texts(a); len(got) != 4 {
		t.Fatalf("Asha must keep her copy of everything (%v): %v", want, got)
	}

	b = reopen(t, b) // and it stays cleared after a restart
	if got := texts(b); !same(got, []string{"hello everyone"}) {
		t.Fatalf("after a restart: %v", got)
	}

	if n, _ := clearChat(t, asrv, "all"); n != 1 {
		t.Fatalf("clearing Everyone on Asha's: %d", n)
	}
	if got := texts(a); !same(got, []string{"the door code is 4471", "second private one", "thanks"}) {
		t.Fatalf("Asha after clearing Everyone: %v", got)
	}
}

func TestClearChatKeepsAMessageThatIsStillWaitingToBeDelivered(t *testing.T) {
	a, b := newTestApp(t, "Asha"), newTestApp(t, "Bilal")
	asrv, bsrv := serve(t, a, nil), serve(t, b, nil)
	link(a, b, bsrv, appVersion)
	sendText(t, asrv, b.cfg.ID, "delivered already")
	eventually(t, "Bilal gets the first", func() bool { return len(texts(b)) == 1 })

	a.mu.Lock()
	a.peers[b.cfg.ID].Online = false // Bilal closes Wild Link
	a.mu.Unlock()
	sendText(t, asrv, b.cfg.ID, "for when you are back")
	if n := waitingCount(a); n != 1 {
		t.Fatalf("want one message waiting, got %d", n)
	}

	if n, kept := clearChat(t, asrv, b.cfg.ID); n != 1 || kept != 1 {
		t.Fatalf("want 1 cleared and 1 kept, got %d and %d", n, kept)
	}
	if got := texts(a); !same(got, []string{"for when you are back"}) {
		t.Fatalf("the waiting message should stay in the chat: %v", got)
	}
	arrives(a, b, bsrv)
	eventually(t, "it is still delivered", func() bool {
		return same(texts(b), []string{"delivered already", "for when you are back"})
	})
}

func TestMessagesAfterAClearAreSavedAsUsual(t *testing.T) {
	a, b := newTestApp(t, "Asha"), newTestApp(t, "Bilal")
	asrv, bsrv := serve(t, a, nil), serve(t, b, nil)
	link(a, b, bsrv, appVersion)
	link(b, a, asrv, appVersion)
	sendText(t, asrv, b.cfg.ID, "before")
	eventually(t, "Bilal gets it", func() bool { return len(texts(b)) == 1 })
	if n, _ := clearChat(t, bsrv, a.cfg.ID); n != 1 {
		t.Fatalf("cleared %d", n)
	}
	if n, _ := clearChat(t, bsrv, a.cfg.ID); n != 0 { // clearing an empty chat is fine
		t.Fatalf("clearing an empty chat removed %d", n)
	}
	sendText(t, asrv, b.cfg.ID, "after")
	eventually(t, "Bilal gets the new one", func() bool { return same(texts(b), []string{"after"}) })
	react(t, bsrv, idOf(t, b, "after"), "🙂")
	b = reopen(t, b)
	if got := texts(b); !same(got, []string{"after"}) || len(reactions(b, "after")) != 1 {
		t.Fatalf("after a restart: %v %v", got, reactions(b, "after"))
	}
	if resp := post(t, bsrv.URL+"/api/clear", map[string]any{"conv": ""}); resp.StatusCode != 400 {
		t.Fatalf("no chat named: status %d", resp.StatusCode)
	}
}

func TestClearChatSurvivesAnOverlongLineInTheHistory(t *testing.T) {
	a := newTestApp(t, "Asha")
	asrv := serve(t, a, nil)
	long := strings.Repeat("x", 5<<20) // longer than the reader's usual line limit
	a.store(Message{ID: "keep-1", From: "p1", FromName: "Priya", To: a.cfg.ID, Text: long, TS: 1})
	a.store(Message{ID: "go-1", From: "p2", FromName: "Chen", To: a.cfg.ID, Text: "clear me", TS: 2})
	a.store(Message{ID: "keep-2", From: "p1", FromName: "Priya", To: a.cfg.ID, Text: "after the long one", TS: 3})
	if n, _ := clearChat(t, asrv, "p2"); n != 1 {
		t.Fatalf("cleared %d", n)
	}
	disk := onDisk(t, a)
	if !strings.Contains(disk, "after the long one") || !strings.Contains(disk, long[:1000]) || strings.Contains(disk, "clear me") {
		t.Fatal("clearing one chat damaged the rest of the history file")
	}
}
