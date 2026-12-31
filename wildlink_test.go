package main

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"
)

// ---------- helpers ----------

// A sender nobody has announced is assumed to listen on the usual Wild Link port. On
// a computer that has Wild Link installed that is the real app, and a test's reply to
// such a sender would land there and add the test's made-up person to the real list of
// chats. The tests get a port nothing listens on instead.
func TestMain(m *testing.M) {
	httpPort = 9
	os.Exit(m.Run())
}

func newTestApp(t *testing.T, name string) *App {
	t.Helper()
	dir := t.TempDir()
	a := &App{peers: map[string]*Peer{}, seen: map[string]bool{}, subs: map[chan []byte]struct{}{},
		rx: map[string]*rxState{}, cancels: map[string]context.CancelFunc{}, refs: map[string]string{}, pokes: map[string]time.Time{},
		outQ: map[string][]Message{}, outBusy: map[string]bool{}, outNext: map[string]time.Time{}, outFail: map[string]int{}, outGen: map[string]int{}}
	a.dataDir, a.dlDir = dir, filepath.Join(dir, "files")
	os.MkdirAll(filepath.Join(a.dlDir, "Sent"), 0o755)
	a.cfg = Config{ID: randID(), Name: name}
	return a
}

func serve(t *testing.T, a *App, wrap func(http.Handler) http.Handler) *httptest.Server {
	var h http.Handler = a.routes()
	if wrap != nil {
		h = wrap(h)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv
}

func portOf(srv *httptest.Server) int {
	_, p, _ := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	var n int
	fmt.Sscan(p, &n)
	return n
}

func link(a, b *App, bsrv *httptest.Server, version string) {
	a.peers[b.cfg.ID] = &Peer{ID: b.cfg.ID, Name: b.cfg.Name, IP: "127.0.0.1", Port: portOf(bsrv), Online: true, Version: version, LastSeen: time.Now()}
}

func randomFile(t *testing.T, dir string, size int) (string, [32]byte) {
	t.Helper()
	b := make([]byte, size)
	rand.Read(b)
	p := filepath.Join(dir, "big video.mp4")
	os.WriteFile(p, b, 0o644)
	return p, sha256.Sum256(b)
}

// waitFile waits until app has stored a file message and returns its path.
func waitFile(t *testing.T, a *App, timeout time.Duration) string {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		a.mu.Lock()
		for _, m := range a.history {
			if m.File != "" && m.SavedAs != "" {
				a.mu.Unlock()
				p, _ := a.resolveLocal(m.SavedAs)
				return p
			}
		}
		a.mu.Unlock()
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("%s never received the file", a.cfg.Name)
	return ""
}

func sumFile(t *testing.T, p string) [32]byte {
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return sha256.Sum256(b)
}

func post(t *testing.T, url string, body any) *http.Response {
	t.Helper()
	b, _ := json.Marshal(body)
	resp, err := http.Post(url, "application/json", bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

// ---------- transfers ----------

func TestChunkedTransferFromPath(t *testing.T) {
	a, b := newTestApp(t, "Asha"), newTestApp(t, "Bilal")
	asrv, bsrv := serve(t, a, nil), serve(t, b, nil)
	link(a, b, bsrv, appVersion)
	p, want := randomFile(t, t.TempDir(), 37*1024*1024+123) // not a multiple of the piece size
	resp := post(t, asrv.URL+"/api/sendpaths", map[string]any{"to": b.cfg.ID, "paths": []string{p}})
	if resp.StatusCode != 202 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	got := waitFile(t, b, 30*time.Second)
	if sumFile(t, got) != want {
		t.Fatal("received file differs")
	}
	if strings.HasPrefix(filepath.Base(got), ".") || filepath.Base(got) != "big video.mp4" {
		t.Errorf("unexpected name %q", got)
	}
	// The sender keeps a reference to the original instead of a copy.
	time.Sleep(100 * time.Millisecond)
	a.mu.Lock()
	var sent Message
	for _, m := range a.history {
		sent = m
	}
	a.mu.Unlock()
	if !strings.HasPrefix(sent.SavedAs, "@ref:") {
		t.Fatalf("sender SavedAs = %q", sent.SavedAs)
	}
	if lp, ok := a.resolveLocal(sent.SavedAs); !ok || lp != p {
		t.Fatalf("ref resolves to %q", lp)
	}
	if ents, _ := os.ReadDir(filepath.Join(a.dlDir, "Sent")); len(ents) != 0 {
		t.Errorf("a copy was made in Sent")
	}
	if ents, _ := os.ReadDir(b.dlDir); len(ents) != 2 { // the file + Sent folder, no leftovers
		var names []string
		for _, e := range ents {
			names = append(names, e.Name())
		}
		t.Errorf("leftovers in receiver folder: %v", names)
	}
}

func TestChunkedTransferSurvivesDropsAndRestart(t *testing.T) {
	a, b := newTestApp(t, "Asha"), newTestApp(t, "Bilal")
	asrv := serve(t, a, nil)
	var n int32
	bsrv := serve(t, b, func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, "/peer/x/chunk") {
				k := atomic.AddInt32(&n, 1)
				switch {
				case k%5 == 0: // drop the connection halfway through a piece
					io.CopyN(io.Discard, r.Body, 1<<20)
					hj, _ := w.(http.Hijacker)
					c, _, _ := hj.Hijack()
					c.Close()
					return
				case k%7 == 0:
					http.Error(w, "busy", 503)
					return
				case k == 6: // the receiver "restarts": it forgets the transfer in memory
					b.mu.Lock()
					for id, st := range b.rx {
						st.mu.Lock()
						st.saveMapLocked()
						st.f.Close()
						st.mu.Unlock()
						delete(b.rx, id)
					}
					b.mu.Unlock()
				}
			}
			h.ServeHTTP(w, r)
		})
	})
	link(a, b, bsrv, appVersion)
	p, want := randomFile(t, t.TempDir(), 29*1024*1024)
	post(t, asrv.URL+"/api/sendpaths", map[string]any{"to": b.cfg.ID, "paths": []string{p}})
	got := waitFile(t, b, 60*time.Second)
	if sumFile(t, got) != want {
		t.Fatal("received file differs after drops and a restart")
	}
}

