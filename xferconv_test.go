package main

import (
	"encoding/json"
	"testing"
	"time"
)

// A transfer says which chat it belongs to, so the window can show its progress in
// that chat and nowhere else.
func TestATransferNamesTheChatItBelongsTo(t *testing.T) {
	a, b := newTestApp(t, "Asha"), newTestApp(t, "Bilal")
	asrv, bsrv := serve(t, a, nil), serve(t, b, nil)
	link(a, b, bsrv, appVersion)
	link(b, a, asrv, appVersion)
	sent, got := make(chan []byte, 4096), make(chan []byte, 4096)
	a.subs[sent], b.subs[got] = struct{}{}, struct{}{}

	convs := func(events chan []byte, dir string) map[string]bool {
		seen := map[string]bool{}
		for {
			select {
			case e := <-events:
				var tr transfer
				if json.Unmarshal(e, &tr) == nil && tr.Type == "transfer" && tr.Dir == dir {
					seen[tr.Conv] = true
				}
			default:
				return seen
			}
		}
	}
	only := func(what string, seen map[string]bool, want string) {
		t.Helper()
		if len(seen) != 1 || !seen[want] {
			t.Errorf("%s: transfers belong to %v, want only %q", what, seen, want)
		}
	}

	p, _ := randomFile(t, t.TempDir(), 3*1024*1024)
	if resp := post(t, asrv.URL+"/api/sendpaths", map[string]any{"to": b.cfg.ID, "paths": []string{p}}); resp.StatusCode != 202 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	waitFile(t, b, 30*time.Second)
	time.Sleep(150 * time.Millisecond)
	only("sending to one person", convs(sent, "out"), b.cfg.ID)
	only("receiving from one person", convs(got, "in"), a.cfg.ID)

	if resp := post(t, asrv.URL+"/api/sendpaths", map[string]any{"to": "all", "paths": []string{p}}); resp.StatusCode != 202 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	eventually(t, "Bilal has both files", func() bool { return countFiles(b) == 2 })
	time.Sleep(150 * time.Millisecond)
	only("sending to everyone", convs(sent, "out"), "all")
	only("receiving in Everyone", convs(got, "in"), "all")
}

func countFiles(a *App) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	n := 0
	for _, m := range a.history {
		if m.File != "" && m.SavedAs != "" {
			n++
		}
	}
	return n
}
