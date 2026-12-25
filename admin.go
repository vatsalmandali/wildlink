package main

// The admin computer.
//
// Whoever loads WildLink-Admin.key into Wild Link becomes the office's update host:
//
//   - Publish: pick an update file (or fetch the latest from GitHub). Wild Link signs
//     it and serves it to the office; every computer installs it silently.
//   - Computers: a live list of every machine that's switched on, with the Wild Link
//     version each one runs, found by scanning the network.
//   - Install: an install link anyone can open, and (from a Windows PC) remote install
//     with that PC's admin password.

import (
	"archive/zip"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// githubRepo is where release builds are published (-X main.githubRepo=owner/name).
var githubRepo = "vatsalmandali/wildlink"

type Device struct {
	IP         string   `json:"ip"`
	Hostname   string   `json:"hostname,omitempty"`
	Profile    string   `json:"profile,omitempty"` // Wild Link name of whoever uses it
	OS         string   `json:"os,omitempty"`
	Kind       string   `json:"kind"` // windows, mac, phone, other
	Version    string   `json:"version,omitempty"`
	Agent      bool     `json:"agent"` // the auto-update agent answered
	AppRunning bool     `json:"appRunning"`
	AgentState string   `json:"agentState,omitempty"`
	AgentError string   `json:"agentError,omitempty"`
	Online     bool     `json:"online"`
	LastSeen   int64    `json:"lastSeen"`
	Ports      []int    `json:"ports,omitempty"`
	MAC        string   `json:"mac,omitempty"`
	Hidden     bool     `json:"hidden,omitempty"`
	Self       bool     `json:"self,omitempty"`
	Push       *pushJob `json:"push,omitempty"`
}

type pushJob struct {
	State string `json:"state"` // running, done, failed
	Step  string `json:"step"`
	Error string `json:"error,omitempty"`
	At    int64  `json:"at"`
}

type Admin struct {
	mu       sync.Mutex
	priv     ed25519.PrivateKey
	dir      string // <data>/publish
	dataDir  string
	man      *Manifest
	raw      []byte
	sig      string
	devices  map[string]*Device
	scanning bool
	lastScan time.Time
	busy     string // what a publish is doing right now
	notify   func()
}

func newAdmin(priv ed25519.PrivateKey, dataDir string, notify func()) *Admin {
	ad := &Admin{priv: priv, dataDir: dataDir, dir: filepath.Join(dataDir, "publish"), devices: map[string]*Device{}, notify: notify}
	os.MkdirAll(ad.dir, 0o755)
	if raw, err := os.ReadFile(filepath.Join(ad.dir, "manifest.json")); err == nil {
		if sig, err := os.ReadFile(filepath.Join(ad.dir, "manifest.sig")); err == nil {
			if m, err := verifyManifest(raw, string(sig)); err == nil {
				ad.man, ad.raw, ad.sig = m, raw, strings.TrimSpace(string(sig))
			}
		}
	}
	if b, err := os.ReadFile(filepath.Join(dataDir, "devices.json")); err == nil {
		var list []*Device
		if json.Unmarshal(b, &list) == nil {
			for _, d := range list {
				d.Online, d.Push = false, nil
				ad.devices[d.IP] = d
			}
		}
	}
	return ad
}

func (ad *Admin) publishedVersion() string {
	ad.mu.Lock()
	defer ad.mu.Unlock()
	if ad.man == nil {
		return ""
	}
	return ad.man.Version
}

func (ad *Admin) saveDevicesLocked() {
	list := make([]*Device, 0, len(ad.devices))
	for _, d := range ad.devices {
		c := *d
		c.Push = nil
		list = append(list, &c)
	}
	b, _ := json.MarshalIndent(list, "", " ")
	os.WriteFile(filepath.Join(ad.dataDir, "devices.json"), b, 0o644)
}

// versionDir is where the files of the published version live.
func (ad *Admin) versionDir(v string) string { return filepath.Join(ad.dir, "v"+v) }

func (ad *Admin) filePath(key string) (string, bool) {
	ad.mu.Lock()
	defer ad.mu.Unlock()
	if ad.man == nil {
		return "", false
	}
	f, ok := ad.man.Files[key]
	if !ok {
		return "", false
	}
	return filepath.Join(ad.versionDir(ad.man.Version), f.Name), true
}

// ---------- key ----------

func (a *App) loadAdmin() {
	b, err := os.ReadFile(filepath.Join(a.dataDir, "admin.key"))
	if err != nil {
		return
	}
	priv, err := parseAdminKey(b)
	if err != nil {
		log.Printf("admin key ignored: %v", err)
		return
	}
	a.admin = newAdmin(priv, a.dataDir, a.adminChanged)
}

var adminNotify struct {
	sync.Mutex
	pending bool
}

// adminChanged tells an open admin screen to refresh (at most a few times a second).
func (a *App) adminChanged() {
	adminNotify.Lock()
	if adminNotify.pending {
		adminNotify.Unlock()
		return
	}
	adminNotify.pending = true
	adminNotify.Unlock()
	time.AfterFunc(400*time.Millisecond, func() {
		adminNotify.Lock()
		adminNotify.pending = false
		adminNotify.Unlock()
		a.publish(map[string]any{"type": "admin"})
	})
}

// ---------- API ----------

func (a *App) handleAdminAPI(w http.ResponseWriter, r *http.Request) {
	action := strings.TrimPrefix(r.URL.Path, "/api/admin/")
	if action == "key" {
		a.handleAdminKey(w, r)
		return
	}
	ad := a.admin
	if ad == nil {
		http.Error(w, "This computer isn't the Wild Link admin.", 403)
		return
	}
	switch action {
	case "state":
		json.NewEncoder(w).Encode(a.adminState())
	case "scan":
		go a.adminScan()
		w.WriteHeader(202)
	case "publish":
		a.handlePublishUpload(w, r)
	case "github":
		a.handleGitHub(w, r)
	case "push":
		a.handlePush(w, r)
	case "nudge":
		go a.nudgeAll(true)
		w.WriteHeader(202)
	case "hide":
		var req struct {
			IP     string `json:"ip"`
			Hidden bool   `json:"hidden"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		ad.mu.Lock()
		if d := ad.devices[req.IP]; d != nil {
			d.Hidden = req.Hidden
			ad.saveDevicesLocked()
		}
		ad.mu.Unlock()
		a.adminChanged()
		w.WriteHeader(204)
	case "forget":
		var req struct{ IP string }
		json.NewDecoder(r.Body).Decode(&req)
		ad.mu.Lock()
		delete(ad.devices, req.IP)
		ad.saveDevicesLocked()
		ad.mu.Unlock()
		a.adminChanged()
		w.WriteHeader(204)
	default:
		http.NotFound(w, r)
	}
}

func (a *App) handleAdminKey(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Get("remove") == "1" {
		os.Remove(filepath.Join(a.dataDir, "admin.key"))
		a.mu.Lock()
		a.admin = nil
		a.mu.Unlock()
		a.announce()
		a.publish(a.meEvent())
		w.WriteHeader(204)
		return
	}
	b, _ := io.ReadAll(io.LimitReader(r.Body, 4096))
	priv, err := parseAdminKey(b)
	if err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	if err := os.WriteFile(filepath.Join(a.dataDir, "admin.key"), b, 0o600); err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	a.mu.Lock()
	first := a.admin == nil
	if first {
		a.admin = newAdmin(priv, a.dataDir, a.adminChanged)
	}
	a.mu.Unlock()
	if first {
		go a.adminLoop()
	}
	a.announce()
	a.publish(a.meEvent())
	w.WriteHeader(204)
}

func (a *App) installURLs() []string {
	var private, other []string
	for _, ip := range localIPs() {
		u := fmt.Sprintf("http://%s:%d/get", ip, httpPort)
		if p := net.ParseIP(ip); p != nil && p.IsPrivate() {
			private = append(private, u)
		} else {
			other = append(other, u)
		}
	}
	return append(private, other...)
}

func (a *App) adminState() map[string]any {
	ad := a.admin
	ad.mu.Lock()
	defer ad.mu.Unlock()
	devs := make([]Device, 0, len(ad.devices)+1)
	for _, d := range ad.devices {
		devs = append(devs, *d)
	}
	sort.Slice(devs, func(i, j int) bool {
		if devs[i].Self != devs[j].Self {
			return devs[i].Self
		}
		if devs[i].Online != devs[j].Online {
			return devs[i].Online
		}
		ki, kj := kindRank(devs[i].Kind), kindRank(devs[j].Kind)
		if ki != kj {
			return ki < kj
		}
		return ipLess(devs[i].IP, devs[j].IP)
	})
	var pub any
	if ad.man != nil {
		pub = ad.man
	}
	return map[string]any{
		"published": pub, "devices": devs, "scanning": ad.scanning, "lastScan": ad.lastScan.UnixMilli(),
		"installURLs": a.installURLs(), "canPush": pushAvailable, "busy": ad.busy, "version": appVersion,
		"repo": githubRepo,
	}
}

func kindRank(k string) int {
	switch k {
	case "windows":
		return 0
	case "mac":
		return 1
	case "other":
		return 2
	}
	return 3
}

func ipLess(a, b string) bool {
	pa, pb := net.ParseIP(a).To4(), net.ParseIP(b).To4()
	if pa == nil || pb == nil {
		return a < b
	}
	for i := 0; i < 4; i++ {
		if pa[i] != pb[i] {
			return pa[i] < pb[i]
		}
	}
	return false
}

// ---------- publishing ----------

func (a *App) handlePublishUpload(w http.ResponseWriter, r *http.Request) {
	tmp, err := os.CreateTemp(a.dataDir, "upload-*.zip")
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	defer os.Remove(tmp.Name())
	_, err = bigCopy(tmp, io.LimitReader(r.Body, 1<<30))
	tmp.Close()
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	man, err := a.publishBundle(tmp.Name(), "")
	if err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	json.NewEncoder(w).Encode(man)
}

func zipFind(zr *zip.ReadCloser, name string) *zip.File {
	for _, f := range zr.File {
		if strings.EqualFold(filepath.Base(f.Name), name) && !f.FileInfo().IsDir() {
			return f
		}
	}
	return nil
}

func zipText(f *zip.File) string {
	if f == nil {
		return ""
	}
	rc, err := f.Open()
	if err != nil {
		return ""
	}
	defer rc.Close()
	b, _ := io.ReadAll(io.LimitReader(rc, 4096))
	return strings.TrimSpace(strings.TrimPrefix(string(b), "\ufeff"))
}

func extractTo(f *zip.File, dest string) error {
	rc, err := f.Open()
	if err != nil {
		return err
	}
	defer rc.Close()
	out, err := os.Create(dest)
	if err != nil {
		return err
	}
	if _, err := bigCopy(out, rc); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

func validVersion(v string) bool {
	parts := strings.Split(v, ".")
	if len(parts) < 2 || len(parts) > 4 {
		return false
	}
	for _, p := range parts {
		if p == "" || strings.Trim(p, "0123456789") != "" {
			return false
		}
	}
	return true
}

// publishBundle signs and serves an update bundle: a zip with version.txt,
// WildLink.exe, WildLink-Setup.exe and/or WildLink-mac.zip, and optionally notes.txt.
func (a *App) publishBundle(zipPath, notes string) (*Manifest, error) {
	ad := a.admin
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return nil, errors.New("that isn't a Wild Link update file (it should be a .zip)")
	}
	defer zr.Close()
	version := zipText(zipFind(zr, "version.txt"))
	if !validVersion(version) {
		return nil, errors.New("that isn't a Wild Link update file (version.txt is missing)")
	}
	if cur := ad.publishedVersion(); cur != "" && newerVersion(cur, version) {
		return nil, fmt.Errorf("version %s is already published, which is newer than %s", cur, version)
	}
	if notes == "" {
		notes = zipText(zipFind(zr, "notes.txt"))
	}
	if len(notes) > 300 {
		notes = notes[:300]
	}
	files := map[string]string{"windows": "WildLink.exe", "setup": "WildLink-Setup.exe", "mac": "WildLink-mac.zip", "linux": "WildLink-linux"}
	stage := filepath.Join(ad.dir, "staging")
	os.RemoveAll(stage)
	os.MkdirAll(stage, 0o755)
	defer os.RemoveAll(stage)
	man := Manifest{App: appName, Version: version, Notes: notes, Published: time.Now().Unix(), Files: map[string]ManifestFile{}}
	for key, name := range files {
		f := zipFind(zr, name)
		if f == nil {
			continue
		}
		dest := filepath.Join(stage, name)
		if err := extractTo(f, dest); err != nil {
			return nil, fmt.Errorf("couldn't unpack %s: %v", name, err)
		}
		sum, size, err := fileSHA256(dest)
		if err != nil {
			return nil, err
		}
		man.Files[key] = ManifestFile{Name: name, Size: size, SHA256: sum}
	}
	if len(man.Files) == 0 || (len(man.Files) == 1 && man.Files["setup"].Name != "") {
		return nil, errors.New("the update file has no Windows or Mac program in it")
	}
	raw, sig := signManifest(ad.priv, man)
	final := ad.versionDir(version)
	os.RemoveAll(final)
	if err := os.Rename(stage, final); err != nil {
		return nil, err
	}
	os.WriteFile(filepath.Join(ad.dir, "manifest.json"), raw, 0o644)
	os.WriteFile(filepath.Join(ad.dir, "manifest.sig"), []byte(sig), 0o644)
	ad.mu.Lock()
	ad.man, ad.raw, ad.sig = &man, raw, sig
	ad.mu.Unlock()
	// Only the published version is kept.
	if old, _ := filepath.Glob(filepath.Join(ad.dir, "v*")); len(old) > 0 {
		for _, d := range old {
			if d != final {
				os.RemoveAll(d)
			}
		}
	}
	log.Printf("published %s (%d files)", version, len(man.Files))
	a.announce()
	a.adminChanged()
	go a.nudgeAll(true)
	return &man, nil
}

// handleUpdateFiles serves the signed manifest and its files to the office.
func (a *App) handleUpdateFiles(w http.ResponseWriter, r *http.Request) {
	ad := a.admin
	if ad == nil {
		http.NotFound(w, r)
		return
	}
	ad.mu.Lock()
	man, raw, sig := ad.man, ad.raw, ad.sig
	ad.mu.Unlock()
	if man == nil {
		http.NotFound(w, r)
		return
	}
	switch p := strings.TrimPrefix(r.URL.Path, "/update/"); {
	case p == "manifest.json":
		w.Header().Set("Content-Type", "application/json")
		w.Write(raw)
	case p == "manifest.sig":
		w.Write([]byte(sig))
	case strings.HasPrefix(p, "files/"):
		name := strings.TrimPrefix(p, "files/")
		for _, f := range man.Files {
			if f.Name == name {
				http.ServeFile(w, r, filepath.Join(ad.versionDir(man.Version), name))
				return
			}
		}
		http.NotFound(w, r)
	default:
		http.NotFound(w, r)
	}
}

// ---------- install page ----------

func (a *App) handleGet(w http.ResponseWriter, r *http.Request) {
	ad := a.admin
	var man *Manifest
	if ad != nil {
		ad.mu.Lock()
		man = ad.man
		ad.mu.Unlock()
	}
	send := func(key, name string) {
		if man == nil {
			http.NotFound(w, r)
			return
		}
		p, ok := ad.filePath(key)
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
		http.ServeFile(w, r, p)
	}
	switch strings.TrimSuffix(r.URL.Path, "/") {
	case "/get/windows":
		send("setup", "WildLink-Setup.exe")
		return
	case "/get/mac":
		send("mac", "WildLink-mac.zip")
		return
	case "/get":
	default:
		http.NotFound(w, r)
		return
	}
	page, _ := uiFS.ReadFile("install.html")
	page = stampAssets(page)
	a.mu.Lock()
	host := a.cfg.Name
	a.mu.Unlock()
	version, win, mac := "", false, false
	if man != nil {
		version = man.Version
		_, win = man.Files["setup"]
		_, mac = man.Files["mac"]
	}
	s := strings.NewReplacer("{{VERSION}}", htmlEsc(version), "{{HOST}}", htmlEsc(host),
		"{{WIN}}", fmt.Sprint(win), "{{MAC}}", fmt.Sprint(mac)).Replace(string(page))
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Write([]byte(s))
}

func htmlEsc(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;", "'", "&#39;").Replace(s)
}

// ---------- GitHub ----------

type ghRelease struct {
	Version, Notes, URL string
	Size                int64
}

func latestGitHubRelease() (*ghRelease, error) {
	c := &http.Client{Timeout: 20 * time.Second}
	req, _ := http.NewRequest("GET", "https://api.github.com/repos/"+githubRepo+"/releases/latest", nil)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", appName+"/"+appVersion)
	resp, err := c.Do(req)
	if err != nil {
		return nil, errors.New("couldn't reach GitHub. Is this computer online?")
	}
	defer resp.Body.Close()
	if resp.StatusCode == 404 {
		return nil, errors.New("no release has been published on GitHub yet")
	}
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("GitHub answered %d", resp.StatusCode)
	}
	var rel struct {
		TagName string `json:"tag_name"`
		Body    string `json:"body"`
		Name    string `json:"name"`
		Assets  []struct {
			Name string `json:"name"`
			URL  string `json:"browser_download_url"`
			Size int64  `json:"size"`
		} `json:"assets"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(&rel); err != nil {
		return nil, err
	}
	out := &ghRelease{Version: strings.TrimPrefix(rel.TagName, "v")}
	notes := strings.TrimSpace(rel.Body)
	if i := strings.IndexAny(notes, "\r\n"); i > 0 {
		notes = notes[:i]
	}
	out.Notes = strings.TrimLeft(notes, "#* ")
	// GitHub's own "Full Changelog: <link>" line is not a note for people: leave it
	// empty, and the note written into the update file (notes.txt) is used instead.
	if strings.Contains(out.Notes, "://") || strings.HasPrefix(strings.ToLower(out.Notes), "full changelog") {
		out.Notes = ""
	}
	for _, as := range rel.Assets {
		if strings.HasSuffix(strings.ToLower(as.Name), "-update.zip") {
			out.URL, out.Size = as.URL, as.Size
		}
	}
	if out.URL == "" {
		return nil, fmt.Errorf("GitHub release %s has no update file attached", rel.TagName)
	}
	return out, nil
}

// handleGitHub: GET checks the latest release; POST downloads and publishes it.
func (a *App) handleGitHub(w http.ResponseWriter, r *http.Request) {
	rel, err := latestGitHubRelease()
	if err != nil {
		http.Error(w, err.Error(), 502)
		return
	}
	cur := a.admin.publishedVersion()
	if r.Method != http.MethodPost {
		json.NewEncoder(w).Encode(map[string]any{"version": rel.Version, "notes": rel.Notes, "size": rel.Size,
			"newer": cur == "" || newerVersion(rel.Version, cur)})
		return
	}
	ad := a.admin
	ad.mu.Lock()
	ad.busy = "Downloading " + rel.Version + " from GitHub…"
	ad.mu.Unlock()
	a.adminChanged()
	defer func() {
		ad.mu.Lock()
		ad.busy = ""
		ad.mu.Unlock()
		a.adminChanged()
	}()
	c := &http.Client{Timeout: 20 * time.Minute}
	resp, err := c.Get(rel.URL)
	if err != nil {
		http.Error(w, "download failed: "+err.Error(), 502)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		http.Error(w, fmt.Sprintf("download failed: GitHub answered %d", resp.StatusCode), 502)
		return
	}
	tmp, err := os.CreateTemp(a.dataDir, "github-*.zip")
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	defer os.Remove(tmp.Name())
	_, err = bigCopy(tmp, io.LimitReader(resp.Body, 1<<30))
	tmp.Close()
	if err != nil {
		http.Error(w, "download failed: "+err.Error(), 502)
		return
	}
	man, err := a.publishBundle(tmp.Name(), rel.Notes)
	if err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	json.NewEncoder(w).Encode(man)
}

// ---------- computers ----------

// adminLoop keeps the computer list fresh and the office up to date.
func (a *App) adminLoop() {
	time.Sleep(3 * time.Second)
	a.adminScan()
	tick := 0
	for {
		time.Sleep(time.Minute)
		tick++
		a.mu.Lock()
		ad := a.admin
		a.mu.Unlock()
		if ad == nil {
			return
		}
		if tick%30 == 0 { // a full scan every half hour; known computers are asked every minute
			a.adminScan()
		} else {
			a.refreshDevices()
		}
		a.nudgeAll(false)
	}
}

func remoteAgentStatus(ip string, timeout time.Duration) *agentStatus {
	c := &http.Client{Timeout: timeout}
	resp, err := c.Get(fmt.Sprintf("http://%s:%d/agent/status", ip, agentPort))
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	var s agentStatus
	if json.NewDecoder(io.LimitReader(resp.Body, 16<<10)).Decode(&s) != nil || s.App != appName {
		return nil
	}
	return &s
}

// mergePeersLocked copies what colleagues' apps announce into the device list.
func mergePeersLocked(ad *Admin, peers []Peer, now int64) {
	for _, p := range peers {
		if !p.Online || p.IP == "" {
			continue
		}
		d := ad.devices[p.IP]
		if d == nil {
			d = &Device{IP: p.IP, Kind: guessKind(nil, p.OS)}
			ad.devices[p.IP] = d
		}
		d.Profile, d.Online, d.LastSeen = p.Name, true, now
		if p.OS != "" {
			d.OS, d.Kind = p.OS, guessKind(nil, p.OS)
		}
		if p.Version != "" && (d.Version == "" || !d.Agent) {
			d.Version = p.Version
		}
		d.AppRunning = true
	}
}

// localInfo gathers what the device list needs from this computer, before any admin lock is taken.
type localInfo struct {
	peers []Peer
	agent *agentStatus
	name  string
}

func (a *App) gatherLocal() localInfo {
	li := localInfo{peers: a.peerList()}
	if a.agent != nil {
		s := a.agent.currentStatus()
		li.agent = &s
	} else {
		li.agent = localAgentStatus()
	}
	a.mu.Lock()
	li.name = a.cfg.Name
	a.mu.Unlock()
	return li
}

func applyAgent(d *Device, st *agentStatus) {
	if st == nil {
		d.Agent = false
		return
	}
	d.Agent, d.Version, d.OS, d.AppRunning = true, st.Version, st.OS, st.AppRunning
	d.Kind = guessKind(nil, st.OS)
	d.AgentState, d.AgentError = st.Status, st.LastError
	if st.Hostname != "" {
		d.Hostname = st.Hostname
	}
	if st.Profile != "" {
		d.Profile = st.Profile
	}
}

func selfDeviceLocked(ad *Admin, li localInfo, now int64) {
	ip := ""
	if ips := localIPs(); len(ips) > 0 {
		ip = ips[0]
	}
	for k, d := range ad.devices { // our address may have changed
		if d.Self && k != ip {
			delete(ad.devices, k)
		}
	}
	host, _ := os.Hostname()
	d := &Device{IP: ip, Hostname: host, Profile: li.name, OS: platformOS(), Kind: guessKind(nil, platformOS()),
		Version: appVersion, Online: true, LastSeen: now, Self: true, AppRunning: true}
	if st := li.agent; st != nil {
		d.Agent, d.AgentState, d.AgentError, d.Version = true, st.Status, st.LastError, st.Version
	}
	if old := ad.devices[ip]; old != nil {
		d.Push = old.Push
	}
	ad.devices[ip] = d
}

func platformOS() string {
	switch platformKey() {
	case "mac":
		return "darwin"
	}
	return platformKey()
}

// adminScan runs a full network scan.
func (a *App) adminScan() {
	ad := a.admin
	if ad == nil {
		return
	}
	ad.mu.Lock()
	if ad.scanning {
		ad.mu.Unlock()
		return
	}
	ad.scanning = true
	ad.mu.Unlock()
	a.adminChanged()

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	found := scanNetwork(ctx)
	cancel()
	statuses := map[string]*agentStatus{}
	var smu sync.Mutex
	var wg sync.WaitGroup
	for ip, h := range found {
		if !containsInt(h.Ports, agentPort) {
			continue
		}
		wg.Add(1)
		go func(ip string) {
			defer wg.Done()
			if st := remoteAgentStatus(ip, 2*time.Second); st != nil {
				smu.Lock()
				statuses[ip] = st
				smu.Unlock()
			}
		}(ip)
	}
	wg.Wait()

	li := a.gatherLocal()
	now := time.Now().UnixMilli()
	ad.mu.Lock()
	for _, d := range ad.devices {
		if !d.Self {
			d.Online = false
		}
	}
	for ip, h := range found {
		d := ad.devices[ip]
		if d == nil {
			d = &Device{IP: ip}
			ad.devices[ip] = d
		}
		d.Online, d.LastSeen, d.Ports = true, now, h.Ports
		if h.MAC != "" {
			d.MAC = h.MAC
		}
		if h.Name != "" {
			d.Hostname = strings.TrimSuffix(h.Name, ".local")
		}
		st := statuses[ip]
		applyAgent(d, st)
		if st == nil {
			d.Kind = guessKind(h, d.OS)
			if !containsInt(h.Ports, httpPort) {
				d.Version, d.AppRunning = "", false
			}
		}
	}
	mergePeersLocked(ad, li.peers, now)
	selfDeviceLocked(ad, li, now)
	// Forget machines that haven't been seen for a month.
	for ip, d := range ad.devices {
		if !d.Online && now-d.LastSeen > 30*24*3600*1000 {
			delete(ad.devices, ip)
		}
	}
	ad.scanning, ad.lastScan = false, time.Now()
	ad.saveDevicesLocked()
	ad.mu.Unlock()
	a.adminChanged()
}

// refreshDevices re-asks the agents we know about (cheap, every minute).
func (a *App) refreshDevices() {
	ad := a.admin
	ad.mu.Lock()
	var ips []string
	for ip, d := range ad.devices {
		if !d.Self && (d.Agent || d.Online) {
			ips = append(ips, ip)
		}
	}
	ad.mu.Unlock()
	statuses := map[string]*agentStatus{}
	var smu sync.Mutex
	var wg sync.WaitGroup
	for _, ip := range ips {
		wg.Add(1)
		go func(ip string) {
			defer wg.Done()
			st := remoteAgentStatus(ip, 2*time.Second)
			smu.Lock()
			statuses[ip] = st
			smu.Unlock()
		}(ip)
	}
	wg.Wait()
	li := a.gatherLocal()
	now := time.Now().UnixMilli()
	ad.mu.Lock()
	for ip, st := range statuses {
		d := ad.devices[ip]
		if d == nil {
			continue
		}
		if st != nil {
			applyAgent(d, st)
			d.Online, d.LastSeen = true, now
		} else if d.Agent {
			d.Online = false // the agent always answers while the computer is on
		}
	}
	mergePeersLocked(ad, li.peers, now)
	selfDeviceLocked(ad, li, now)
	ad.saveDevicesLocked()
	ad.mu.Unlock()
	a.adminChanged()
}

// nudgeAll tells every computer with an older Wild Link to fetch the published one.
func (a *App) nudgeAll(all bool) {
	ad := a.admin
	if ad == nil {
		return
	}
	pub := ad.publishedVersion()
	if pub == "" {
		return
	}
	ad.mu.Lock()
	var ips []string
	for ip, d := range ad.devices {
		if !d.Online {
			continue
		}
		if d.Self || all || d.Version == "" || newerVersion(pub, d.Version) {
			if d.Self {
				ip = "127.0.0.1"
			}
			ips = append(ips, ip)
		}
	}
	ad.mu.Unlock()
	if a.agent != nil { // our own in-app agent
		go a.agent.check(fmt.Sprintf("127.0.0.1:%d", httpPort), false)
	}
	body := fmt.Sprintf(`{"port":%d}`, httpPort)
	c := &http.Client{Timeout: 3 * time.Second}
	var wg sync.WaitGroup
	for _, ip := range ips {
		wg.Add(1)
		go func(ip string) {
			defer wg.Done()
			b := body
			if ip == "127.0.0.1" {
				b = fmt.Sprintf(`{"host":"127.0.0.1:%d"}`, httpPort)
			}
			if resp, err := c.Post(fmt.Sprintf("http://%s:%d/agent/nudge", ip, agentPort), "application/json", strings.NewReader(b)); err == nil {
				resp.Body.Close()
			}
		}(ip)
	}
	wg.Wait()
}

func containsInt(list []int, v int) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// ---------- remote install ----------

func (a *App) handlePush(w http.ResponseWriter, r *http.Request) {
	var req struct {
		IP       string `json:"ip"`
		User     string `json:"user"`
		Password string `json:"password"`
	}
	json.NewDecoder(io.LimitReader(r.Body, 8192)).Decode(&req)
	if !pushAvailable {
		http.Error(w, "Remote install works from a Windows PC. Use the install link instead.", 501)
		return
	}
	ad := a.admin
	setup, ok := ad.filePath("setup")
	if !ok {
		http.Error(w, "Publish an update first: remote install sends the published installer.", 409)
		return
	}
	if net.ParseIP(req.IP) == nil || strings.TrimSpace(req.User) == "" {
		http.Error(w, "Enter the username and password of an administrator on that PC.", 400)
		return
	}
	ad.mu.Lock()
	d := ad.devices[req.IP]
	if d == nil {
		d = &Device{IP: req.IP, Kind: "windows", Online: true}
		ad.devices[req.IP] = d
	}
	if d.Push != nil && d.Push.State == "running" {
		ad.mu.Unlock()
		http.Error(w, "Already installing on that PC.", 409)
		return
	}
	job := &pushJob{State: "running", Step: "Starting", At: time.Now().UnixMilli()}
	d.Push = job
	host := d.Hostname
	ad.mu.Unlock()
	a.adminChanged()
	go func() {
		err := pushInstall(req.IP, host, strings.TrimSpace(req.User), req.Password, setup, func(s string) {
			ad.mu.Lock()
			job.Step = s
			ad.mu.Unlock()
			a.adminChanged()
		})
		ad.mu.Lock()
		if err != nil {
			job.State, job.Error = "failed", err.Error()
		} else {
			job.State, job.Step = "done", "Installed"
		}
		ad.mu.Unlock()
		log.Printf("remote install on %s: %v", req.IP, err)
		a.refreshDevices()
	}()
	w.WriteHeader(202)
}
