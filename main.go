// Wild Link — serverless office messenger for computers on the same network.
//
// Peers find each other with UDP broadcast; messages and files go peer-to-peer over
// HTTP. The UI is a local web page shown in an app window (Edge on Windows, a native
// WebKit window on the Mac). One computer can hold the admin key: it publishes signed
// updates that every other computer installs silently, and can install Wild Link on
// computers that don't have it yet.
package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

//go:embed ui.html install.html icon_192.png w_240.png wildlink.ico stickers emoji/list.json
var uiFS embed.FS

// appVersion can be set at build time with -ldflags "-X main.appVersion=3.0.1".
var appVersion = "4.1.12"

// defaultGiphyKey can be baked in at build time, for a build that can't use the
// landing page's GIF search (see gifs.go):
//
//	go build -ldflags "-X main.defaultGiphyKey=YOUR_KEY"
var defaultGiphyKey = ""

// hasTray is set when a notification-area icon is available (Windows).
var hasTray = false

const appName = "WildLink"

// Ports can be overridden with env vars (useful for testing several copies on one machine).
var (
	httpPort      = envInt("WILDLINK_HTTP_PORT", 47821)
	discoveryPort = envInt("WILDLINK_UDP_PORT", 47822)
	// announceTo lists the UDP ports announcements go to; normally just the one.
	announceTo = envInts("WILDLINK_UDP_TARGETS", []int{envInt("WILDLINK_UDP_TARGET", 47822)})
)

const (
	announceEvery = 3 * time.Second
	offlineAfter  = 11 * time.Second
	maxHistory    = 2000
)

type Config struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Status      string   `json:"status,omitempty"`     // a short line under the name, e.g. "3D team · in a meeting"
	AvatarHash  string   `json:"avatarHash,omitempty"` // changes whenever the profile photo changes
	ManualIPs   []string `json:"manualIPs"`
	StartupSet  bool     `json:"startupSet"`
	NoAutostart bool     `json:"noAutostart,omitempty"`
	GiphyKey    string   `json:"giphyKey,omitempty"`
	LastVersion string   `json:"lastVersion,omitempty"` // the version that last ran here
	WhatsNew    bool     `json:"whatsNew,omitempty"`    // an update arrived and its note hasn't been read yet
	NewsFrom    string   `json:"newsFrom,omitempty"`    // the version that note starts after: only what came later is new here
	UpdateTold  string   `json:"updateTold,omitempty"`  // the newer version this person was last notified about
}

type Peer struct {
	ID       string    `json:"id"`
	Name     string    `json:"name"`
	IP       string    `json:"ip"`
	Port     int       `json:"port"`
	Online   bool      `json:"online"`
	Version  string    `json:"version,omitempty"`
	Status   string    `json:"status,omitempty"`
	Avatar   string    `json:"av,omitempty"`
	Host     string    `json:"host,omitempty"` // the version this peer publishes, if it is the admin
	OS       string    `json:"os,omitempty"`
	LastSeen time.Time `json:"-"`
}

type Message struct {
	ID       string     `json:"id"`
	From     string     `json:"from"`
	FromName string     `json:"fromName"`
	To       string     `json:"to"` // "all" or a peer ID
	Text     string     `json:"text,omitempty"`
	File     string     `json:"file,omitempty"`    // original file name
	Sticker  string     `json:"sticker,omitempty"` // built-in sticker ID, or "custom" for a sticker image
	Kind     string     `json:"kind,omitempty"`    // "" for a normal message, "delete" for a deletion notice, "react" for a reaction
	Ref      string     `json:"ref,omitempty"`     // the message a deletion or reaction refers to
	Deleted  bool       `json:"deleted,omitempty"` // shown as "This message was deleted"
	Reacts   []Reaction `json:"reacts,omitempty"`  // people's emoji on this message (react.go); never taken from another computer's copy
	FileSize int64      `json:"fileSize,omitempty"`
	SavedAs  string     `json:"savedAs,omitempty"` // where the file is on this computer (see resolveLocal)
	Pending  bool       `json:"pending,omitempty"` // ours, waiting for its person to come online (only ever set for the window)
	Failed   bool       `json:"failed,omitempty"`  // ours, and it could never be delivered
	Seen     int64      `json:"seen,omitempty"`    // ours, to one person: when they looked at it (seen.go); never taken from another computer
	Fwd      bool       `json:"fwd,omitempty"`     // passed on from another chat (forward.go)
	TS       int64      `json:"ts"`
}

type announcement struct {
	App     string `json:"app"`
	ID      string `json:"id"`
	Name    string `json:"name"`
	Port    int    `json:"port"`
	Version string `json:"version,omitempty"`
	Status  string `json:"st,omitempty"`
	Avatar  string `json:"av,omitempty"`
	Host    string `json:"host,omitempty"`
	OS      string `json:"os,omitempty"`
}

type App struct {
	mu         sync.Mutex
	cfg        Config
	peers      map[string]*Peer
	history    []Message
	seen       map[string]bool
	subs       map[chan []byte]struct{}
	dataDir    string
	dlDir      string
	udp        *net.UDPConn
	background bool
	focusedAt  time.Time // last time the chat window reported itself focused
	uiOpen     bool
	rx         map[string]*rxState           // incoming transfers (chunked protocol)
	cancels    map[string]context.CancelFunc // outgoing transfers that can be cancelled
	refs       map[string]string             // message ID -> original path of a file sent without a copy
	pokes      map[string]time.Time          // update hosts recently passed to the agent
	outQ       map[string][]Message          // peer ID -> messages waiting for that person (see outbox.go)
	outBusy    map[string]bool               // a delivery to this person is running
	outNext    map[string]time.Time          // when to try this person again after a failure
	outFail    map[string]int                // failed tries in a row
	outGen     map[string]int                // goes up each time this person comes online
	orphans    map[string][]Message          // reactions that arrived before their message did (react.go)
	unread     map[string]string             // message ID -> its conversation, for messages not looked at yet (seen.go)
	admin      *Admin                        // set when this computer holds the admin key
	agent      *Agent                        // the in-app update agent (Mac)
	avail      *availUpdate                  // a newer version this copy couldn't install by itself (webupdate.go)
}

var (
	dialer    = &net.Dialer{Timeout: 4 * time.Second}
	quickHTTP = &http.Client{Timeout: 6 * time.Second}
	uiURL     = fmt.Sprintf("http://127.0.0.1:%d/", httpPort)
)

// opensWindowAtStart says whether Wild Link shows its window when it starts. A copy
// nobody has named yet does even when it was started quietly (at sign-in, or after an
// install from the admin's computer): it asks for the person's name, and stays
// invisible to everyone else until it has one.
func opensWindowAtStart(background bool, name string) bool {
	return !background || strings.TrimSpace(name) == ""
}