func TestStreamingUploadSendsWhileCopying(t *testing.T) {
	a, b := newTestApp(t, "Asha"), newTestApp(t, "Bilal")
	asrv, bsrv := serve(t, a, nil), serve(t, b, nil)
	link(a, b, bsrv, appVersion)
	data := make([]byte, 21*1024*1024)
	rand.Read(data)
	pr, pw := io.Pipe()
	go func() { // a slow drag-and-drop upload
		for off := 0; off < len(data); off += 1 << 20 {
			end := off + 1<<20
			if end > len(data) {
				end = len(data)
			}
			pw.Write(data[off:end])
			time.Sleep(15 * time.Millisecond)
		}
		pw.Close()
	}()
	req, _ := http.NewRequest("POST", fmt.Sprintf("%s/api/sendfile?to=%s&name=clip.mov&size=%d", asrv.URL, b.cfg.ID, len(data)), pr)
	req.ContentLength = int64(len(data))
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != 204 {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("upload: %v %d %s", err, resp.StatusCode, body)
	}
	got := waitFile(t, b, 10*time.Second)
	if sumFile(t, got) != sha256.Sum256(data) {
		t.Fatal("streamed file differs")
	}
	if sent, err := os.ReadFile(filepath.Join(a.dlDir, "Sent", "clip.mov")); err != nil || !bytes.Equal(sent, data) {
		t.Fatal("sender's copy in Sent is wrong")
	}
}

func TestLegacyPeerGetsSingleStream(t *testing.T) {
	a, b := newTestApp(t, "Asha"), newTestApp(t, "Old PC")
	asrv := serve(t, a, nil)
	var chunked int32
	bsrv := serve(t, b, func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, "/peer/x/") {
				atomic.AddInt32(&chunked, 1)
			}
			h.ServeHTTP(w, r)
		})
	})
	link(a, b, bsrv, "2.1.0")
	p, want := randomFile(t, t.TempDir(), 9*1024*1024)
	post(t, asrv.URL+"/api/sendpaths", map[string]any{"to": b.cfg.ID, "paths": []string{p}})
	got := waitFile(t, b, 20*time.Second)
	if sumFile(t, got) != want {
		t.Fatal("legacy transfer differs")
	}
	if atomic.LoadInt32(&chunked) != 0 {
		t.Error("a 2.x peer was sent the chunked protocol")
	}
}

