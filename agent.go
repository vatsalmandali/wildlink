package main

// The update agent.
//
// On Windows it runs as its own process under the SYSTEM account (a scheduled task
// created by the installer), so it can replace the program in C:\Program Files
// without anyone clicking anything. On a Mac it runs inside the app, which owns its
// bundle. Either way it:
//
//   - answers the admin's "what are you running?" question on TCP 47823,
//   - takes a nudge from the admin ("I published something, come and look"),
//   - checks the hosts it knows every 20 minutes anyway, and the landing page
//     every hour, so a computer outside the admin's network is kept current too,
//   - downloads the new build, verifies the admin's signature and checksum,
//   - installs it silently and restarts Wild Link.

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

var agentPort = envInt("WILDLINK_AGENT_PORT", 47823)

type agentState struct {
	Hosts     []string `json:"hosts"` // ip:port of hosts that served a valid signed manifest
	LastCheck int64    `json:"lastCheck"`
	LastError string   `json:"lastError,omitempty"`
}

type Agent struct {
	mu      sync.Mutex
	dir     string
	st      agentState
	status  string // idle, checking, downloading, installing
	target  string // version being installed
	busy    bool
	tried   map[string]time.Time
	webNext time.Time       // when the landing page is looked at next
	hostsFn func() []string // extra hosts, e.g. what the local app heard announced
	app     *App            // set when the agent runs inside the app (Mac)
}

func newAgent(dir string, hostsFn func() []string) *Agent {
	os.MkdirAll(dir, 0o755)
	ag := &Agent{dir: dir, status: "idle", tried: map[string]time.Time{}, hostsFn: hostsFn}
	if b, err := os.ReadFile(filepath.Join(dir, "agent.json")); err == nil {
		json.Unmarshal(b, &ag.st)
	}
	return ag
}

func (ag *Agent) saveLocked() {
	b, _ := json.MarshalIndent(ag.st, "", "  ")
	os.WriteFile(filepath.Join(ag.dir, "agent.json"), b, 0o644)
}

func (ag *Agent) rememberHost(h string) {
	ag.mu.Lock()
	defer ag.mu.Unlock()
	out := []string{h}
	for _, x := range ag.st.Hosts {
		if x != h && len(out) < 6 {
			out = append(out, x)
		}
	}
	ag.st.Hosts = out
	ag.saveLocked()
}

// serve runs the agent's small HTTP API and its periodic checks. It blocks.
func (ag *Agent) serve() error {
	ln, err := net.Listen("tcp", fmt.Sprintf(":%d", agentPort))
	if err != nil {
		return err // another agent already runs: that's fine, it does the job
	}
	go ag.loop()
	mux := http.NewServeMux()
	mux.HandleFunc("/agent/status", ag.handleStatus)
	mux.HandleFunc("/agent/nudge", ag.handleNudge)
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	log.Printf("agent %s listening on :%d", appVersion, agentPort)
	return srv.Serve(ln)
}

func (ag *Agent) loop() {
	time.Sleep(40 * time.Second) // give the network and the app time to come up
	for {
		ag.checkAll()
		time.Sleep(20 * time.Minute)
	}
}

func (ag *Agent) knownHosts() []string {
	ag.mu.Lock()
	hosts := append([]string{}, ag.st.Hosts...)
	ag.mu.Unlock()
	if ag.hostsFn != nil {
		hosts = append(hosts, ag.hostsFn()...)
	}
	seen := map[string]bool{}
	var out []string
	for _, h := range hosts {
		if !seen[h] && validHost(h) {
			seen[h] = true
			out = append(out, h)
		}
	}
	return out
}

// webEvery is how often the landing page is asked for a newer version.
const webEvery = time.Hour

func (ag *Agent) checkAll() {
	for _, h := range ag.knownHosts() {
		if ag.check(h, false) {
			return
		}
	}
	ag.mu.Lock()
	due := !time.Now().Before(ag.webNext)
	if due {
		ag.webNext = time.Now().Add(webEvery)
	}
	ag.mu.Unlock()
	if due {
		ag.check(webSource, false)
	}
}

// check looks at one host and installs its version if it's newer. It returns true
// once an update was installed (the process is usually restarting by then).
func (ag *Agent) check(host string, force bool) bool {
	ag.mu.Lock()
	if ag.busy || (!force && time.Since(ag.tried[host]) < 15*time.Second) {
		ag.mu.Unlock()
		return false
	}
	ag.busy, ag.status, ag.tried[host] = true, "checking", time.Now()
	ag.mu.Unlock()
	defer func() {
		ag.mu.Lock()
		ag.busy, ag.status, ag.target = false, "idle", ""
		ag.mu.Unlock()
	}()

	fail := func(err error) bool {
		log.Printf("update from %s: %v", host, err)
		ag.mu.Lock()
		ag.st.LastCheck, ag.st.LastError = time.Now().Unix(), err.Error()
		ag.saveLocked()
		ag.mu.Unlock()
		return false
	}
	man, err := fetchManifest(host)
	if err != nil {
		if host == webSource { // no internet here, or nothing on the page yet: not a fault to report
			log.Printf("update page: %v", err)
			return false
		}
		return fail(err)
	}
	if host != webSource {
		ag.rememberHost(host)
	}
	ag.mu.Lock()
	ag.st.LastCheck, ag.st.LastError = time.Now().Unix(), ""
	ag.saveLocked()
	ag.mu.Unlock()
	if !newerVersion(man.Version, appVersion) {
		return false
	}
	f, ok := man.Files[platformKey()]
	if !ok {
		return false // nothing published for this kind of computer yet
	}
	if err := updatePreflight(); err != nil {
		return fail(err)
	}
	ag.mu.Lock()
	ag.status, ag.target = "downloading", man.Version
	ag.mu.Unlock()
	ag.notifyAppUpdating(man.Version)
	log.Printf("downloading %s %s from %s", f.Name, man.Version, host)
	staged := stagingPath(ag)
	if err := downloadVerified(host, man, f, staged); err != nil {
		return fail(err)
	}
	ag.mu.Lock()
	ag.status = "installing"
	ag.mu.Unlock()
	log.Printf("installing %s", man.Version)
	if err := applyUpdate(staged, man, ag); err != nil {
		os.Remove(staged)
		return fail(fmt.Errorf("install: %v", err))
	}
	return true
}