func main() {
	args := os.Args[1:]
	has := func(flag string) bool {
		for _, a := range args {
			if a == flag {
				return true
			}
		}
		return false
	}
	switch {
	case has("--agent"):
		runAgentProcess()
		return
	case has("--install-tasks"):
		if err := installTasks(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	case has("--uninstall-tasks"):
		uninstallTasks()
		return
	case has("--version"):
		fmt.Println(appVersion)
		return
	}
	background := has("--background")

	ln, err := net.Listen("tcp", fmt.Sprintf(":%d", httpPort))
	if err != nil {
		// Something is already on our port. If it's this version of Wild Link or a
		// newer one, just show its window. If it's older, ask it to quit and take over.
		if v := runningVersion(); v != "" && !newerVersion(appVersion, v) {
			if !background {
				openWindow()
			}
			return
		}
		quick := &http.Client{Timeout: 2 * time.Second}
		if r, e := quick.Post(fmt.Sprintf("http://127.0.0.1:%d/api/quit", httpPort), "application/json", nil); e == nil {
			r.Body.Close()
		}
		for i := 0; i < 24 && err != nil; i++ {
			time.Sleep(250 * time.Millisecond)
			ln, err = net.Listen("tcp", fmt.Sprintf(":%d", httpPort))
		}
		if err != nil {
			if !background {
				showError(fmt.Sprintf("Wild Link can't start because port %d is in use by another program.\n\nClose the old Wild Link from Task Manager and try again.", httpPort))
			}
			return
		}
	}
	cleanupLegacy()

	a := &App{
		peers:      map[string]*Peer{},
		seen:       map[string]bool{},
		subs:       map[chan []byte]struct{}{},
		rx:         map[string]*rxState{},
		cancels:    map[string]context.CancelFunc{},
		refs:       map[string]string{},
		pokes:      map[string]time.Time{},
		outQ:       map[string][]Message{},
		outBusy:    map[string]bool{},
		outNext:    map[string]time.Time{},
		outFail:    map[string]int{},
		outGen:     map[string]int{},
		background: background,
	}
	a.setupDirs()
	a.migrateOldData()
	a.loadConfig()
	if has("--logon") && a.cfg.NoAutostart {
		return // started at sign-in, but this person switched that off
	}
	updated := a.noteVersion()
	a.loadHistory()
	a.loadUnread()
	a.loadPeers()
	a.loadOutbox()
	a.loadRefs()
	a.loadAdmin()

	a.udp, err = net.ListenUDP("udp4", &net.UDPAddr{Port: discoveryPort})
	if err != nil {
		log.Printf("discovery listen failed: %v", err)
	} else {
		go a.discoveryListener()
	}
	go a.announceLoop()
	go a.expiryLoop()
	go a.outboxLoop()
	go a.sweepParts()
	go a.rxSweeper()
	if runtime.GOOS == "darwin" || os.Getenv("WILDLINK_EMBED_AGENT") == "1" {
		a.agent = newAgent(filepath.Join(a.dataDir, "agent"), a.updateHosts)
		a.agent.app = a
		go func() {
			if err := a.agent.serve(); err != nil {
				log.Printf("agent: %v", err)
			}
		}()
	}
	if a.admin != nil {
		go a.adminLoop()
	}
	go a.webUpdateLoop()
	startTray(a)
	if updated {
		// Tell whoever is at this computer that it updated itself; the window shows the details.
		go func() {
			time.Sleep(3 * time.Second)
			notifyOS("Wild Link updated", "You now have version "+appVersion+". Open Wild Link to see what's new.")
		}()
	}

	mux := a.routes()

	if opensWindowAtStart(background, a.cfg.Name) {
		go func() { time.Sleep(300 * time.Millisecond); openWindow() }()
	}
	log.Printf("Wild Link %s listening on :%d", appVersion, httpPort)
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 20 * time.Second}
	log.Fatal(srv.Serve(ln))
}

// routes wires up the local UI API (loopback only) and the peer API (LAN).
func (a *App) routes() *http.ServeMux {
	mux := http.NewServeMux()
	// Local UI (loopback only)
	mux.HandleFunc("/", localOnly(a.handleUI))
	mux.HandleFunc("/icon.png", localOnly(serveAsset("icon_192.png")))
	mux.HandleFunc("/w.png", serveAsset("w_240.png")) // also used by the install page
	mux.HandleFunc("/files/", localOnly(a.handleFiles))
	mux.HandleFunc("/avatar/", localOnly(a.handleAvatarLocal))
	mux.HandleFunc("/api/events", localOnly(a.handleEvents))
	mux.HandleFunc("/api/version", localOnly(a.handleVersion))
	mux.HandleFunc("/api/send", localOnly(a.handleSend))
	mux.HandleFunc("/api/sendsticker", localOnly(a.handleSendSticker))
	mux.HandleFunc("/api/sendurl", localOnly(a.handleSendURL))
	mux.HandleFunc("/api/gifs", localOnly(a.handleGifs))
	mux.HandleFunc("/api/sendfile", localOnly(a.handleSendFile))
	mux.HandleFunc("/api/sendpaths", localOnly(a.handleSendPaths))
	mux.HandleFunc("/api/pickfiles", localOnly(a.handlePickFiles))
	mux.HandleFunc("/api/transfer/cancel", localOnly(a.handleCancel))
	mux.HandleFunc("/api/collection", localOnly(a.handleCollection))
	mux.HandleFunc("/api/collection/add", localOnly(a.handleCollectionAdd))
	mux.HandleFunc("/api/collection/save", localOnly(a.handleCollectionSave))
	mux.HandleFunc("/api/collection/remove", localOnly(a.handleCollectionRemove))
	mux.HandleFunc("/api/collection/send", localOnly(a.handleCollectionSend))
	mux.HandleFunc("/collection/", localOnly(a.handleCollectionFile))
	mux.HandleFunc("/api/settings", localOnly(a.handleSettings))
	mux.HandleFunc("/api/profile", localOnly(a.handleProfile))
	mux.HandleFunc("/api/avatar", localOnly(a.handleAvatarSet))
	mux.HandleFunc("/api/delete", localOnly(a.handleDelete))
	mux.HandleFunc("/api/forward", localOnly(a.handleForward))
	mux.HandleFunc("/api/clear", localOnly(a.handleClear))
	mux.HandleFunc("/api/react", localOnly(a.handleReact))
	mux.HandleFunc("/emoji.json", localOnly(handleEmojiList))
	mux.HandleFunc("/emoji.ttf", localOnly(handleEmojiFont))
	mux.HandleFunc("/api/focus", localOnly(a.handleFocus))
	mux.HandleFunc("/api/read", localOnly(a.handleRead))
	mux.HandleFunc("/api/check", localOnly(a.handleCheck))
	mux.HandleFunc("/api/addpeer", localOnly(a.handleAddPeer))
	mux.HandleFunc("/api/open", localOnly(a.handleOpen))
	mux.HandleFunc("/api/startup", localOnly(a.handleStartup))
	mux.HandleFunc("/api/quit", localOnly(a.handleQuit))
	mux.HandleFunc("/api/updates", localOnly(a.handleUpdatesInfo))
	mux.HandleFunc("/api/update", localOnly(a.handleUpdateNow))
	mux.HandleFunc("/api/agent/hosts", localOnly(a.handleAgentHosts))
	mux.HandleFunc("/api/agent/updated", localOnly(a.handleAgentUpdated))
	mux.HandleFunc("/api/agent/updating", localOnly(a.handleAgentUpdating))
	mux.HandleFunc("/api/whatsnew", localOnly(a.handleWhatsNew))
	mux.HandleFunc("/api/admin/", localOnly(a.handleAdminAPI))
	stickerFS, _ := fs.Sub(uiFS, "stickers")
	mux.Handle("/stickers/", localOnlyH(http.StripPrefix("/stickers/", http.FileServer(http.FS(stickerFS)))))
	// Peer-to-peer (reachable from the LAN)
	mux.HandleFunc("/peer/msg", a.handlePeerMsg)
	mux.HandleFunc("/peer/file", a.handlePeerFile)
	mux.HandleFunc("/peer/file/offset", a.handlePeerFileOffset)
	mux.HandleFunc("/peer/x/begin", a.handleXBegin)
	mux.HandleFunc("/peer/x/chunk", a.handleXChunk)
	mux.HandleFunc("/peer/x/end", a.handleXEnd)
	mux.HandleFunc("/peer/x/abort", a.handleXAbort)
	mux.HandleFunc("/peer/avatar", a.handlePeerAvatar)
	// Admin computer only: signed updates and the install page
	mux.HandleFunc("/update/", a.handleUpdateFiles)
	mux.HandleFunc("/get", a.handleGet)
	mux.HandleFunc("/get/", a.handleGet)
	return mux
}