func TestCancelStopsTransfer(t *testing.T) {
	a, b := newTestApp(t, "Asha"), newTestApp(t, "Bilal")
	asrv := serve(t, a, nil)
	bsrv := serve(t, b, func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, "/peer/x/chunk") {
				time.Sleep(300 * time.Millisecond)
			}
			h.ServeHTTP(w, r)
		})
	})
	link(a, b, bsrv, appVersion)
	p, _ := randomFile(t, t.TempDir(), 64*1024*1024)
	post(t, asrv.URL+"/api/sendpaths", map[string]any{"to": b.cfg.ID, "paths": []string{p}})
	var id string
	for i := 0; i < 100 && id == ""; i++ {
		time.Sleep(20 * time.Millisecond)
		a.mu.Lock()
		for k := range a.cancels {
			id = k
		}
		a.mu.Unlock()
	}
	if id == "" {
		t.Fatal("transfer never started")
	}
	if resp := post(t, asrv.URL+"/api/transfer/cancel", map[string]string{"id": id}); resp.StatusCode != 204 {
		t.Fatalf("cancel status %d", resp.StatusCode)
	}
	time.Sleep(time.Second)
	a.mu.Lock()
	if len(a.history) != 0 || len(a.cancels) != 0 {
		a.mu.Unlock()
		t.Fatalf("cancelled transfer still stored: %d msgs, %d active", len(a.history), len(a.cancels))
	}
	a.mu.Unlock()
	// The recipient is told, so it stops waiting and keeps nothing.
	b.mu.Lock()
	waiting := len(b.rx)
	b.mu.Unlock()
	if waiting != 0 {
		t.Fatalf("recipient still waiting for %d cancelled transfer(s)", waiting)
	}
	left, _ := filepath.Glob(filepath.Join(b.dlDir, ".wildlink-part-*"))
	if len(left) != 0 {
		t.Fatalf("recipient kept pieces of a cancelled transfer: %v", left)
	}
}

// Names have to be savable on both Windows and macOS, whichever one sent them.
func TestCleanNameWorksOnBothSystems(t *testing.T) {
	for in, want := range map[string]string{
		`shot 12: "final"?.mov`: `shot 12_ _final__.mov`,
		"aux.mov":               "_aux.mov",
		"COM7.tar.gz":           "_COM7.tar.gz",
		"lpt9":                  "_lpt9",
		"command.txt":           "command.txt",
		"notes. ":               "notes",
		"..hidden":              "hidden",
		"a/b\\c.txt":            "a_b_c.txt",
	} {
		if got := cleanName(in); got != want {
			t.Errorf("cleanName(%q) = %q, want %q", in, got, want)
		}
	}
	long := strings.Repeat("ફાઇલ", 30) + ".mp4" // 120 Gujarati letters, 360 bytes
	got := cleanName(long)
	if !utf8.ValidString(got) || len(got) > 150 || !strings.HasSuffix(got, ".mp4") {
		t.Errorf("long name cut badly: valid=%v len=%d %q", utf8.ValidString(got), len(got), got)
	}
}

// ---------- update notes ----------

func TestNoteVersion(t *testing.T) {
	cases := []struct {
		name, prev string
		want       bool
	}{
		{"", "", false},             // first install: no profile yet, nothing to announce
		{"Asha", "", true},          // came from a build before 4.0, which never recorded its version
		{"Asha", "3.0.0", true},     // a normal update
		{"Asha", appVersion, false}, // same version started again
		{"Asha", "99.0.0", false},   // an older build put back by hand
	}
	for _, c := range cases {
		a := newTestApp(t, c.name)
		a.cfg.LastVersion = c.prev
		if got := a.noteVersion(); got != c.want || a.cfg.WhatsNew != c.want {
			t.Errorf("name=%q prev=%q: updated=%v whatsNew=%v, want %v", c.name, c.prev, got, a.cfg.WhatsNew, c.want)
		}
		if a.cfg.LastVersion != appVersion {
			t.Errorf("name=%q prev=%q: LastVersion=%q", c.name, c.prev, a.cfg.LastVersion)
		}
		if a.noteVersion() {
			t.Errorf("name=%q prev=%q: announced the same update twice", c.name, c.prev)
		}
	}
	// The note starts after the version the person came from, so they are told only what
	// is new to them. A note that was never read keeps its older starting point.
	for _, c := range []struct {
		prev, pendingFrom string
		pending           bool
		want              string
	}{
		{"4.1.9", "", false, "4.1.9"},     // read everything up to 4.1.9
		{"4.1.9", "4.1.5", true, "4.1.5"}, // never read the note from the 4.1.5 -> 4.1.9 update
		{"", "", false, ""},               // from before 4.0: everything is new
	} {
		a := newTestApp(t, "Asha")
		a.cfg.LastVersion, a.cfg.WhatsNew, a.cfg.NewsFrom = c.prev, c.pending, c.pendingFrom
		if a.noteVersion(); !a.cfg.WhatsNew || a.cfg.NewsFrom != c.want {
			t.Errorf("prev=%q unread note from %q: whatsNew=%v newsFrom=%q, want %q", c.prev, c.pendingFrom, a.cfg.WhatsNew, a.cfg.NewsFrom, c.want)
		}
	}
	// Reading the note clears it, and it stays cleared across a restart.
	a := newTestApp(t, "Asha")
	a.cfg.LastVersion = "4.1.9"
	a.noteVersion()
	srv := serve(t, a, nil)
	if resp := post(t, srv.URL+"/api/whatsnew", nil); resp.StatusCode != 204 {
		t.Fatalf("whatsnew status %d", resp.StatusCode)
	}
	b := &App{dataDir: a.dataDir}
	b.loadConfig()
	if b.cfg.WhatsNew || b.cfg.NewsFrom != "" || b.cfg.LastVersion != appVersion {
		t.Fatalf("after reading: whatsNew=%v lastVersion=%q", b.cfg.WhatsNew, b.cfg.LastVersion)
	}
}

