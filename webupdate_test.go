package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// page is a stand-in for the landing page: a signed manifest at /update, and each
// version's files redirected to a second server, the way the real page sends them
// to the GitHub release.
type page struct {
	mu       sync.Mutex
	raw, sig []byte
	files    map[string][]byte // "version/name" -> bytes
	srv      *httptest.Server
}

func newPage(t *testing.T) *page {
	p := &page{files: map[string][]byte{}}
	store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		b, ok := p.files[strings.TrimPrefix(r.URL.Path, "/releases/download/v")]
		p.mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Write(b)
	}))
	p.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		raw, sig := p.raw, p.sig
		p.mu.Unlock()
		switch {
		case r.URL.Path == "/update/manifest.json" && raw != nil:
			w.Write(raw)
		case r.URL.Path == "/update/manifest.sig" && raw != nil:
			w.Write(sig)
		case strings.HasPrefix(r.URL.Path, "/update/files/"):
			http.Redirect(w, r, store.URL+"/releases/download/v"+strings.TrimPrefix(r.URL.Path, "/update/files/"), http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	old := webUpdateBase
	webUpdateBase = p.srv.URL
	t.Cleanup(func() { webUpdateBase = old; p.srv.Close(); store.Close() })
	return p
}

// publish puts a version on the page, signed with priv, with a program for this kind of computer.
func (p *page) publish(priv ed25519.PrivateKey, version string, program []byte) {
	sum := sha256.Sum256(program)
	f := ManifestFile{Name: "WildLink-program", Size: int64(len(program)), SHA256: hex.EncodeToString(sum[:])}
	raw, sig := signManifest(priv, Manifest{App: appName, Version: version, Notes: "Faster", Published: time.Now().Unix(),
		Files: map[string]ManifestFile{platformKey(): f}})
	p.mu.Lock()
	p.raw, p.sig = raw, []byte(sig)
	p.files[version+"/"+f.Name] = program
	p.mu.Unlock()
}

// noAgent makes sure a test never talks to a real updater running on this computer.
func noAgent(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	old := agentPort
	agentPort = ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	t.Cleanup(func() { agentPort = old })
}

func TestUpdateComesFromTheLandingPage(t *testing.T) {
	priv := withTestKey(t)
	p := newPage(t)
	program := bytes.Repeat([]byte("the next version "), 40000)
	p.publish(priv, "99.0.0", program)

	man, err := fetchManifest(webSource)
	if err != nil {
		t.Fatal(err)
	}
	if man.Version != "99.0.0" || man.Notes != "Faster" {
		t.Fatalf("manifest %+v", man)
	}
	dest := filepath.Join(t.TempDir(), "program.new")
	if err := downloadVerified(webSource, man, man.Files[platformKey()], dest); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(dest); !bytes.Equal(b, program) {
		t.Fatal("the program that arrived is not the one that was published")
	}
}

func TestLandingPageCannotHandOutAnythingUnsigned(t *testing.T) {
	priv := withTestKey(t)
	p := newPage(t)
	program := bytes.Repeat([]byte("the next version "), 4000)

	// Signed by someone who is not the admin.
	_, stranger, _ := ed25519.GenerateKey(rand.Reader)
	p.publish(stranger, "99.0.0", program)
	if _, err := fetchManifest(webSource); err == nil {
		t.Fatal("a manifest signed with another key was accepted")
	}

	// Properly signed, but the program was swapped afterwards.
	p.publish(priv, "99.0.0", program)
	man, err := fetchManifest(webSource)
	if err != nil {
		t.Fatal(err)
	}
	p.mu.Lock()
	p.files["99.0.0/WildLink-program"] = bytes.Repeat([]byte("something else ...."), 4000)[:len(program)]
	p.mu.Unlock()
	dest := filepath.Join(t.TempDir(), "program.new")
	if err := downloadVerified(webSource, man, man.Files[platformKey()], dest); err == nil {
		t.Fatal("a swapped program was accepted")
	}
	if _, err := os.Stat(dest); err == nil {
		t.Fatal("the swapped program was left on disk")
	}

	// The manifest was changed after signing.
	p.mu.Lock()
	p.raw = bytes.Replace(p.raw, []byte("99.0.0"), []byte("99.0.1"), 1)
	p.mu.Unlock()
	if _, err := fetchManifest(webSource); err == nil {
		t.Fatal("a manifest changed after signing was accepted")
	}

	// Only the built-in page counts, over https; nothing else on the internet does.
	webUpdateBase = "http://example.com"
	if _, err := fetchManifest(webSource); err == nil || !strings.Contains(err.Error(), "https") {
		t.Fatalf("an unencrypted page was not refused: %v", err)
	}
	for _, h := range []string{"8.8.8.8:47821", "example.com:47821", "web:80", ""} {
		if _, err := updateRoot(h); err == nil {
			t.Fatalf("update host %q was accepted", h)
		}
	}
}

func TestCopyThatCannotUpdateItselfSaysSo(t *testing.T) {
	priv := withTestKey(t)
	noAgent(t)
	p := newPage(t)
	p.publish(priv, "99.0.0", []byte("the next version"))
	opened := make(chan string, 1)
	old := showPage
	showPage = func(u string) { opened <- u }
	t.Cleanup(func() { showPage = old })

	a := newTestApp(t, "Asha")
	srv := serve(t, a, nil)
	events := make(chan []byte, 8)
	a.subs[events] = struct{}{}

	a.checkWebUpdate(0)
	var ev struct{ Type, Version, Notes string }
	select {
	case b := <-events:
		json.Unmarshal(b, &ev)
	case <-time.After(3 * time.Second):
		t.Fatal("the window was not told")
	}
	if ev.Type != "update" || ev.Version != "99.0.0" || ev.Notes != "Faster" {
		t.Fatalf("the window was told %+v", ev)
	}
	if a.cfg.UpdateTold != "99.0.0" {
		t.Fatalf("notified about %q", a.cfg.UpdateTold)
	}
	a.checkWebUpdate(0) // the same news again is not news
	select {
	case b := <-events:
		t.Fatalf("told twice: %s", b)
	default:
	}

	// Update: nothing on this computer can install it, so the download page opens.
	resp, err := http.Post(srv.URL+"/api/update", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	var out struct{ State, Version string }
	json.NewDecoder(resp.Body).Decode(&out)
	resp.Body.Close()
	if out.State != "page" || out.Version != "99.0.0" {
		t.Fatalf("update answered %+v", out)
	}
	select {
	case u := <-opened:
		if u != p.srv.URL+"/download" {
			t.Fatalf("opened %q", u)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the download page was not opened")
	}

	// Once this copy is the newest, the notice goes away.
	p.publish(priv, appVersion, []byte("this version"))
	a.checkWebUpdate(0)
	select {
	case b := <-events:
		json.Unmarshal(b, &ev)
	case <-time.After(3 * time.Second):
		t.Fatal("the window was not told the notice is over")
	}
	if ev.Type != "update" || ev.Version != "" {
		t.Fatalf("still says %+v", ev)
	}
	if resp, _ := http.Post(srv.URL+"/api/update", "application/json", strings.NewReader("{}")); resp.StatusCode != 409 {
		t.Fatalf("update with nothing newer answered %d", resp.StatusCode)
	}
}

func TestAgentLooksAtThePageAndDoesNotBlameItForBeingAway(t *testing.T) {
	priv := withTestKey(t)
	noAgent(t)
	p := newPage(t)
	ag := newAgent(t.TempDir(), nil)

	// Nothing published on the page yet: quiet, no error for Settings to show.
	if ag.check(webSource, true) {
		t.Fatal("an update was installed from an empty page")
	}
	if ag.st.LastError != "" {
		t.Fatalf("an empty page was reported as a fault: %q", ag.st.LastError)
	}
	// This version is what the page has: nothing to do, and the page is not remembered as an office host.
	p.publish(priv, appVersion, []byte("this version"))
	if ag.check(webSource, true) {
		t.Fatal("the same version was installed again")
	}
	if ag.st.LastError != "" || len(ag.st.Hosts) != 0 {
		t.Fatalf("after a look at the page: error %q, hosts %v", ag.st.LastError, ag.st.Hosts)
	}
	// The regular round includes the page, then leaves it alone for a while.
	ag.checkAll()
	if left := time.Until(ag.webNext); left < webEvery-time.Minute {
		t.Fatalf("the page is due again in %v", left)
	}
	// From this computer the app may point the updater at the page, and nowhere else on the internet.
	for host, want := range map[string]int{webSource: 202, "8.8.8.8:47821": 400} {
		req := httptest.NewRequest("POST", "/agent/nudge", strings.NewReader(fmt.Sprintf(`{"host":%q}`, host)))
		req.RemoteAddr = "127.0.0.1:50000"
		rec := httptest.NewRecorder()
		ag.handleNudge(rec, req)
		if rec.Code != want {
			t.Fatalf("nudge to %q answered %d, want %d", host, rec.Code, want)
		}
	}
	time.Sleep(200 * time.Millisecond) // let the nudged look finish before the page goes away
}

func TestUnnamedCopyAsksForANameEvenWhenStartedQuietly(t *testing.T) {
	for _, c := range []struct {
		background bool
		name       string
		want       bool
	}{
		{false, "", true}, {false, "Asha", true}, // opened by the person
		{true, "Asha", false},                // sign-in start, already set up: stay in the tray
		{true, "", true}, {true, "  ", true}, // sign-in or remote install, nobody named it yet
	} {
		if got := opensWindowAtStart(c.background, c.name); got != c.want {
			t.Errorf("background=%v name=%q: window %v, want %v", c.background, c.name, got, c.want)
		}
	}
	// and until it has a name, nobody else is told it exists
	if an, ok := newTestApp(t, "").myAnnouncement(); ok {
		t.Fatalf("an unnamed copy announced itself: %+v", an)
	}
	if _, ok := newTestApp(t, "Asha").myAnnouncement(); !ok {
		t.Fatal("a named copy did not announce itself")
	}
}