// ---------- setup & persistence ----------

func (a *App) setupDirs() {
	base, err := os.UserConfigDir()
	if err != nil {
		base = "."
	}
	a.dataDir = filepath.Join(base, appName)
	if d := os.Getenv("WILDLINK_DATA"); d != "" {
		a.dataDir = d
	}
	os.MkdirAll(a.dataDir, 0o755)
	home, _ := os.UserHomeDir()
	a.dlDir = filepath.Join(home, "Downloads", "WildLink Files")
	if d := os.Getenv("WILDLINK_DATA"); d != "" {
		a.dlDir = filepath.Join(d, "files")
	}
	os.MkdirAll(filepath.Join(a.dlDir, "Sent"), 0o755)
	go showFinishedFiles(a.dlDir, filepath.Join(a.dlDir, "Sent"), filepath.Join(a.dlDir, "Stickers"))
	logPath := filepath.Join(a.dataDir, "wildlink.log")
	if st, err := os.Stat(logPath); err == nil && st.Size() > 4<<20 {
		os.Rename(logPath, logPath+".1")
	}
	if f, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); err == nil {
		log.SetOutput(f)
	}
}

func (a *App) loadConfig() {
	b, err := os.ReadFile(filepath.Join(a.dataDir, "config.json"))
	if err == nil {
		json.Unmarshal(b, &a.cfg)
	}
	if a.cfg.ID == "" {
		a.cfg.ID = randID()
		a.saveConfigLocked()
	}
	// The Windows installer registers a sign-in task; older builds used a Run key.
	// Keep only one of them so Wild Link doesn't start twice.
	if isInstalled() && launchTaskExists() {
		setStartup(false)
		a.cfg.StartupSet = true
		a.saveConfigLocked()
		return
	}
	// First run of an installed copy: start at sign-in by default (can be turned off).
	if !a.cfg.StartupSet && isInstalled() {
		setStartup(true)
		a.cfg.StartupSet = true
		a.saveConfigLocked()
	}
}

// noteVersion records which version is running and reports whether this start follows
// an update. A first install (no profile yet) isn't an update, and neither is a
// reinstall of the same or an older build.
func (a *App) noteVersion() bool {
	prev := a.cfg.LastVersion
	if prev == appVersion {
		return false
	}
	a.cfg.LastVersion = appVersion
	// Builds before 4.0 never wrote LastVersion, so a named profile with none is one of those.
	updated := a.cfg.Name != "" && (prev == "" || newerVersion(appVersion, prev))
	if updated {
		// The note covers everything since the version this person last read about. If
		// an earlier note is still unread, it keeps its older starting point.
		if !a.cfg.WhatsNew {
			a.cfg.NewsFrom = prev
		}
		a.cfg.WhatsNew = true
	}
	a.saveConfigLocked()
	return updated
}

// handleWhatsNew: the person has read the note about this version.
func (a *App) handleWhatsNew(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	if a.cfg.WhatsNew {
		a.cfg.WhatsNew, a.cfg.NewsFrom = false, ""
		a.saveConfigLocked()
	}
	a.mu.Unlock()
	w.WriteHeader(204)
}

// handleAgentUpdating: the agent has started downloading a new version. The open
// window says so, so the restart a moment later isn't a surprise.
func (a *App) handleAgentUpdating(w http.ResponseWriter, r *http.Request) {
	v := r.URL.Query().Get("v")
	if len(v) > 20 {
		v = v[:20]
	}
	a.publish(map[string]any{"type": "updating", "version": v})
	w.WriteHeader(204)
}

// store records a message once, persists it and pushes it to the UI.
func (a *App) store(m Message) bool {
	a.mu.Lock()
	if a.seen[m.ID] {
		a.mu.Unlock()
		return false
	}
	a.seen[m.ID] = true
	theirs := m.From != a.cfg.ID
	if theirs {
		m.Seen = 0
	}
	a.history = append(a.history, m)
	if len(a.history) > maxHistory {
		a.history = a.history[len(a.history)-maxHistory:]
	}
	if theirs {
		a.noteUnreadLocked(m)
	}
	shown := m
	shown.Pending = a.isWaitingLocked(m)
	a.mu.Unlock()
	a.appendHistory(m)
	a.publish(map[string]any{"type": "msg", "msg": shown})
	if theirs {
		a.publishUnread() // the window answers at once if it has this chat open and in front
	}
	a.adoptOrphans(m)

	if m.From != a.cfg.ID && !a.chatFocused() {
		go notifyOS(notificationFor(m))
	}
	return true
}

// ---------- discovery ----------

func (a *App) myAnnouncement() (announcement, bool) {
	a.mu.Lock()
	ad := a.admin
	if a.cfg.Name == "" { // stay invisible until a name is set
		a.mu.Unlock()
		return announcement{}, false
	}
	an := announcement{App: appName, ID: a.cfg.ID, Name: a.cfg.Name, Port: httpPort, Version: appVersion,
		Status: a.cfg.Status, Avatar: a.cfg.AvatarHash, OS: runtime.GOOS}
	a.mu.Unlock()
	if ad != nil { // read outside a.mu: the admin lock is always taken first
		an.Host = ad.publishedVersion()
	}
	return an, true
}

func (a *App) announce() {
	if a.udp == nil {
		return
	}
	an, ok := a.myAnnouncement()
	if !ok {
		return
	}
	payload, _ := json.Marshal(an)
	a.mu.Lock()
	unicast := append([]string{}, a.cfg.ManualIPs...)
	for _, p := range a.peers {
		if p.Online && p.IP != "" {
			unicast = append(unicast, p.IP)
		}
	}
	a.mu.Unlock()

	for _, port := range announceTo {
		for _, ip := range broadcastTargets() {
			a.udp.WriteToUDP(payload, &net.UDPAddr{IP: ip, Port: port})
		}
		// Unicast too, so peers on other subnets (added by IP) keep hearing us.
		for _, s := range unicast {
			if ip := net.ParseIP(s); ip != nil {
				a.udp.WriteToUDP(payload, &net.UDPAddr{IP: ip, Port: port})
			}
		}
	}
}

func (a *App) announceLoop() {
	for {
		a.announce()
		time.Sleep(announceEvery)
	}
}

func (a *App) discoveryListener() {
	buf := make([]byte, 4096)
	for {
		n, src, err := a.udp.ReadFromUDP(buf)
		if err != nil {
			continue
		}
		var an announcement
		if json.Unmarshal(buf[:n], &an) != nil || an.App != appName || an.ID == "" {
			continue
		}
		a.mu.Lock()
		self := an.ID == a.cfg.ID
		a.mu.Unlock()
		if !self {
			a.touchPeer(an.ID, an.Name, src.IP.String(), an.Port, &an)
		}
	}
}