// ---------- signed updates ----------

func withTestKey(t *testing.T) ed25519.PrivateKey {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	old := updatePublicKey
	updatePublicKey = base64.StdEncoding.EncodeToString(pub)
	t.Cleanup(func() { updatePublicKey = old })
	return priv
}

func keyFile(priv ed25519.PrivateKey) []byte {
	return []byte(adminKeyHeader + "\n" + base64.StdEncoding.EncodeToString(priv.Seed()) + "\n")
}

func TestManifestSignature(t *testing.T) {
	priv := withTestKey(t)
	if _, err := parseAdminKey(keyFile(priv)); err != nil {
		t.Fatal(err)
	}
	_, other, _ := ed25519.GenerateKey(rand.Reader)
	if _, err := parseAdminKey(keyFile(other)); err == nil {
		t.Fatal("a key from another build was accepted")
	}
	raw, sig := signManifest(priv, Manifest{App: appName, Version: "9.0.0", Files: map[string]ManifestFile{}})
	if _, err := verifyManifest(raw, sig); err != nil {
		t.Fatal(err)
	}
	bad := bytes.Replace(raw, []byte("9.0.0"), []byte("9.0.1"), 1)
	if _, err := verifyManifest(bad, sig); err == nil {
		t.Fatal("tampered manifest accepted")
	}
	_, sig2 := signManifest(other, Manifest{App: appName, Version: "9.0.0", Files: map[string]ManifestFile{}})
	if _, err := verifyManifest(raw, sig2); err == nil {
		t.Fatal("manifest signed with a different key accepted")
	}
}

func makeBundle(t *testing.T, version string, files map[string][]byte) string {
	p := filepath.Join(t.TempDir(), "WildLink-"+version+"-update.zip")
	f, _ := os.Create(p)
	zw := zip.NewWriter(f)
	w, _ := zw.Create("version.txt")
	w.Write([]byte(version + "\n"))
	for name, b := range files {
		w, _ := zw.Create("WildLink-" + version + "/" + name)
		w.Write(b)
	}
	zw.Close()
	f.Close()
	return p
}

func TestPublishServeAndVerify(t *testing.T) {
	priv := withTestKey(t)
	admin := newTestApp(t, "Vatsal")
	admin.admin = newAdmin(priv, admin.dataDir, func() {})
	srv := serve(t, admin, nil)
	exe := bytes.Repeat([]byte("new program "), 50000)
	setup := []byte("installer bytes")
	bundle := makeBundle(t, "9.1.0", map[string][]byte{"WildLink.exe": exe, "WildLink-Setup.exe": setup})
	man, err := admin.publishBundle(bundle, "Faster transfers")
	if err != nil {
		t.Fatal(err)
	}
	if man.Version != "9.1.0" || len(man.Files) != 2 {
		t.Fatalf("manifest %+v", man)
	}
	host := fmt.Sprintf("127.0.0.1:%d", portOf(srv))
	got, err := fetchManifest(host)
	if err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "WildLink.new.exe")
	if err := downloadVerified(host, got, got.Files["windows"], dest); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(dest); !bytes.Equal(b, exe) {
		t.Fatal("downloaded program differs")
	}
	// A file that doesn't match the signed checksum is rejected.
	f := got.Files["windows"]
	f.SHA256 = strings.Repeat("0", 64)
	if err := downloadVerified(host, got, f, dest); err == nil {
		t.Fatal("checksum mismatch accepted")
	}
	// Older versions can't be published over newer ones.
	if _, err := admin.publishBundle(makeBundle(t, "9.0.0", map[string][]byte{"WildLink.exe": exe}), ""); err == nil {
		t.Fatal("downgrade publish accepted")
	}
	// The install page offers Windows but not Mac.
	resp, _ := http.Get(srv.URL + "/get")
	page, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(page), "WIN=true, MAC=false") {
		t.Errorf("install page flags wrong")
	}
	resp, _ = http.Get(srv.URL + "/get/windows")
	if b, _ := io.ReadAll(resp.Body); !bytes.Equal(b, setup) {
		t.Errorf("install download wrong")
	}
	// The local UI API is not reachable from the network.
	if !validHost("192.168.1.20:47821") || validHost("8.8.8.8:80") || validHost("example.com:80") {
		t.Error("validHost wrong")
	}
}

