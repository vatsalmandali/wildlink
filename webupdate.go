package main

// New versions for everyone, wherever they are.
//
// The agent installs a newer version from the landing page by itself (agent.go).
// This file is the part people see when it can't: a copy that was never installed,
// a Mac app that belongs to another user, a computer whose updater isn't running.
// The window then says a new version is ready and offers one button for it.

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"
)

// availUpdate is a newer version on the landing page that this copy hasn't installed.
type availUpdate struct{ Version, Notes string }

// showPage opens a web page for the person (a test swaps it out).
var showPage = openURL

const (
	webFirstCheck = 90 * time.Second // after the agent's own first look
	webGrace      = 3 * time.Minute  // how long the silent updater gets before the person is told
)

func (a *App) webUpdateLoop() {
	time.Sleep(webFirstCheck)
	for {
		a.checkWebUpdate(webGrace)
		time.Sleep(webEvery)
	}
}

// checkWebUpdate looks at the landing page. A newer version normally installs
// itself and this program is gone before grace is over; if it is still here, the
// silent updater couldn't do it, so the window says a new version is ready.
func (a *App) checkWebUpdate(grace time.Duration) {
	man, err := fetchManifest(webSource)
	if err != nil {
		return // no internet here, or nothing on the page yet
	}
	if _, ok := man.Files[platformKey()]; !ok || !newerVersion(man.Version, appVersion) {
		a.setAvail(nil)
		return
	}
	a.pokeUpdate(webSource)
	time.Sleep(grace)
	if st := a.agentNow(); st != nil && (st.Status == "downloading" || st.Status == "installing") {
		return // it is on its way in
	}
	a.setAvail(&availUpdate{Version: man.Version, Notes: man.Notes})
}

// agentNow is this computer's updater as it stands (nil when none is running).
func (a *App) agentNow() *agentStatus {
	if a.agent != nil {
		s := a.agent.currentStatus()
		return &s
	}
	return localAgentStatus()
}

// setAvail records the newer version (or that there is none), tells the open window,
// and sends one system notification per version.
func (a *App) setAvail(u *availUpdate) {
	a.mu.Lock()
	same := (a.avail == nil) == (u == nil) && (u == nil || *a.avail == *u)
	a.avail = u
	tell := u != nil && a.cfg.UpdateTold != u.Version
	if tell {
		a.cfg.UpdateTold = u.Version
		a.saveConfigLocked()
	}
	a.mu.Unlock()
	if !same {
		a.publish(a.availEvent())
	}
	if tell {
		notifyOS("Wild Link "+u.Version+" is available", "Open Wild Link and choose Update.")
	}
}

// availEvent is what the window is told; an empty version means "you're up to date".
func (a *App) availEvent() map[string]any {
	a.mu.Lock()
	defer a.mu.Unlock()
	ev := map[string]any{"type": "update", "version": "", "notes": ""}
	if a.avail != nil {
		ev["version"], ev["notes"] = a.avail.Version, a.avail.Notes
	}
	return ev
}

// handleUpdateNow: the person pressed Update. The silent updater gets one more try;
// if it can't install here, the download page opens in the browser instead.
func (a *App) handleUpdateNow(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", 405)
		return
	}
	a.mu.Lock()
	u, ag := a.avail, a.agent
	a.mu.Unlock()
	if u == nil {
		http.Error(w, "You already have the newest version.", 409)
		return
	}
	if ag != nil {
		go ag.check(webSource, true)
	} else {
		pokeLocalAgent(webSource)
	}
	state, busy := "page", false
	for i := 0; i < 20; i++ { // up to five seconds
		time.Sleep(250 * time.Millisecond)
		st := a.agentNow()
		if st == nil {
			break // no updater on this computer
		}
		if st.Status == "downloading" || st.Status == "installing" {
			state = "updating"
			break
		}
		if st.Status == "checking" {
			busy = true
		} else if busy {
			break // it looked, and can't install here
		}
	}
	if state == "page" {
		showPage(strings.TrimRight(webUpdateBase, "/") + "/download")
	}
	json.NewEncoder(w).Encode(map[string]string{"state": state, "version": u.Version})
}