// touchPeer records that a peer is alive. an carries the full announcement when we
// heard one; it is nil when we only know the peer from a message it sent.
func (a *App) touchPeer(id, name, ip string, port int, an *announcement) {
	a.mu.Lock()
	p, ok := a.peers[id]
	changed := false
	if !ok {
		p = &Peer{ID: id}
		a.peers[id] = p
		changed = true
	}
	cameOnline, renamed := !p.Online, p.Name != name
	// An IP change alone isn't pushed to the UI: a PC on both Wi-Fi and LAN
	// is heard on two addresses and would otherwise flicker every few seconds.
	if p.Name != name || !p.Online {
		changed = true
	}
	p.Name, p.IP, p.Port, p.Online, p.LastSeen = name, ip, port, true, time.Now()
	var hostNewer bool
	if an != nil {
		if p.Version != an.Version || p.Status != an.Status || p.Avatar != an.Avatar || p.Host != an.Host || p.OS != an.OS {
			changed = true
		}
		p.Version, p.Status, p.Avatar, p.Host, p.OS = an.Version, an.Status, an.Avatar, an.Host, an.OS
		hostNewer = an.Host != "" && newerVersion(an.Host, appVersion)
	}
	if renamed {
		a.savePeersLocked()
	}
	a.mu.Unlock()
	if changed {
		a.publishPeers()
	}
	if cameOnline {
		a.wake(id) // deliver what was waiting for them
	}
	if hostNewer {
		a.pokeUpdate(net.JoinHostPort(ip, fmt.Sprint(port)))
	}
}

// pokeUpdate passes an update host to the agent (at most every two minutes per host).
func (a *App) pokeUpdate(host string) {
	a.mu.Lock()
	if time.Since(a.pokes[host]) < 2*time.Minute {
		a.mu.Unlock()
		return
	}
	a.pokes[host] = time.Now()
	ag := a.agent
	a.mu.Unlock()
	if ag != nil {
		go ag.check(host, false)
	} else {
		go pokeLocalAgent(host)
	}
}

// updateHosts lists the computers announcing signed updates (for the agent).
func (a *App) updateHosts() []string {
	var out []string
	if a.admin != nil && a.admin.publishedVersion() != "" {
		out = append(out, fmt.Sprintf("127.0.0.1:%d", httpPort))
	}
	for _, p := range a.peerList() {
		if p.Online && p.Host != "" && p.IP != "" {
			out = append(out, net.JoinHostPort(p.IP, fmt.Sprint(p.Port)))
		}
	}
	return out
}

func (a *App) handleAgentHosts(w http.ResponseWriter, r *http.Request) {
	hosts := a.updateHosts()
	if hosts == nil {
		hosts = []string{}
	}
	json.NewEncoder(w).Encode(hosts)
}

// handleAgentUpdated: the agent put a new program file in place. Start it; it asks
// this older copy to quit and takes over. The open window reconnects by itself.
func (a *App) handleAgentUpdated(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(204)
	go func() {
		time.Sleep(1500 * time.Millisecond)
		if err := relaunchApp(false); err != nil {
			log.Printf("relaunch after update: %v", err)
		}
	}()
}

// handleUpdatesInfo tells Settings how this computer gets its updates.
func (a *App) handleUpdatesInfo(w http.ResponseWriter, r *http.Request) {
	var st *agentStatus
	if a.agent != nil {
		s := a.agent.currentStatus()
		st = &s
	} else {
		st = localAgentStatus()
	}
	from := ""
	for _, p := range a.peerList() {
		if p.Host != "" {
			from = p.Name
			break
		}
	}
	json.NewEncoder(w).Encode(map[string]any{"agent": st, "from": from, "version": appVersion})
}

// ---------- UI events (SSE) ----------

func (a *App) publishPeers() { a.publish(map[string]any{"type": "peers", "peers": a.peerList()}) }

func (a *App) windowOpen() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.subs) > 0
}

func (a *App) meEvent() map[string]any {
	startup := a.autostartEnabled()
	a.mu.Lock()
	defer a.mu.Unlock()
	ev := map[string]any{
		"type": "me", "id": a.cfg.ID, "name": a.cfg.Name, "status": a.cfg.Status, "av": a.cfg.AvatarHash,
		"ips": localIPs(), "os": runtime.GOOS, "startup": startup, "downloads": a.dlDir, "version": appVersion,
		"tray": hasTray, "installed": isInstalled(), "admin": a.admin != nil,
		"canPick": nativePickerAvailable, "whatsNew": a.cfg.WhatsNew, "newsFrom": a.cfg.NewsFrom,
	}
	return ev
}

func (a *App) handleEvents(w http.ResponseWriter, r *http.Request) {
	fl, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", 500)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	ch := make(chan []byte, 512)

	send := func(b []byte) { fmt.Fprintf(w, "data: %s\n\n", b); fl.Flush() }
	mb, _ := json.Marshal(a.meEvent())
	send(mb)
	if ev := a.availEvent(); ev["version"] != "" {
		ub, _ := json.Marshal(ev)
		send(ub)
	}
	pb, _ := json.Marshal(map[string]any{"type": "peers", "peers": a.peerList()})
	send(pb)
	a.mu.Lock()
	msgs := a.history
	if waiting := a.waitingLocked(); len(waiting) > 0 {
		msgs = append([]Message(nil), a.history...)
		for i := range msgs {
			msgs[i].Pending = waiting[msgs[i].ID]
		}
	}
	hb, _ := json.Marshal(map[string]any{"type": "history", "msgs": msgs, "unread": a.unreadCountsLocked()})
	a.subs[ch] = struct{}{}
	a.mu.Unlock()
	send(hb)

	defer func() { a.mu.Lock(); delete(a.subs, ch); a.mu.Unlock() }()
	tick := time.NewTicker(20 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case b := <-ch:
			send(b)
		case <-tick.C:
			fmt.Fprint(w, ": ping\n\n")
			fl.Flush()
		}
	}
}

func (a *App) handleVersion(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	name := a.cfg.Name
	a.mu.Unlock()
	json.NewEncoder(w).Encode(map[string]string{"app": appName, "version": appVersion, "name": name})
}

// ---------- settings & profile ----------

func (a *App) handleSettings(w http.ResponseWriter, r *http.Request) {
	var req struct{ GiphyKey *string }
	json.NewDecoder(r.Body).Decode(&req)
	a.mu.Lock()
	if req.GiphyKey != nil {
		a.cfg.GiphyKey = strings.TrimSpace(*req.GiphyKey)
	}
	a.saveConfigLocked()
	a.mu.Unlock()
	a.publish(a.meEvent())
	w.WriteHeader(204)
}

func (a *App) handleProfile(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name   string  `json:"name"`
		Status *string `json:"status"`
	}
	json.NewDecoder(io.LimitReader(r.Body, 8192)).Decode(&req)
	name := strings.Join(strings.Fields(req.Name), " ")
	if name == "" || len([]rune(name)) > 40 {
		http.Error(w, "Your name must be 1 to 40 characters.", 400)
		return
	}
	a.mu.Lock()
	a.cfg.Name = name
	if req.Status != nil {
		st := strings.Join(strings.Fields(*req.Status), " ")
		if len([]rune(st)) > 60 {
			st = string([]rune(st)[:60])
		}
		a.cfg.Status = st
	}
	a.saveConfigLocked()
	a.mu.Unlock()
	a.announce()
	a.publish(a.meEvent())
	w.WriteHeader(204)
}

// autostartEnabled / setAutostart: on Windows installs the sign-in task does the
// starting and the switch is a per-person preference; elsewhere it's a login item.
func (a *App) autostartEnabled() bool {
	if runtime.GOOS == "windows" && isInstalled() && launchTaskExists() {
		a.mu.Lock()
		defer a.mu.Unlock()
		return !a.cfg.NoAutostart
	}
	return startupEnabled()
}

