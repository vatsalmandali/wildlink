package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// ---------- helpers ----------

// knows makes a aware of b without b being online (as after a restart, or once b has left).
func knows(a, b *App) { a.peers[b.cfg.ID] = &Peer{ID: b.cfg.ID, Name: b.cfg.Name} }

// arrives is b's Wild Link being heard on the network by a.
func arrives(a, b *App, bsrv *httptest.Server) {
	a.touchPeer(b.cfg.ID, b.cfg.Name, "127.0.0.1", portOf(bsrv), &announcement{Version: appVersion})
}

// reopen is the same computer after Wild Link restarts.
func reopen(t *testing.T, old *App) *App {
	t.Helper()
	a := newTestApp(t, old.cfg.Name)
	a.dataDir, a.dlDir, a.cfg = old.dataDir, old.dlDir, old.cfg
	a.loadHistory()
	a.loadUnread()
	a.loadPeers()
	a.loadOutbox()
	a.loadRefs()
	return a
}

func texts(a *App) []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []string
	for _, m := range a.history {
		if m.Deleted {
			out = append(out, "(deleted)")
		} else {
			out = append(out, m.Text+m.File)
		}
	}
	return out
}

func waitingCount(a *App) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	n := 0
	for _, q := range a.outQ {
		n += len(q)
	}
	return n
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(15 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("never happened: %s", what)
}

func sendText(t *testing.T, srv *httptest.Server, to, text string) {
	t.Helper()
	if resp := post(t, srv.URL+"/api/send", map[string]any{"to": to, "text": text}); resp.StatusCode != 204 {
		t.Fatalf("sending %q: status %d", text, resp.StatusCode)
	}
}

func same(a, b []string) bool { return fmt.Sprint(a) == fmt.Sprint(b) }

// ---------- tests ----------

func TestMessagesWaitForSomeoneOfflineAndSurviveARestart(t *testing.T) {
	a, b := newTestApp(t, "Asha"), newTestApp(t, "Bilal")
	asrv, bsrv := serve(t, a, nil), serve(t, b, nil)
	knows(a, b)

	for _, s := range []string{"one", "two", "three"} {
		sendText(t, asrv, b.cfg.ID, s)
	}
	a.mu.Lock()
	marked := len(a.waitingLocked())
	a.mu.Unlock()
	if got := texts(a); !same(got, []string{"one", "two", "three"}) || marked != 3 {
		t.Fatalf("sender should show all three as waiting: %v, %d marked", got, marked)
	}
	if got := texts(b); len(got) != 0 {
		t.Fatalf("receiver is offline but has %v", got)
	}

	// Wild Link restarts before Bilal is back: nothing is lost.
	a2 := reopen(t, a)
	if n := waitingCount(a2); n != 3 {
		t.Fatalf("%d messages waiting after a restart, want 3", n)
	}
	arrives(a2, b, bsrv)
	eventually(t, "Bilal gets all three in order", func() bool { return same(texts(b), []string{"one", "two", "three"}) })
	eventually(t, "nothing is left waiting", func() bool { return waitingCount(a2) == 0 })
	raw, _ := os.ReadFile(filepath.Join(a2.dataDir, "outbox.json"))
	if strings.TrimSpace(string(raw)) != "{}" {
		t.Errorf("queue on disk should be empty, is %s", raw)
	}
	// And the name learnt from the network is remembered for next time.
	if p := reopen(t, a2).peers[b.cfg.ID]; p == nil || p.Name != "Bilal" {
		t.Errorf("Bilal should still be listed after a restart, got %+v", p)
	}
}

