package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

// gifPage stands in for the landing page's GIF search (worker.js).
type gifPage struct {
	srv    *httptest.Server
	asked  atomic.Int32
	status atomic.Int32 // what it answers; 200 by default
}

func newGifPage(t *testing.T) *gifPage {
	p := &gifPage{}
	p.status.Store(200)
	p.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/gif/trending" && r.URL.Path != "/gif/search" {
			http.NotFound(w, r)
			return
		}
		p.asked.Add(1)
		if r.Header.Get("X-Wild-Link") == "" {
			http.Error(w, "for Wild Link only", 403)
			return
		}
		if s := int(p.status.Load()); s != 200 {
			http.Error(w, "no", s)
			return
		}
		word := r.URL.Query().Get("q")
		if r.URL.Path == "/gif/trending" {
			word = "trending"
		}
		json.NewEncoder(w).Encode(map[string]any{"items": []gifItem{
			{Preview: "https://media1.giphy.com/media/" + word + "/100w.gif", Full: "https://media1.giphy.com/media/" + word + "/giphy.gif", Title: word},
			{Preview: "https://elsewhere.example/a.gif", Full: "https://elsewhere.example/b.gif", Title: "not from GIPHY"},
			{Preview: "http://media1.giphy.com/media/x/100w.gif", Full: "http://media1.giphy.com/media/x/giphy.gif", Title: "not https"},
		}})
	}))
	oldBase, oldAPI := webUpdateBase, giphyAPI
	webUpdateBase = p.srv.URL
	gifKept = map[string]gifAnswer{}
	t.Cleanup(func() { webUpdateBase, giphyAPI = oldBase, oldAPI; gifKept = map[string]gifAnswer{}; p.srv.Close() })
	return p
}

type gifReply struct {
	Items []gifItem
	State string
}

func askGifs(t *testing.T, srv *httptest.Server, q string) gifReply {
	t.Helper()
	resp, err := http.Get(srv.URL + "/api/gifs?q=" + q)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out gifReply
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestGifSearchWorksWithoutAKeyOfYourOwn(t *testing.T) {
	page := newGifPage(t)
	a := newTestApp(t, "Asha")
	asrv := serve(t, a, nil)

	got := askGifs(t, asrv, "Happy%20%20CAT")
	if got.State != "" || len(got.Items) != 1 {
		t.Fatalf("want one GIF from the landing page, got %+v", got)
	}
	if got.Items[0].Title != "happy cat" {
		t.Fatalf("the search word should be tidied before it is sent: %q", got.Items[0].Title)
	}
	if trending := askGifs(t, asrv, ""); len(trending.Items) != 1 || trending.Items[0].Title != "trending" {
		t.Fatalf("trending: %+v", trending)
	}
	// The same search again is answered from this copy's memory: one key is shared by everyone.
	before := page.asked.Load()
	askGifs(t, asrv, "happy+cat")
	if page.asked.Load() != before {
		t.Fatal("the same search asked the landing page a second time")
	}
	// A remembered answer still shows when the page is busy.
	gifMu.Lock()
	kept := gifKept["happy cat"]
	kept.at = kept.at.Add(-2 * gifFresh)
	gifKept["happy cat"] = kept
	gifMu.Unlock()
	page.status.Store(429)
	if again := askGifs(t, asrv, "happy+cat"); len(again.Items) != 1 {
		t.Fatalf("an older answer should beat an error: %+v", again)
	}
}

func TestGifSearchSaysWhyItCannotAnswer(t *testing.T) {
	page := newGifPage(t)
	a := newTestApp(t, "Asha")
	asrv := serve(t, a, nil)
	for status, want := range map[int32]string{429: "busy", 503: "setup", 404: "setup", 502: "offline"} {
		page.status.Store(status)
		gifKept = map[string]gifAnswer{}
		if got := askGifs(t, asrv, "dog"); got.State != want || len(got.Items) != 0 {
			t.Errorf("page answered %d: want state %q, got %+v", status, want, got)
		}
	}
	page.srv.Close() // no internet
	gifKept = map[string]gifAnswer{}
	if got := askGifs(t, asrv, "dog"); got.State != "offline" {
		t.Errorf("page unreachable: want offline, got %+v", got)
	}
}

func TestCopyWithItsOwnKeyStillFindsGifsWhenThePageCannot(t *testing.T) {
	page := newGifPage(t)
	page.status.Store(503) // the page has no key yet
	var gotKey atomic.Value
	giphy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotKey.Store(r.URL.Query().Get("api_key"))
		if r.URL.Query().Get("api_key") != "own-key" {
			http.Error(w, "no", 403)
			return
		}
		w.Write([]byte(`{"data":[{"title":"Own","images":{"fixed_width_small":{"url":"https://media0.giphy.com/media/o/100w.gif"},"downsized":{"url":"https://media0.giphy.com/media/o/giphy.gif"}}}]}`))
	}))
	defer giphy.Close()
	giphyAPI = giphy.URL

	a := newTestApp(t, "Asha")
	a.cfg.GiphyKey = "own-key"
	asrv := serve(t, a, nil)
	if got := askGifs(t, asrv, "dog"); len(got.Items) != 1 || got.Items[0].Title != "Own" {
		t.Fatalf("want the GIF found with this copy's own key, got %+v", got)
	}

	gifKept = map[string]gifAnswer{}
	a.cfg.GiphyKey = "wrong-key"
	if got := askGifs(t, asrv, "dog"); got.State != "badkey" {
		t.Fatalf("a refused key should say so, got %+v", got)
	}
}

func TestOnlyGiphyPicturesCanBeSentAsGifs(t *testing.T) {
	for link, want := range map[string]bool{
		"https://media1.giphy.com/media/abc/giphy.gif": true,
		"https://giphy.com/x.gif":                      true,
		"http://media1.giphy.com/media/abc/giphy.gif":  false,
		"https://giphy.com.example.org/x.gif":          false,
		"https://notgiphy.com/x.gif":                   false,
		"file:///C:/Windows/win.ini":                   false,
		"":                                             false,
	} {
		if giphyLink(link) != want {
			t.Errorf("giphyLink(%q) should be %v", link, want)
		}
	}
}