func (a *App) handleStartup(w http.ResponseWriter, r *http.Request) {
	var req struct{ Enabled bool }
	json.NewDecoder(r.Body).Decode(&req)
	if runtime.GOOS == "windows" && isInstalled() && launchTaskExists() {
		a.mu.Lock()
		a.cfg.NoAutostart = !req.Enabled
		a.saveConfigLocked()
		a.mu.Unlock()
	} else if err := setStartup(req.Enabled); err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	a.publish(a.meEvent())
	w.WriteHeader(204)
}

// ---------- files on this computer ----------

// resolveLocal turns a message's SavedAs into a path: "photo.jpg" or "Sent/photo.jpg"
// inside the Wild Link Files folder, or "@ref:<message id>" for a file that was sent
// straight from where it already was.
func (a *App) resolveLocal(name string) (string, bool) {
	if id, ok := strings.CutPrefix(name, "@ref:"); ok {
		a.mu.Lock()
		p, found := a.refs[id]
		a.mu.Unlock()
		return p, found
	}
	p := filepath.Join(a.dlDir, filepath.FromSlash(name))
	rel, err := filepath.Rel(a.dlDir, p)
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
		return "", false
	}
	return p, true
}

// handleFiles streams received/sent files to the UI (supports seeking in videos).
func (a *App) handleFiles(w http.ResponseWriter, r *http.Request) {
	name, _ := url.PathUnescape(strings.TrimPrefix(r.URL.EscapedPath(), "/files/"))
	p, ok := a.resolveLocal(name)
	if !ok {
		http.NotFound(w, r)
		return
	}
	f, err := os.Open(p)
	if err != nil {
		http.Error(w, "file not found — it may have been moved or deleted", 404)
		return
	}
	defer f.Close()
	st, _ := f.Stat()
	w.Header().Set("Cache-Control", "private, max-age=86400")
	http.ServeContent(w, r, filepath.Base(p), st.ModTime(), f)
}

func (a *App) handleOpen(w http.ResponseWriter, r *http.Request) {
	target := a.dlDir
	reveal := r.URL.Query().Get("reveal") == "1"
	if n := r.URL.Query().Get("file"); n != "" {
		p, ok := a.resolveLocal(n)
		if !ok {
			http.Error(w, "bad file name", 400)
			return
		}
		target = p
		if _, err := os.Stat(target); err != nil {
			http.Error(w, "file not found — it may have been moved or deleted", 404)
			return
		}
	}
	if reveal && target != a.dlDir {
		revealPath(target)
	} else {
		openPath(target)
	}
	w.WriteHeader(204)
}

// noteSender records the sender of a message or file as online at its address.
func (a *App) noteSender(r *http.Request, m Message) {
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	a.mu.Lock()
	p := a.peers[m.From]
	port := httpPort
	if p != nil && p.Port != 0 {
		port = p.Port
	}
	a.mu.Unlock()
	a.touchPeer(m.From, m.FromName, host, port, nil)
}

func envInts(k string, def []int) []int {
	var out []int
	for _, s := range strings.Split(os.Getenv(k), ",") {
		var n int
		if _, err := fmt.Sscanf(strings.TrimSpace(s), "%d", &n); err == nil && n > 0 {
			out = append(out, n)
		}
	}
	if len(out) == 0 {
		return def
	}
	return out
}

// ---------- unchanged helpers from 2.x ----------

// migrateOldData carries settings, history, stickers and GIFs over from WildChat/LANChat.
func (a *App) migrateOldData() {
	if _, err := os.Stat(filepath.Join(a.dataDir, "config.json")); err == nil {
		return
	}
	base := filepath.Dir(a.dataDir)
	for _, old := range []string{"WildChat", "LANChat"} {
		src := filepath.Join(base, old)
		if _, err := os.Stat(filepath.Join(src, "config.json")); err != nil {
			continue
		}
		for _, item := range []string{"config.json", "history.jsonl", "stickers", "gifs"} {
			copyTree(filepath.Join(src, item), filepath.Join(a.dataDir, item))
		}
		log.Printf("migrated settings from %s", old)
		return
	}
}

func copyTree(src, dst string) {
	info, err := os.Stat(src)
	if err != nil {
		return
	}
	if info.IsDir() {
		os.MkdirAll(dst, 0o755)
		ents, _ := os.ReadDir(src)
		for _, e := range ents {
			copyTree(filepath.Join(src, e.Name()), filepath.Join(dst, e.Name()))
		}
		return
	}
	in, err := os.Open(src)
	if err != nil {
		return
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return
	}
	defer out.Close()
	io.Copy(out, in)
}

func (a *App) saveConfigLocked() {
	b, _ := json.MarshalIndent(a.cfg, "", "  ")
	os.WriteFile(filepath.Join(a.dataDir, "config.json"), b, 0o644)
}

func (a *App) loadHistory() {
	f, err := os.Open(filepath.Join(a.dataDir, "history.jsonl"))
	if err != nil {
		return
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1024*1024), 4*1024*1024)
	for sc.Scan() {
		var m Message
		if json.Unmarshal(sc.Bytes(), &m) != nil {
			continue
		}
		if m.Kind == "delete" {
			a.seen[m.ID] = true
			for i := range a.history {
				if a.history[i].ID != m.Ref {
					continue
				}
				if m.Text == "me" {
					a.history = append(a.history[:i], a.history[i+1:]...)
				} else {
					h := &a.history[i]
					h.Deleted, h.Text, h.File, h.SavedAs, h.Sticker, h.FileSize, h.Reacts = true, "", "", "", "", 0, nil
				}
				break
			}
			continue
		}
		if m.Kind == "react" {
			a.seen[m.ID] = true
			for i := range a.history {
				if a.history[i].ID == m.Ref && !a.history[i].Deleted {
					setReaction(&a.history[i], m)
					break
				}
			}
			continue
		}
		if m.Kind == "seen" {
			a.seen[m.ID] = true
			a.applySeenLocked(m, m.TS)
			continue
		}
		if m.Kind == "failed" {
			a.seen[m.ID] = true
			for i := range a.history {
				if a.history[i].ID == m.Ref {
					a.history[i].Failed = true
				}
			}
			continue
		}
		if !a.seen[m.ID] && m.Kind == "" {
			a.seen[m.ID] = true
			m.Pending, m.Reacts, m.Seen = false, nil, 0
			a.history = append(a.history, m)
		}
	}
	if len(a.history) > maxHistory {
		a.history = a.history[len(a.history)-maxHistory:]
	}
	// Rebuild known peers from history so past conversations stay listed.
	for _, m := range a.history {
		if m.From != a.cfg.ID {
			a.peers[m.From] = &Peer{ID: m.From, Name: m.FromName}
		}
	}
}

