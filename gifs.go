package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// GIF search works for everyone without anybody making a key: every copy asks the
// landing page (worker.js there keeps the one GIPHY key and remembers answers, so the
// whole office shares them). A copy that has a key of its own, pasted in before this
// existed, falls back to asking GIPHY directly when the page can't answer.

// giphyAPI is where a copy with its own key asks. A test points it somewhere else.
var giphyAPI = "https://api.giphy.com"

type gifItem struct {
	Preview string `json:"preview"`
	Full    string `json:"full"`
	Title   string `json:"title"`
}

var (
	errGifOffline = errors.New("offline") // nothing could be reached: this computer has no internet
	errGifBusy    = errors.New("busy")    // the shared allowance for this hour is used up
	errGifSetup   = errors.New("setup")   // the page has no key, and neither has this copy
	errGifBadKey  = errors.New("badkey")  // this copy's own key was refused
)

const (
	gifFresh    = 5 * time.Minute // how long this copy reuses an answer without asking again
	gifKeepMax  = 60              // answers remembered at a time
	gifQueryMax = 80
)

type gifAnswer struct {
	items []gifItem
	at    time.Time
}

var (
	gifMu   sync.Mutex
	gifKept = map[string]gifAnswer{}
	gifHTTP = &http.Client{Timeout: 12 * time.Second}
)

// handleGifs answers the window's GIF search: {"items":[...]} or {"state":"offline"|"busy"|"setup"|"badkey"}.
func (a *App) handleGifs(w http.ResponseWriter, r *http.Request) {
	q := cleanGifQuery(r.URL.Query().Get("q"))
	w.Header().Set("Content-Type", "application/json")
	items, err := a.findGifs(q)
	if err != nil {
		json.NewEncoder(w).Encode(map[string]any{"state": err.Error()})
		return
	}
	if items == nil {
		items = []gifItem{}
	}
	json.NewEncoder(w).Encode(map[string]any{"items": items})
}

func cleanGifQuery(q string) string {
	q = strings.ToLower(strings.Join(strings.Fields(q), " "))
	if r := []rune(q); len(r) > gifQueryMax {
		q = string(r[:gifQueryMax])
	}
	return q
}

func (a *App) findGifs(q string) ([]gifItem, error) {
	gifMu.Lock()
	kept, ok := gifKept[q]
	gifMu.Unlock()
	if ok && time.Since(kept.at) < gifFresh {
		return kept.items, nil
	}
	items, err := sharedGifs(q)
	if err != nil {
		a.mu.Lock()
		key := a.giphyKeyLocked()
		a.mu.Unlock()
		if key != "" {
			var own []gifItem
			var ownErr error
			if own, ownErr = giphyGifs(key, q); ownErr == nil {
				items, err = own, nil
			} else if errors.Is(err, errGifSetup) || errors.Is(ownErr, errGifBusy) {
				err = ownErr
			}
		}
	}
	if err != nil {
		if ok { // an older answer beats an error
			return kept.items, nil
		}
		return nil, err
	}
	gifMu.Lock()
	if len(gifKept) >= gifKeepMax {
		for k, v := range gifKept {
			if time.Since(v.at) >= gifFresh {
				delete(gifKept, k)
			}
		}
		if len(gifKept) >= gifKeepMax {
			gifKept = map[string]gifAnswer{}
		}
	}
	gifKept[q] = gifAnswer{items, time.Now()}
	gifMu.Unlock()
	return items, nil
}

// sharedGifs asks the landing page.
func sharedGifs(q string) ([]gifItem, error) {
	root, err := updateRoot(webSource)
	if err != nil {
		return nil, errGifSetup
	}
	u := strings.TrimSuffix(root, "/update") + "/gif/trending"
	if q != "" {
		u = strings.TrimSuffix(root, "/update") + "/gif/search?q=" + url.QueryEscape(q)
	}
	req, _ := http.NewRequest(http.MethodGet, u, nil)
	req.Header.Set("X-Wild-Link", appVersion)
	resp, err := gifHTTP.Do(req)
	if err != nil {
		return nil, errGifOffline
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == 429:
		return nil, errGifBusy
	case resp.StatusCode == 502 || resp.StatusCode == 504:
		return nil, errGifOffline
	case resp.StatusCode != 200:
		return nil, errGifSetup // no key there yet, or a page from before GIF search
	}
	var out struct{ Items []gifItem }
	if json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out) != nil {
		return nil, errGifSetup
	}
	return keepGiphyLinks(out.Items), nil
}

// giphyGifs asks GIPHY directly with this copy's own key.
func giphyGifs(key, q string) ([]gifItem, error) {
	v := url.Values{"api_key": {key}, "limit": {"30"}, "rating": {"pg-13"}}
	u := giphyAPI + "/v1/gifs/trending?"
	if q != "" {
		v.Set("q", q)
		u = giphyAPI + "/v1/gifs/search?"
	}
	resp, err := gifHTTP.Get(u + v.Encode())
	if err != nil {
		return nil, errGifOffline
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == 401 || resp.StatusCode == 403:
		return nil, errGifBadKey
	case resp.StatusCode == 429:
		return nil, errGifBusy
	case resp.StatusCode != 200:
		return nil, fmt.Errorf("%w: GIPHY answered %d", errGifOffline, resp.StatusCode)
	}
	var out struct {
		Data []struct {
			Title  string
			Images map[string]struct{ URL string }
		}
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&out) != nil {
		return nil, errGifOffline
	}
	var items []gifItem
	for _, d := range out.Data {
		it := gifItem{Preview: d.Images["fixed_width_small"].URL, Full: d.Images["downsized"].URL, Title: d.Title}
		if it.Preview == "" {
			it.Preview = d.Images["fixed_width"].URL
		}
		if it.Full == "" {
			it.Full = d.Images["original"].URL
		}
		items = append(items, it)
	}
	return keepGiphyLinks(items), nil
}

// keepGiphyLinks drops anything that isn't a picture at GIPHY: the window shows these
// addresses, and handleSendURL downloads the one that is picked.
func keepGiphyLinks(in []gifItem) []gifItem {
	out := in[:0]
	for _, it := range in {
		if giphyLink(it.Preview) && giphyLink(it.Full) {
			if r := []rune(it.Title); len(r) > 120 {
				it.Title = string(r[:120])
			}
			out = append(out, it)
		}
	}
	return out
}

func giphyLink(s string) bool {
	u, err := url.Parse(s)
	return err == nil && u.Scheme == "https" && (u.Hostname() == "giphy.com" || strings.HasSuffix(u.Hostname(), ".giphy.com"))
}
