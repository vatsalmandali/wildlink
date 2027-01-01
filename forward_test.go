package main

import (
	"os"
	"testing"
	"time"
)

// find returns the first message in an app's history that passes the check.
func find(a *App, ok func(Message) bool) (Message, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, m := range a.history {
		if ok(m) {
			return m, true
		}
	}
	return Message{}, false
}

// Forwarding sends what is in one chat on to others, marked as forwarded: text as it
// is, and a file from where it already sits on this computer.
func TestForwardingAMessage(t *testing.T) {
	a, b, c := newTestApp(t, "Asha"), newTestApp(t, "Bilal"), newTestApp(t, "Chitra")
	asrv, bsrv, csrv := serve(t, a, nil), serve(t, b, nil), serve(t, c, nil)
	link(a, b, bsrv, appVersion)
	link(a, c, csrv, appVersion)
	link(b, a, asrv, appVersion)
	link(c, a, asrv, appVersion)
	forward := func(id string, to ...string) int {
		t.Helper()
		return post(t, asrv.URL+"/api/forward", map[string]any{"id": id, "to": to}).StatusCode
	}

	// Text that Bilal sent Asha goes on to Chitra and to Everyone.
	sendText(t, bsrv, a.cfg.ID, "the render is done")
	var got Message
	eventually(t, "Asha has Bilal's text", func() (ok bool) {
		got, ok = find(a, func(m Message) bool { return m.Text == "the render is done" })
		return
	})
	if code := forward(got.ID, c.cfg.ID, "all", c.cfg.ID); code != 202 {
		t.Fatalf("forwarding text: status %d", code)
	}
	eventually(t, "Chitra has it twice: in her own chat and in Everyone", func() bool {
		own, ok1 := find(c, func(m Message) bool { return m.Text == "the render is done" && m.To == c.cfg.ID })
		all, ok2 := find(c, func(m Message) bool { return m.Text == "the render is done" && m.To == "all" })
		return ok1 && ok2 && own.Fwd && all.Fwd && own.From == a.cfg.ID && all.From == a.cfg.ID
	})
	eventually(t, "Bilal has the Everyone copy", func() bool {
		_, ok := find(b, func(m Message) bool { return m.To == "all" && m.Fwd })
		return ok
	})
	a.mu.Lock()
	copies := 0
	for _, m := range a.history {
		if m.Fwd && m.To == c.cfg.ID {
			copies++
		}
	}
	a.mu.Unlock()
	if copies != 1 {
		t.Errorf("a person named twice got %d copies, want 1", copies)
	}

	// A file Bilal sent Asha goes on to Chitra, byte for byte, with no new copy on Asha's disk.
	p, sum := randomFile(t, t.TempDir(), 2*1024*1024)
	if resp := post(t, bsrv.URL+"/api/sendpaths", map[string]any{"to": a.cfg.ID, "paths": []string{p}}); resp.StatusCode != 202 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	have := waitFile(t, a, 30*time.Second)
	fileMsg, _ := find(a, func(m Message) bool { return m.File != "" && m.SavedAs != "" })
	sentBefore, _ := os.ReadDir(a.dlDir + "/Sent")
	if code := forward(fileMsg.ID, c.cfg.ID); code != 202 {
		t.Fatalf("forwarding a file: status %d", code)
	}
	arrived := waitFile(t, c, 30*time.Second)
	if sumFile(t, arrived) != sum {
		t.Error("the forwarded file is not the same as the original")
	}
	if m, _ := find(c, func(m Message) bool { return m.File != "" }); !m.Fwd || m.File != fileMsg.File {
		t.Errorf("Chitra's copy: fwd=%v name=%q, want forwarded %q", m.Fwd, m.File, fileMsg.File)
	}
	mine, ok := find(a, func(m Message) bool { return m.File != "" && m.To == c.cfg.ID })
	if !ok || !mine.Fwd {
		t.Fatalf("Asha's own record of the forward is missing or unmarked: %+v", mine)
	}
	if where, ok := a.resolveLocal(mine.SavedAs); !ok || where != have {
		t.Errorf("Asha's forwarded message points at %q, want the file she already had, %q", where, have)
	}
	if sentAfter, _ := os.ReadDir(a.dlDir + "/Sent"); len(sentAfter) != len(sentBefore) {
		t.Error("forwarding a file made another copy of it")
	}

	// What can't be forwarded says so instead of sending something empty.
	if code := forward(fileMsg.ID, "nobody-with-this-id"); code != 409 {
		t.Errorf("forwarding to someone unknown: status %d, want 409", code)
	}
	if code := forward("no-such-message", c.cfg.ID); code != 404 {
		t.Errorf("forwarding a message that isn't there: status %d, want 404", code)
	}
	if code := forward(fileMsg.ID); code != 400 {
		t.Errorf("forwarding to nobody: status %d, want 400", code)
	}
	os.Remove(have)
	resp := post(t, asrv.URL+"/api/forward", map[string]any{"id": fileMsg.ID, "to": []string{c.cfg.ID}})
	if resp.StatusCode != 410 {
		t.Errorf("forwarding a file that is gone: status %d, want 410", resp.StatusCode)
	}
	if resp := post(t, asrv.URL+"/api/delete", map[string]any{"id": got.ID, "scope": "me"}); resp.StatusCode != 204 {
		t.Fatalf("deleting: status %d", resp.StatusCode)
	}
	if code := forward(got.ID, c.cfg.ID); code != 404 {
		t.Errorf("forwarding a message deleted here: status %d, want 404", code)
	}
}