func (a *App) appendHistory(m Message) {
	histMu.Lock() // clear.go rewrites this file; never write while it does
	defer histMu.Unlock()
	if (m.Kind == "" && histCleared[m.ID]) || (m.Kind != "" && histCleared[m.Ref]) {
		return // its chat was cleared a moment ago
	}
	f, err := os.OpenFile(filepath.Join(a.dataDir, "history.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	b, _ := json.Marshal(m)
	f.Write(append(b, '\n'))
}

func broadcastTargets() []net.IP {
	targets := []net.IP{net.IPv4bcast}
	ifaces, _ := net.Interfaces()
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 || ifc.Flags&net.FlagBroadcast == 0 {
			continue
		}
		addrs, _ := ifc.Addrs()
		for _, ad := range addrs {
			ipn, ok := ad.(*net.IPNet)
			if !ok {
				continue
			}
			ip4 := ipn.IP.To4()
			if ip4 == nil || len(ipn.Mask) != 4 && len(ipn.Mask) != 16 {
				continue
			}
			mask := ipn.Mask
			if len(mask) == 16 {
				mask = mask[12:]
			}
			bc := make(net.IP, 4)
			for i := 0; i < 4; i++ {
				bc[i] = ip4[i] | ^mask[i]
			}
			targets = append(targets, bc)
		}
	}
	return targets
}

func (a *App) expiryLoop() {
	for {
		time.Sleep(2 * time.Second)
		changed := false
		a.mu.Lock()
		for _, p := range a.peers {
			if p.Online && time.Since(p.LastSeen) > offlineAfter {
				p.Online = false
				changed = true
			}
		}
		a.mu.Unlock()
		if changed {
			a.publishPeers()
		}
	}
}

func (a *App) peerList() []Peer {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]Peer, 0, len(a.peers))
	for _, p := range a.peers {
		out = append(out, *p)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Online != out[j].Online {
			return out[i].Online
		}
		return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
	})
	return out
}

func (a *App) publish(v any) {
	b, _ := json.Marshal(v)
	a.mu.Lock()
	defer a.mu.Unlock()
	for ch := range a.subs {
		select {
		case ch <- b:
		default:
		}
	}
}

func (a *App) handleUI(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	b, _ := uiFS.ReadFile("ui.html")
	if p := os.Getenv("WILDLINK_UI_FILE"); p != "" { // while working on the interface: no rebuild needed
		if live, err := os.ReadFile(p); err == nil {
			b = live
		}
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Write(stampAssets(b))
}

// stampAssets adds a suffix to the icon links in a page that changes whenever the
// picture does. The app window's icon in the title bar and taskbar is the page's
// favicon, and Edge and Chrome remember a favicon by its address: without the suffix
// an updated icon never replaces the one they already have.
func stampAssets(page []byte) []byte {
	assetStampsOnce.Do(func() {
		for link, file := range map[string]string{"/icon.png": "icon_192.png", "/w.png": "w_240.png"} {
			b, _ := uiFS.ReadFile(file)
			sum := sha256.Sum256(b)
			assetStamps = append(assetStamps,
				[]byte(`"`+link+`"`), []byte(`"`+link+`?v=`+hex.EncodeToString(sum[:4])+`"`))
		}
		if tag := emojiFontTag(); tag != "" {
			assetStamps = append(assetStamps, []byte(`"/emoji.ttf"`), []byte(`"/emoji.ttf?v=`+tag+`"`))
		}
	})
	for i := 0; i < len(assetStamps); i += 2 {
		page = bytes.ReplaceAll(page, assetStamps[i], assetStamps[i+1])
	}
	return page
}

var (
	assetStampsOnce sync.Once
	assetStamps     [][]byte // pairs: the link as written, the link with its suffix
)

func (a *App) newMessage(to string) Message {
	a.mu.Lock()
	defer a.mu.Unlock()
	return Message{ID: randID(), From: a.cfg.ID, FromName: a.cfg.Name, To: to, TS: time.Now().UnixMilli()}
}

func (a *App) handleSend(w http.ResponseWriter, r *http.Request) {
	var req struct{ To, Text string }
	if json.NewDecoder(r.Body).Decode(&req) != nil || strings.TrimSpace(req.Text) == "" {
		http.Error(w, "empty message", 400)
		return
	}
	m := a.newMessage(req.To)
	m.Text = req.Text
	code, msg := a.deliver(m)
	reply(w, code, msg)
}

// handleSendSticker sends one of the built-in stickers (tiny: only its ID travels).
func (a *App) handleSendSticker(w http.ResponseWriter, r *http.Request) {
	var req struct{ To, ID string }
	json.NewDecoder(r.Body).Decode(&req)
	label, ok := builtinSticker(req.ID)
	if !ok {
		http.Error(w, "unknown sticker", 400)
		return
	}
	m := a.newMessage(req.To)
	m.Sticker = req.ID
	m.Text = "[" + label + " sticker]" // what older versions display
	code, msg := a.deliver(m)
	reply(w, code, msg)
}

// deliver sends a text/sticker message to everyone it is for who is reachable, keeps
// it waiting for those who aren't (see outbox.go), and stores it.
func (a *App) deliver(m Message) (int, string) {
	now, later, err := a.audience(m.To)
	if err != nil {
		return 409, err.Error()
	}
	body, _ := json.Marshal(m)
	if m.To == "all" {
		a.enqueue(m, later...)
		for _, p := range now {
			go func(p Peer) {
				if postJSON(p, body) != nil {
					a.enqueue(m, p.ID)
				}
			}(p)
		}
	} else if len(now) == 0 || postJSON(now[0], body) != nil {
		a.enqueue(m, m.To)
	}
	a.store(m)
	return 204, ""
}

func reply(w http.ResponseWriter, code int, msg string) {
	if code == 204 {
		w.WriteHeader(204)
		return
	}
	http.Error(w, msg, code)
}

func postJSON(p Peer, body []byte) error {
	resp, err := quickHTTP.Post(fmt.Sprintf("http://%s:%d/peer/msg", p.IP, p.Port), "application/json", bytes.NewReader(body))
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	return nil
}

// handleSendURL downloads a GIF picked from GIPHY and sends it as a file,
// so colleagues without internet still see it.
func (a *App) handleSendURL(w http.ResponseWriter, r *http.Request) {
	var req struct{ To, URL, Title string }
	json.NewDecoder(r.Body).Decode(&req)
	if !giphyLink(req.URL) {
		http.Error(w, "only GIPHY links are supported", 400)
		return
	}
	if _, _, err := a.audience(req.To); err != nil {
		http.Error(w, err.Error(), 409)
		return
	}
	c := &http.Client{Timeout: 45 * time.Second}
	resp, err := c.Get(req.URL)
	if err != nil {
		http.Error(w, "couldn't download the GIF. Is this computer online?", 502)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		http.Error(w, fmt.Sprintf("GIPHY returned %d", resp.StatusCode), 502)
		return
	}
	title := strings.TrimSpace(req.Title)
	if title == "" {
		title = "GIF"
	}
	if len(title) > 60 {
		title = title[:60]
	}
	code, msg := a.sendFile(req.To, title+".gif", io.LimitReader(resp.Body, 40<<20), "")
	reply(w, code, msg)
}

func (a *App) collectionDir(kind string) (string, bool) {
	if kind != "stickers" && kind != "gifs" {
		return "", false
	}
	d := filepath.Join(a.dataDir, kind)
	os.MkdirAll(d, 0o755)
	return d, true
}

func (a *App) handleCollection(w http.ResponseWriter, r *http.Request) {
	dir, ok := a.collectionDir(r.URL.Query().Get("kind"))
	if !ok {
		http.Error(w, "bad kind", 400)
		return
	}
	ents, _ := os.ReadDir(dir)
	type item struct {
		Name string `json:"name"`
		t    time.Time
	}
	items := []item{}
	for _, e := range ents {
		if e.IsDir() || !isImageName(e.Name()) {
			continue
		}
		info, _ := e.Info()
		items = append(items, item{Name: e.Name(), t: info.ModTime()})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].t.After(items[j].t) })
	json.NewEncoder(w).Encode(items)
}