func TestMessageToSomeoneUnreachableIsKeptAndTellsTheWindow(t *testing.T) {
	a, b := newTestApp(t, "Asha"), newTestApp(t, "Bilal")
	asrv, bsrv := serve(t, a, nil), serve(t, b, nil)
	dead := httptest.NewServer(http.NotFoundHandler())
	link(a, b, dead, appVersion) // looks online, but nothing answers there
	dead.Close()
	events := make(chan []byte, 64)
	a.subs[events] = struct{}{}

	sendText(t, asrv, b.cfg.ID, "hello")
	sendText(t, asrv, b.cfg.ID, "again")
	if n := waitingCount(a); n != 2 {
		t.Fatalf("%d waiting, want 2", n)
	}
	var first struct {
		Type string
		Msg  Message
	}
	json.Unmarshal(<-events, &first)
	if first.Type != "msg" || !first.Msg.Pending {
		t.Fatalf("the window should be told the message is waiting: %+v", first)
	}

	a.mu.Lock()
	a.peers[b.cfg.ID].Online = false
	a.mu.Unlock()
	arrives(a, b, bsrv)
	eventually(t, "both arrive in order", func() bool { return same(texts(b), []string{"hello", "again"}) })
	delivered := 0
	for end := time.After(5 * time.Second); delivered < 2; {
		select {
		case e := <-events:
			if bytes.Contains(e, []byte(`"delivered"`)) {
				delivered++
			}
		case <-end:
			t.Fatalf("the window was told about %d deliveries, want 2", delivered)
		}
	}
	a.mu.Lock()
	for _, m := range a.history {
		if m.Pending || m.Failed {
			t.Errorf("stored history must not carry window-only marks: %+v", m)
		}
	}
	a.mu.Unlock()
}

func TestEveryoneMessageReachesPeopleWhoWereOffline(t *testing.T) {
	a, b, c := newTestApp(t, "Asha"), newTestApp(t, "Bilal"), newTestApp(t, "Chen")
	asrv, bsrv, csrv := serve(t, a, nil), serve(t, b, nil), serve(t, c, nil)
	link(a, b, bsrv, appVersion)
	knows(a, c)

	sendText(t, asrv, "all", "lunch at one")
	eventually(t, "Bilal, who is online, gets it at once", func() bool { return same(texts(b), []string{"lunch at one"}) })
	if got := texts(c); len(got) != 0 {
		t.Fatalf("Chen is offline but has %v", got)
	}
	arrives(a, c, csrv)
	eventually(t, "Chen gets it on coming back", func() bool { return same(texts(c), []string{"lunch at one"}) })
	eventually(t, "nothing is left waiting", func() bool { return waitingCount(a) == 0 })
	if got := texts(b); !same(got, []string{"lunch at one"}) {
		t.Errorf("Bilal should have it exactly once, has %v", got)
	}
}

func TestFilesWaitForSomeoneOffline(t *testing.T) {
	a, b := newTestApp(t, "Asha"), newTestApp(t, "Bilal")
	asrv, bsrv := serve(t, a, nil), serve(t, b, nil)
	knows(a, b)

	// One picked from where it is on disk, one dropped into the window.
	picked, want := randomFile(t, t.TempDir(), 9*1024*1024+77)
	if resp := post(t, asrv.URL+"/api/sendpaths", map[string]any{"to": b.cfg.ID, "paths": []string{picked}}); resp.StatusCode != 202 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	eventually(t, "the picked file is waiting", func() bool { return waitingCount(a) == 1 })
	dropped := bytes.Repeat([]byte("wild link "), 300_000)
	resp, err := http.Post(fmt.Sprintf("%s/api/sendfile?to=%s&name=notes.txt&size=%d", asrv.URL, b.cfg.ID, len(dropped)), "application/octet-stream", bytes.NewReader(dropped))
	if err != nil || resp.StatusCode != 204 {
		t.Fatalf("dropping a file for someone offline: %v, status %v", err, resp)
	}
	if n := waitingCount(a); n != 2 {
		t.Fatalf("%d waiting, want 2", n)
	}

	a2 := reopen(t, a) // the references to both files survive a restart too
	arrives(a2, b, bsrv)
	eventually(t, "both files arrive, in order", func() bool { return same(texts(b), []string{"big video.mp4", "notes.txt"}) })
	eventually(t, "nothing is left waiting", func() bool { return waitingCount(a2) == 0 })
	b.mu.Lock()
	first, second := b.history[0], b.history[1]
	b.mu.Unlock()
	p1, _ := b.resolveLocal(first.SavedAs)
	p2, _ := b.resolveLocal(second.SavedAs)
	if sumFile(t, p1) != want {
		t.Error("the picked file arrived changed")
	}
	if got, _ := os.ReadFile(p2); !bytes.Equal(got, dropped) {
		t.Error("the dropped file arrived changed")
	}

	// Being told about a file a second time doesn't make a second copy.
	a2.enqueue(first, b.cfg.ID)
	a2.mu.Lock()
	a2.outQ[b.cfg.ID][0].SavedAs = "@ref:" + first.ID
	a2.mu.Unlock()
	go a2.flushPeer(b.cfg.ID)
	eventually(t, "the repeat is accepted", func() bool { return waitingCount(a2) == 0 })
	if got := texts(b); len(got) != 2 {
		t.Errorf("receiver should still have two files, has %v", got)
	}
}