func TestAgentNudgeOnlyTrustsCaller(t *testing.T) {
	ag := newAgent(t.TempDir(), nil)
	srv := httptest.NewServer(http.HandlerFunc(ag.handleNudge))
	defer srv.Close()
	// From loopback an explicit host is accepted; a public one never is.
	resp := post(t, srv.URL, map[string]any{"host": "8.8.8.8:80"})
	if resp.StatusCode != 400 {
		t.Errorf("public host accepted: %d", resp.StatusCode)
	}
	resp = post(t, srv.URL, map[string]any{"host": "192.168.1.9:47821"})
	if resp.StatusCode != 202 {
		t.Errorf("local host refused: %d", resp.StatusCode)
	}
}

func TestVersions(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{{"3.0.0", "2.1.0", true}, {"2.10.0", "2.9.9", true}, {"3.0", "3.0.0", false}, {"3.0.1", "3.0.0", true}, {"2.1.0", "3.0.0", false}}
	for _, c := range cases {
		if got := newerVersion(c.a, c.b); got != c.want {
			t.Errorf("newer(%s,%s)=%v", c.a, c.b, got)
		}
	}
	if !supportsChunks(Peer{Version: "3.0.0"}) || supportsChunks(Peer{Version: "2.1.0"}) || supportsChunks(Peer{}) {
		t.Error("supportsChunks wrong")
	}
}

// ---------- parsers ----------

func TestParseARP(t *testing.T) {
	win := `
Interface: 192.168.1.2 --- 0x7
  Internet Address      Physical Address      Type
  192.168.1.1           34-60-f9-12-34-56     dynamic
  192.168.1.14          a4-83-e7-00-11-22     dynamic
  192.168.1.255         ff-ff-ff-ff-ff-ff     static
  224.0.0.22            01-00-5e-00-00-16     static
`
	mac := `? (192.168.1.1) at 34:60:f9:12:34:56 on en0 ifscope [ethernet]
? (192.168.1.30) at (incomplete) on en0 ifscope [ethernet]
? (192.168.1.40) at 0:1c:42:a:b:c on en0 ifscope [ethernet]`
	linux := `IP address       HW type     Flags       HW address            Mask     Device
192.168.1.1      0x1         0x2         34:60:f9:12:34:56     *        eth0`
	w := parseARP(win)
	if len(w) != 2 || w["192.168.1.14"] != "a4:83:e7:00:11:22" {
		t.Errorf("windows: %v", w)
	}
	if m := parseARP(mac); len(m) != 2 || m["192.168.1.40"] == "" {
		t.Errorf("mac: %v", m)
	}
	if l := parseARP(linux); len(l) != 1 {
		t.Errorf("linux: %v", l)
	}
}

func TestParseNetbios(t *testing.T) {
	q := netbiosQuery()
	if len(q) != 50 || q[12] != 32 || string(q[13:15]) != "CK" {
		t.Fatalf("query %x", q)
	}
	resp := append([]byte{}, q[:2]...)
	resp = append(resp, 0x84, 0, 0, 0, 0, 1, 0, 0, 0, 0)
	resp = append(resp, q[12:46]...)
	resp = append(resp, 0, 0x21, 0, 1, 0, 0, 0, 0, 0, 0x41, 2)
	entry := func(name string, suffix byte, flags uint16) []byte {
		b := []byte(fmt.Sprintf("%-15s", name))
		return append(b, suffix, byte(flags>>8), byte(flags))
	}
	resp = append(resp, entry("WORKGROUP", 0, 0x8400)...)
	resp = append(resp, entry("DESIGN-PC-04", 0, 0x0400)...)
	if got := parseNetbios(resp); got != "DESIGN-PC-04" {
		t.Errorf("got %q", got)
	}
}