func (a *App) handleCollectionAdd(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	dir, ok := a.collectionDir(q.Get("kind"))
	name := cleanName(q.Get("name"))
	if !ok || !isImageName(name) {
		http.Error(w, "please choose a PNG, JPG, WebP or GIF image", 400)
		return
	}
	if q.Get("kind") == "gifs" && !strings.HasSuffix(strings.ToLower(name), ".gif") {
		http.Error(w, "My GIFs only takes .gif files", 400)
		return
	}
	dest := uniquePath(dir, name)
	f, err := os.Create(dest)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	_, err = io.Copy(f, io.LimitReader(r.Body, 40<<20))
	f.Close()
	if err != nil {
		os.Remove(dest)
		http.Error(w, err.Error(), 500)
		return
	}
	w.WriteHeader(204)
}

// handleCollectionSave copies a photo/GIF from the chat into My stickers or My GIFs.
func (a *App) handleCollectionSave(w http.ResponseWriter, r *http.Request) {
	var req struct{ Kind, SavedAs string }
	json.NewDecoder(r.Body).Decode(&req)
	dir, ok := a.collectionDir(req.Kind)
	src, ok2 := a.resolveLocal(req.SavedAs)
	if !ok || !ok2 || !isImageName(src) {
		http.Error(w, "can't save that", 400)
		return
	}
	in, err := os.Open(src)
	if err != nil {
		http.Error(w, "file not found. It may have been moved or deleted", 404)
		return
	}
	defer in.Close()
	out, err := os.Create(uniquePath(dir, filepath.Base(src)))
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	io.Copy(out, in)
	out.Close()
	w.WriteHeader(204)
}

func (a *App) handleCollectionRemove(w http.ResponseWriter, r *http.Request) {
	var req struct{ Kind, Name string }
	json.NewDecoder(r.Body).Decode(&req)
	dir, ok := a.collectionDir(req.Kind)
	if !ok {
		http.Error(w, "bad kind", 400)
		return
	}
	os.Remove(filepath.Join(dir, filepath.Base(req.Name)))
	w.WriteHeader(204)
}

func (a *App) handleCollectionSend(w http.ResponseWriter, r *http.Request) {
	var req struct{ To, Kind, Name string }
	json.NewDecoder(r.Body).Decode(&req)
	dir, ok := a.collectionDir(req.Kind)
	if !ok {
		http.Error(w, "bad kind", 400)
		return
	}
	f, err := os.Open(filepath.Join(dir, filepath.Base(req.Name)))
	if err != nil {
		http.Error(w, "not found", 404)
		return
	}
	defer f.Close()
	sticker := ""
	if req.Kind == "stickers" {
		sticker = "custom"
	}
	code, msg := a.sendFile(req.To, filepath.Base(req.Name), f, sticker)
	reply(w, code, msg)
}

func (a *App) handleCollectionFile(w http.ResponseWriter, r *http.Request) {
	parts := strings.SplitN(strings.TrimPrefix(r.URL.Path, "/collection/"), "/", 2)
	if len(parts) != 2 {
		http.NotFound(w, r)
		return
	}
	dir, ok := a.collectionDir(parts[0])
	if !ok {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "private, max-age=86400")
	http.ServeFile(w, r, filepath.Join(dir, filepath.Base(parts[1])))
}

func (a *App) handleAddPeer(w http.ResponseWriter, r *http.Request) {
	var req struct{ IP string }
	json.NewDecoder(r.Body).Decode(&req)
	ip := net.ParseIP(strings.TrimSpace(req.IP))
	if ip == nil || ip.To4() == nil {
		http.Error(w, "enter an IPv4 address like 192.168.1.20", 400)
		return
	}
	a.mu.Lock()
	s := ip.String()
	exists := false
	for _, x := range a.cfg.ManualIPs {
		if x == s {
			exists = true
		}
	}
	if !exists {
		a.cfg.ManualIPs = append(a.cfg.ManualIPs, s)
		a.saveConfigLocked()
	}
	a.mu.Unlock()
	a.announce()
	w.WriteHeader(204)
}

func (a *App) handleQuit(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(204)
	go func() { time.Sleep(200 * time.Millisecond); removeTray(); os.Exit(0) }()
}

func serveAsset(name string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		b, _ := uiFS.ReadFile(name)
		w.Header().Set("Content-Type", "image/png")
		w.Header().Set("Cache-Control", "max-age=86400")
		w.Write(b)
	}
}

func (a *App) handlePeerMsg(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", 405)
		return
	}
	var m Message
	if json.NewDecoder(io.LimitReader(r.Body, 256*1024)).Decode(&m) != nil || m.ID == "" || m.From == "" {
		http.Error(w, "bad message", 400)
		return
	}
	m.SavedAs, m.Pending, m.Failed, m.Reacts, m.Seen = "", false, false, nil, 0
	a.noteSender(r, m)
	if m.Kind == "delete" {
		a.mu.Lock()
		var from string
		for i := range a.history {
			if a.history[i].ID == m.Ref {
				from = a.history[i].From
			}
		}
		a.mu.Unlock()
		if from == m.From { // only the original sender may withdraw a message
			m.Text = ""
			a.applyDelete(m)
		}
		w.WriteHeader(204)
		return
	}
	if m.Kind == "react" {
		a.receiveReact(m)
	}
	if m.Kind == "seen" {
		a.receiveSeen(m)
	}
	if m.Kind == "" {
		a.store(m)
	}
	w.WriteHeader(204)
}

// handleDelete removes a message for this person only, or for everyone (sender only).
func (a *App) handleDelete(w http.ResponseWriter, r *http.Request) {
	var req struct{ ID, Scope string }
	json.NewDecoder(r.Body).Decode(&req)
	a.mu.Lock()
	var target Message
	found := false
	for i := range a.history {
		if a.history[i].ID == req.ID {
			target, found = a.history[i], true // copy: the slice moves when messages arrive
		}
	}
	me, name := a.cfg.ID, a.cfg.Name
	a.mu.Unlock()
	if !found {
		http.Error(w, "message not found", 404)
		return
	}
	if req.Scope == "all" {
		if target.From != me {
			http.Error(w, "only the sender can delete a message for everyone", 403)
			return
		}
		notice := Message{ID: randID(), From: me, FromName: name, To: target.To, Kind: "delete", Ref: target.ID, TS: time.Now().UnixMilli()}
		// Whoever it was still waiting for never gets it; everyone else is told it's gone,
		// now or when they are next online.
		unsent := a.unqueue("", target.ID)
		a.cancelTransfer(target.ID)
		if now, later, err := a.audience(target.To); err == nil {
			body, _ := json.Marshal(notice)
			for _, p := range now {
				if unsent[p.ID] {
					continue
				}
				go func(p Peer) {
					if postJSON(p, body) != nil {
						a.enqueue(notice, p.ID)
					}
				}(p)
			}
			for _, id := range later {
				if !unsent[id] {
					a.enqueue(notice, id)
				}
			}
		}
		a.applyDelete(notice)
		w.WriteHeader(204)
		return
	}
	a.applyDelete(Message{ID: randID(), From: me, Kind: "delete", Ref: target.ID, Text: "me", TS: time.Now().UnixMilli()})
	w.WriteHeader(204)
}