func TestDeletingAWaitingMessageMeansItIsNeverDelivered(t *testing.T) {
	a, b := newTestApp(t, "Asha"), newTestApp(t, "Bilal")
	asrv, bsrv := serve(t, a, nil), serve(t, b, nil)
	knows(a, b)

	sendText(t, asrv, b.cfg.ID, "sent by mistake")
	sendText(t, asrv, b.cfg.ID, "the right one")
	a.mu.Lock()
	wrong := a.history[0].ID
	a.mu.Unlock()
	if resp := post(t, asrv.URL+"/api/delete", map[string]any{"id": wrong, "scope": "all"}); resp.StatusCode != 204 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	arrives(a, b, bsrv)
	eventually(t, "only the right one arrives", func() bool { return same(texts(b), []string{"the right one"}) })
	eventually(t, "nothing is left waiting", func() bool { return waitingCount(a) == 0 })
	time.Sleep(200 * time.Millisecond)
	if got := texts(b); !same(got, []string{"the right one"}) {
		t.Errorf("receiver has %v", got)
	}
}

func TestDeleteForEveryoneReachesSomeoneWhoWentOffline(t *testing.T) {
	a, b := newTestApp(t, "Asha"), newTestApp(t, "Bilal")
	asrv, bsrv := serve(t, a, nil), serve(t, b, nil)
	link(a, b, bsrv, appVersion)

	sendText(t, asrv, b.cfg.ID, "oops")
	eventually(t, "it arrives", func() bool { return same(texts(b), []string{"oops"}) })
	a.mu.Lock()
	id := a.history[0].ID
	a.peers[b.cfg.ID].Online = false // Bilal closes Wild Link
	a.mu.Unlock()
	if resp := post(t, asrv.URL+"/api/delete", map[string]any{"id": id, "scope": "all"}); resp.StatusCode != 204 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if got := texts(b); !same(got, []string{"oops"}) {
		t.Fatalf("receiver is offline, should be unchanged: %v", got)
	}
	arrives(a, b, bsrv)
	eventually(t, "the message is withdrawn when Bilal is back", func() bool { return same(texts(b), []string{"(deleted)"}) })
}

func TestWaitingFileThatWasMovedIsMarkedNotDelivered(t *testing.T) {
	a, b := newTestApp(t, "Asha"), newTestApp(t, "Bilal")
	asrv, bsrv := serve(t, a, nil), serve(t, b, nil)
	knows(a, b)

	picked, _ := randomFile(t, t.TempDir(), 64*1024)
	post(t, asrv.URL+"/api/sendpaths", map[string]any{"to": b.cfg.ID, "paths": []string{picked}})
	eventually(t, "the file is waiting", func() bool { return waitingCount(a) == 1 })
	sendText(t, asrv, b.cfg.ID, "see the video")
	os.Remove(picked)

	arrives(a, b, bsrv)
	eventually(t, "the message after it still arrives", func() bool { return same(texts(b), []string{"see the video"}) })
	failed := func(x *App) bool {
		x.mu.Lock()
		defer x.mu.Unlock()
		return len(x.history) == 2 && x.history[0].Failed && !x.history[1].Failed
	}
	eventually(t, "the file is marked not delivered", func() bool { return failed(a) })
	if !failed(reopen(t, a)) {
		t.Error("the not-delivered mark should survive a restart")
	}
}