type agentStatus struct {
	App        string `json:"app"`
	Version    string `json:"version"`
	OS         string `json:"os"`
	Hostname   string `json:"hostname"`
	Profile    string `json:"profile,omitempty"` // the Wild Link name of whoever is signed in
	AppRunning bool   `json:"appRunning"`
	Status     string `json:"status"`
	Target     string `json:"target,omitempty"`
	LastError  string `json:"lastError,omitempty"`
}

func (ag *Agent) currentStatus() agentStatus {
	host, _ := os.Hostname()
	ag.mu.Lock()
	s := agentStatus{App: appName, Version: appVersion, OS: runtime.GOOS, Hostname: host,
		Status: ag.status, Target: ag.target, LastError: ag.st.LastError}
	ag.mu.Unlock()
	if ag.app != nil {
		ag.app.mu.Lock()
		s.Profile, s.AppRunning = ag.app.cfg.Name, true
		ag.app.mu.Unlock()
	} else if v, name := localAppInfo(); v != "" {
		s.AppRunning, s.Profile = true, name
	}
	return s
}

func (ag *Agent) handleStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(ag.currentStatus())
}

// handleNudge: someone published an update. From the LAN the host is always the
// caller itself (so a nudge can't point us anywhere else); from this computer the
// app may name the host it heard about, or the landing page.
func (ag *Agent) handleNudge(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", 405)
		return
	}
	var req struct {
		Port int    `json:"port"`
		Host string `json:"host"`
	}
	json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req)
	remote, _, _ := net.SplitHostPort(r.RemoteAddr)
	host := ""
	if ip := net.ParseIP(remote); ip != nil && ip.IsLoopback() && req.Host != "" {
		host = req.Host
	} else {
		if req.Port == 0 {
			req.Port = 47821
		}
		host = net.JoinHostPort(remote, fmt.Sprint(req.Port))
	}
	if _, err := updateRoot(host); err != nil {
		http.Error(w, "bad host", 400)
		return
	}
	go ag.check(host, false)
	w.WriteHeader(202)
}

// localAppInfo asks the Wild Link app on this computer (if running) for its version and profile name.
func localAppInfo() (version, name string) {
	c := &http.Client{Timeout: 2 * time.Second}
	resp, err := c.Get(fmt.Sprintf("http://127.0.0.1:%d/api/version", httpPort))
	if err != nil {
		return "", ""
	}
	defer resp.Body.Close()
	var v struct{ App, Version, Name string }
	if json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&v) != nil || v.App != appName {
		return "", ""
	}
	return v.Version, v.Name
}

// localAppHosts asks the local app which update hosts it has heard announcing themselves.
func localAppHosts() []string {
	c := &http.Client{Timeout: 2 * time.Second}
	resp, err := c.Get(fmt.Sprintf("http://127.0.0.1:%d/api/agent/hosts", httpPort))
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	var hosts []string
	json.NewDecoder(io.LimitReader(resp.Body, 16<<10)).Decode(&hosts)
	return hosts
}

// notifyAppUpdated tells the running app that a new program file is in place, so it restarts into it.
func notifyAppUpdated() {
	c := &http.Client{Timeout: 3 * time.Second}
	if resp, err := c.Post(fmt.Sprintf("http://127.0.0.1:%d/api/agent/updated", httpPort), "application/json", nil); err == nil {
		resp.Body.Close()
	}
}

// notifyAppUpdating tells the app (and so its open window) that an update is on its way in.
func (ag *Agent) notifyAppUpdating(version string) {
	if ag.app != nil {
		ag.app.publish(map[string]any{"type": "updating", "version": version})
		return
	}
	c := &http.Client{Timeout: 2 * time.Second}
	u := fmt.Sprintf("http://127.0.0.1:%d/api/agent/updating?v=%s", httpPort, url.QueryEscape(version))
	if resp, err := c.Post(u, "application/json", nil); err == nil {
		resp.Body.Close()
	}
}

// pokeLocalAgent asks this computer's agent to look at a host (used by the app on Windows).
func pokeLocalAgent(host string) {
	b, _ := json.Marshal(map[string]string{"host": host})
	c := &http.Client{Timeout: 2 * time.Second}
	if resp, err := c.Post(fmt.Sprintf("http://127.0.0.1:%d/agent/nudge", agentPort), "application/json", strings.NewReader(string(b))); err == nil {
		resp.Body.Close()
	}
}

// localAgentStatus returns this computer's agent status (nil if no agent is running).
func localAgentStatus() *agentStatus {
	c := &http.Client{Timeout: 2 * time.Second}
	resp, err := c.Get(fmt.Sprintf("http://127.0.0.1:%d/agent/status", agentPort))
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