// applyDelete records a deletion, persists it and tells the UI.
// Text "me" means hide it here only; anything else is "deleted for everyone".
func (a *App) applyDelete(notice Message) {
	forMe := notice.Text == "me"
	a.mu.Lock()
	found := false
	for i := range a.history {
		m := &a.history[i]
		if m.ID != notice.Ref {
			continue
		}
		found = true
		if forMe {
			a.history = append(a.history[:i], a.history[i+1:]...)
		} else {
			m.Deleted, m.Text, m.File, m.SavedAs, m.Sticker, m.FileSize, m.Reacts = true, "", "", "", "", 0, nil
		}
		break
	}
	wasUnread := found && a.dropUnreadLocked("", notice.Ref)
	a.mu.Unlock()
	if !found {
		return
	}
	a.appendHistory(notice)
	a.publish(map[string]any{"type": "deleted", "ref": notice.Ref, "scope": notice.Text})
	if wasUnread {
		a.publishUnread()
	}
}

func (a *App) handleFocus(w http.ResponseWriter, r *http.Request) {
	var req struct{ Focused bool }
	json.NewDecoder(r.Body).Decode(&req)
	a.mu.Lock()
	a.uiOpen = true
	if req.Focused {
		a.focusedAt = time.Now()
	} else {
		a.focusedAt = time.Time{}
	}
	a.mu.Unlock()
	w.WriteHeader(204)
}

// chatFocused reports whether the chat window is open and in front right now.
func (a *App) chatFocused() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.subs) > 0 && !a.focusedAt.IsZero() && time.Since(a.focusedAt) < 90*time.Second
}

func notificationFor(m Message) (string, string) {
	who := m.FromName
	if m.To == "all" {
		who += " (Everyone)"
	}
	switch {
	case m.Kind != "":
		return "", ""
	case m.Sticker != "":
		return who, "Sent a sticker"
	case m.File != "":
		switch kindOfFile(m.File) {
		case "image":
			return who, "Sent a photo"
		case "video":
			return who, "Sent a video"
		}
		return who, "Sent a file: " + m.File
	}
	body := m.Text
	if len(body) > 160 {
		body = body[:160] + "…"
	}
	return who, body
}

func kindOfFile(n string) string {
	switch strings.ToLower(filepath.Ext(n)) {
	case ".jpg", ".jpeg", ".png", ".gif", ".webp", ".bmp", ".avif":
		return "image"
	case ".mp4", ".webm", ".mov", ".m4v", ".ogv":
		return "video"
	}
	return "file"
}

// handleCheck tells the person whether another computer is reachable on the WildLink port.
func (a *App) handleCheck(w http.ResponseWriter, r *http.Request) {
	ip := strings.TrimSpace(r.URL.Query().Get("ip"))
	if net.ParseIP(ip) == nil {
		http.Error(w, "enter an IPv4 address like 192.168.1.20", 400)
		return
	}
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("%s:%d", ip, httpPort), 4*time.Second)
	if err == nil {
		conn.Close()
		json.NewEncoder(w).Encode(map[string]string{"result": "ok",
			"text": ip + " answered on port " + fmt.Sprint(httpPort) + ". Messages and files can reach that computer."})
		return
	}
	msg := err.Error()
	hint := "That computer didn't answer. Check that WildLink is running there."
	switch {
	case strings.Contains(msg, "refused"):
		hint = "That computer is reachable, but nothing is listening. WildLink is probably closed there."
	case strings.Contains(msg, "no route to host"), strings.Contains(msg, "unreachable"):
		hint = "The network blocked the connection. Usually the other computer's firewall, or Wi-Fi client isolation on the router."
	case strings.Contains(msg, "timeout"), strings.Contains(msg, "deadline"):
		hint = "No answer before the timeout. Usually a firewall on that computer, or the two are on different networks."
	}
	json.NewEncoder(w).Encode(map[string]string{"result": "fail", "text": hint, "detail": msg})
}

func runningVersion() string {
	c := &http.Client{Timeout: 2 * time.Second}
	resp, err := c.Get(fmt.Sprintf("http://127.0.0.1:%d/api/version", httpPort))
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	var v struct{ App, Version string }
	if json.NewDecoder(resp.Body).Decode(&v) != nil || v.App != appName {
		return ""
	}
	return v.Version
}

func localOnlyH(h http.Handler) http.HandlerFunc { return localOnly(h.ServeHTTP) }

func (a *App) giphyKeyLocked() string {
	if a.cfg.GiphyKey != "" {
		return a.cfg.GiphyKey
	}
	return defaultGiphyKey
}

func builtinSticker(id string) (string, bool) {
	l, ok := stickerIndex[id]
	return l, ok
}

func isImageName(n string) bool {
	switch strings.ToLower(filepath.Ext(n)) {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp":
		return true
	}
	return false
}

// cleanName makes a file name from any OS safe to save on this one
// (e.g. "Screenshot 10:30.png" from a Mac is invalid on Windows).
func cleanName(n string) string {
	n = strings.Map(func(r rune) rune {
		if r < 32 || strings.ContainsRune(`<>:"/\|?*`, r) {
			return '_'
		}
		return r
	}, n)
	n = strings.TrimRight(strings.TrimSpace(n), ". ")
	n = strings.TrimLeft(n, ".")
	if n == "" {
		n = "file"
	}
	if len(n) > 150 {
		ext := filepath.Ext(n)
		if len(ext) > 10 {
			ext = ""
		}
		// Cut on a whole character: a name ending in half of one can't be saved on a Mac.
		cut := 150 - len(ext)
		for cut > 0 && !utf8.RuneStart(n[cut]) {
			cut--
		}
		n = strings.TrimRight(n[:cut], ". ") + ext
	}
	// Names Windows reserves, whatever the extension. A Mac can send "aux.mov"; a PC can't save it.
	stem := strings.ToUpper(n)
	if i := strings.IndexByte(stem, '.'); i >= 0 {
		stem = stem[:i]
	}
	switch stem = strings.TrimSpace(stem); {
	case stem == "CON", stem == "PRN", stem == "AUX", stem == "NUL",
		len(stem) == 4 && (strings.HasPrefix(stem, "COM") || strings.HasPrefix(stem, "LPT")) && stem[3] >= '0' && stem[3] <= '9':
		n = "_" + n
	}
	return n
}

func localOnly(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		host, _, _ := net.SplitHostPort(r.RemoteAddr)
		if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
			http.Error(w, "forbidden", 403)
			return
		}
		h(w, r)
	}
}

func envInt(k string, def int) int {
	var n int
	if _, err := fmt.Sscanf(os.Getenv(k), "%d", &n); err == nil && n > 0 {
		return n
	}
	return def
}

func randID() string {
	b := make([]byte, 8)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func uniquePath(dir, name string) string {
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	p := filepath.Join(dir, name)
	for i := 1; ; i++ {
		if _, err := os.Stat(p); errors.Is(err, os.ErrNotExist) {
			return p
		}
		p = filepath.Join(dir, fmt.Sprintf("%s (%d)%s", stem, i, ext))
	}
}

func localIPs() []string {
	var out []string
	addrs, _ := net.InterfaceAddrs()
	for _, ad := range addrs {
		if ipn, ok := ad.(*net.IPNet); ok && !ipn.IP.IsLoopback() && ipn.IP.To4() != nil && !ipn.IP.IsLinkLocalUnicast() {
			out = append(out, ipn.IP.String())
		}
	}
	return out
}

var stickerIndex = func() map[string]string {
	out := map[string]string{}
	b, _ := uiFS.ReadFile("stickers/index.json")
	var list []struct{ ID, Label string }
	json.Unmarshal(b, &list)
	for _, s := range list {
		out[s.ID] = s.Label
	}
	return out
}()