func TestParsePTR(t *testing.T) {
	q := dnsQuery(reverseName("192.168.1.14"), 12)
	resp := append([]byte{}, q...)
	resp[2], resp[3], resp[7] = 0x84, 0, 1
	name := []byte{}
	for _, l := range []string{"Vatsals-MacBook-Pro", "local"} {
		name = append(name, byte(len(l)))
		name = append(name, l...)
	}
	name = append(name, 0)
	resp = append(resp, 0xC0, 12, 0, 12, 0, 1, 0, 0, 0, 10, 0, byte(len(name)))
	resp = append(resp, name...)
	if got := parsePTR(resp); got != "Vatsals-MacBook-Pro.local" {
		t.Errorf("got %q", got)
	}
	if reverseName("10.1.2.3") != "3.2.1.10.in-addr.arpa" {
		t.Error("reverse name")
	}
}

func TestGuessKind(t *testing.T) {
	cases := map[string]*scanHost{
		"windows": {Ports: []int{135, 445}},
		"mac":     {Ports: []int{22}, Name: "Vatsals-MacBook-Pro.local", MDNS: true},
		"phone":   {Ports: []int{62078}},
		"other":   {Ports: []int{80, 443}},
	}
	for want, h := range cases {
		if got := guessKind(h, ""); got != want {
			t.Errorf("%v -> %s, want %s", h, got, want)
		}
	}
	if guessKind(nil, "darwin") != "mac" {
		t.Error("agent OS ignored")
	}
}

func TestTaskXMLIsWellFormed(t *testing.T) {
	for _, x := range []string{agentTaskXML(`C:\Program Files\WildLink\WildLink.exe`), launchTaskXML(`C:\Program Files\WildLink\WildLink.exe`)} {
		var v struct {
			XMLName xml.Name
			Actions struct {
				Exec struct{ Command, Arguments string }
			}
		}
		// encoding/xml doesn't understand the UTF-16 declaration, so check the body.
		if err := xml.Unmarshal([]byte(strings.Replace(x, `encoding="UTF-16"`, "", 1)), &v); err != nil {
			t.Fatal(err)
		}
		if v.XMLName.Local != "Task" || !strings.HasSuffix(v.Actions.Exec.Command, "WildLink.exe") {
			t.Errorf("bad task: %+v", v)
		}
	}
	b := utf16File("<a/>\n")
	if b[0] != 0xFF || b[1] != 0xFE || b[2] != '<' || b[3] != 0 || !bytes.HasSuffix(b, []byte{'\r', 0, '\n', 0}) {
		t.Errorf("utf16 encoding wrong: %x", b)
	}
}

func TestResolveLocalStaysInFolder(t *testing.T) {
	a := newTestApp(t, "x")
	for _, bad := range []string{"../config.json", "Sent/../../x", ""} {
		if _, ok := a.resolveLocal(bad); ok {
			t.Errorf("%q escaped the files folder", bad)
		}
	}
	if _, ok := a.resolveLocal("@ref:unknown"); ok {
		t.Error("unknown ref resolved")
	}
}

// The app window's icon is the page's favicon, which Edge and Chrome keep by address:
// the links must carry a suffix, and it must follow the picture.
func TestPageStampsIconLinks(t *testing.T) {
	page := string(stampAssets([]byte(`<link rel="icon" href="/icon.png"><img src="/w.png"><a href="/icon.pngx">`)))
	for _, link := range []string{"/icon.png", "/w.png"} {
		i := strings.Index(page, `"`+link+`?v=`)
		if i < 0 {
			t.Fatalf("%s has no suffix in %s", link, page)
		}
		if strings.Contains(page, `"`+link+`"`) {
			t.Fatalf("%s is still linked without a suffix", link)
		}
	}
	if !strings.Contains(page, `"/icon.pngx"`) {
		t.Fatal("a link that only starts like the icon was changed")
	}
	raw, _ := uiFS.ReadFile("ui.html")
	if n := strings.Count(string(stampAssets(raw)), `"/icon.png?v=`); n < 1 {
		t.Fatal("the real page has no stamped favicon link")
	}
	if strings.Contains(string(stampAssets(raw)), `"/icon.png"`) || strings.Contains(string(stampAssets(raw)), `"/w.png"`) {
		t.Fatal("the real page still has an icon link without a suffix")
	}
}
