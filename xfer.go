package main

// File transfers.
//
// Wild Link 3 peers use a chunked protocol: the file is cut into 4 MB pieces that
// travel over several connections at once (faster on Wi-Fi, and a dropped connection
// costs one piece, not the whole file). The receiver writes each piece straight into
// place, keeps a small map of what has arrived, and only shows the file once every
// piece is in, so an interrupted transfer resumes where it stopped. Every piece
// carries a CRC-32C checksum. Peers still on 2.x get the old single stream.
//
// Sending never waits for a copy: files picked with the native dialog are sent from
// where they are, and files dragged into the window start going out while they are
// still being copied in.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	chunkSize = 4 << 20
	peerGate  = 4 // recipients served at once when sending to Everyone
)

// xferWorkers is how many connections carry one file to one recipient.
var xferWorkers = 4

var crcTable = crc32.MakeTable(crc32.Castagnoli)

var (
	// Tuned for big files on a LAN: large socket buffers, keep-alives, no compression
	// (photos and videos are already compressed, so gzip would only burn CPU).
	bulkHTTP = &http.Client{Transport: &http.Transport{
		DialContext:           (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		WriteBufferSize:       256 << 10,
		ReadBufferSize:        256 << 10,
		DisableCompression:    true,
		MaxIdleConnsPerHost:   32,
		IdleConnTimeout:       90 * time.Second,
		ResponseHeaderTimeout: 2 * time.Minute,
	}}
	// copyBuf hands out 1 MB buffers, so moving a gigabyte is ~1,000 syscalls
	// instead of ~32,000 with Go's default 32 KB.
	copyBuf  = sync.Pool{New: func() any { b := make([]byte, 1<<20); return &b }}
	chunkBuf = sync.Pool{New: func() any { b := make([]byte, chunkSize); return &b }}

	errFatal = errors.New("fatal")
)

// ---------- sources ----------

// fileSrc is what the sender reads from: a file on disk, or one still being copied in.
type fileSrc interface {
	io.ReaderAt
	waitDone() error
}

type plainSrc struct{ *os.File }

func (plainSrc) waitDone() error { return nil }

// growFile is a file that is still being written (a drag-and-drop upload). Reads
// block until the bytes they need have arrived. Reads use their own handle so they
// never disturb the writer's file position.
type growFile struct {
	r    *os.File
	size int64
	mu   sync.Mutex
	cond *sync.Cond
	have int64
	done bool
	err  error
}

func newGrowFile(r *os.File, size int64) *growFile {
	g := &growFile{r: r, size: size}
	g.cond = sync.NewCond(&g.mu)
	return g
}

func (g *growFile) grew(n int64) {
	g.mu.Lock()
	g.have += n
	g.mu.Unlock()
	g.cond.Broadcast()
}

func (g *growFile) finish(err error) {
	g.mu.Lock()
	g.done, g.err = true, err
	g.mu.Unlock()
	g.cond.Broadcast()
}

func (g *growFile) waitDone() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	for !g.done {
		g.cond.Wait()
	}
	return g.err
}

func (g *growFile) ReadAt(p []byte, off int64) (int, error) {
	end := off + int64(len(p))
	g.mu.Lock()
	for g.have < end && !g.done {
		g.cond.Wait()
	}
	have, err := g.have, g.err
	g.mu.Unlock()
	if err != nil {
		return 0, err
	}
	if have < end {
		return 0, io.ErrUnexpectedEOF
	}
	return g.r.ReadAt(p, off)
}

// ---------- sending ----------

func supportsChunks(p Peer) bool { return p.Version != "" && newerVersion(p.Version, "2.99") }

func whoFor(to string, peers []Peer) string {
	if to != "all" && len(peers) == 1 {
		return peers[0].Name
	}
	return "Everyone"
}

// sendMessageFile delivers one file message to everyone reachable (peers), keeps it
// waiting for the people in later and for anyone it couldn't reach (see outbox.go),
// and stores it. path is the complete file on disk (for 2.x peers).
func (a *App) sendMessageFile(peers []Peer, later []string, m Message, src fileSrc, path string, quiet bool) (int, string) {
	ctx, cancel := context.WithCancel(context.Background())
	a.mu.Lock()
	a.cancels[m.ID] = cancel
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		delete(a.cancels, m.ID)
		a.mu.Unlock()
		cancel()
	}()

	size := m.FileSize
	wire := m
	wire.SavedAs = "" // the receiver decides where it goes
	meta, _ := json.Marshal(wire)

	// One counter per recipient, so a retry that rewinds doesn't inflate the total.
	progress := make([]int64, len(peers))
	read := func() int64 {
		var n int64
		for i := range progress {
			n += atomic.LoadInt64(&progress[i])
		}
		return n
	}
	finish := func(string) {}
	if !quiet && len(peers) > 0 {
		finish = a.track(transfer{ID: m.ID, Dir: "out", Conv: conversationOf(m, a.cfg.ID), Who: whoFor(m.To, peers), Name: m.File,
			Size: size * int64(len(peers)), FileSize: size}, read)
	}

	var failed []string
	var wg sync.WaitGroup
	var fmu sync.Mutex
	gate := make(chan struct{}, peerGate)
	for i, p := range peers {
		wg.Add(1)
		go func(i int, p Peer) {
			defer wg.Done()
			gate <- struct{}{}
			defer func() { <-gate }()
			if err := a.sendFileOnce(ctx, p, m, meta, src, path, &progress[i]); err != nil {
				if ctx.Err() == nil {
					log.Printf("send %s to %s: %v", m.File, p.Name, err)
				}
				fmu.Lock()
				failed = append(failed, p.ID)
				fmu.Unlock()
			}
		}(i, p)
	}
	wg.Wait()
	// Nothing is kept for later until the whole file is here (it may still be copying in).
	if err := src.waitDone(); err != nil || ctx.Err() != nil {
		a.abortAt(peers, m.ID)
		finish("cancelled")
		return 499, "cancelled"
	}
	if len(peers) > 0 && len(failed) == len(peers) {
		finish("waiting")
	} else {
		finish("done")
	}
	a.enqueue(m, append(failed, later...)...)
	a.store(m)
	return 204, ""
}

// sendFileOnce makes one attempt to get a file to one person.
func (a *App) sendFileOnce(ctx context.Context, p Peer, m Message, meta []byte, src fileSrc, path string, progress *int64) error {
	if supportsChunks(p) {
		return a.sendChunked(ctx, p, meta, m.ID, src, m.FileSize, progress)
	}
	if err := src.waitDone(); err != nil {
		return err
	}
	return a.sendToPeer(p, path, m.FileSize, base64.StdEncoding.EncodeToString(meta), m.ID, progress)
}

// abortAt tells each recipient that a cancelled transfer isn't coming, so it stops
// showing "Receiving" and throws away the pieces it had. Older versions answer 404
// and tidy up by themselves later.
func (a *App) abortAt(peers []Peer, id string) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	for _, p := range peers {
		if !supportsChunks(p) {
			continue
		}
		wg.Add(1)
		go func(p Peer) {
			defer wg.Done()
			u := fmt.Sprintf("http://%s:%d/peer/x/abort?id=%s", p.IP, p.Port, url.QueryEscape(id))
			req, _ := http.NewRequestWithContext(ctx, "POST", u, nil)
			if resp, err := quickHTTP.Do(req); err == nil {
				resp.Body.Close()
			}
		}(p)
	}
	wg.Wait()
}

type xBeginReq struct {
	Msg   json.RawMessage `json:"msg"`
	Size  int64           `json:"size"`
	Chunk int64           `json:"chunk"`
}

// sendChunked sends one file to one v3 peer, resuming from whatever it already has.
func (a *App) sendChunked(ctx context.Context, p Peer, meta []byte, id string, src fileSrc, size int64, progress *int64) error {
	base := fmt.Sprintf("http://%s:%d", p.IP, p.Port)
	var lastErr error
	for round := 0; round < 5; round++ {
		if round > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Duration(round) * 2 * time.Second):
			}
		}
		missing, err := xBegin(ctx, base, meta, size)
		if err != nil {
			if errors.Is(err, errFatal) || ctx.Err() != nil {
				return err
			}
			lastErr = err
			continue
		}
		atomic.StoreInt64(progress, size-missingBytes(missing, size))
		if err := sendPieces(ctx, base, id, src, size, missing, progress); err != nil {
			if errors.Is(err, errFatal) || ctx.Err() != nil {
				return err
			}
			lastErr = err
			continue
		}
		err = xEnd(ctx, base, id)
		if err == nil {
			atomic.StoreInt64(progress, size)
			return nil
		}
		lastErr = err
	}
	return lastErr
}

func chunkLen(i int, size int64) int64 {
	off := int64(i) * chunkSize
	if size-off < chunkSize {
		return size - off
	}
	return chunkSize
}

func missingBytes(missing []int, size int64) int64 {
	var n int64
	for _, i := range missing {
		n += chunkLen(i, size)
	}
	return n
}

func xBegin(ctx context.Context, base string, meta []byte, size int64) ([]int, error) {
	body, _ := json.Marshal(xBeginReq{Msg: meta, Size: size, Chunk: chunkSize})
	req, _ := http.NewRequestWithContext(ctx, "POST", base+"/peer/x/begin", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := quickHTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		err := fmt.Errorf("%d %s", resp.StatusCode, strings.TrimSpace(string(msg)))
		if resp.StatusCode == 507 || resp.StatusCode == 400 || resp.StatusCode == 403 {
			return nil, fmt.Errorf("%w: %v", errFatal, err)
		}
		return nil, err
	}
	var out struct {
		Missing []int `json:"missing"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&out); err != nil {
		return nil, err
	}
	return out.Missing, nil
}

func xEnd(ctx context.Context, base, id string) error {
	req, _ := http.NewRequestWithContext(ctx, "POST", base+"/peer/x/end?id="+url.QueryEscape(id), nil)
	resp, err := quickHTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode >= 300 {
		return fmt.Errorf("finish: status %d", resp.StatusCode)
	}
	return nil
}

// sendPieces pushes the missing pieces over several connections.
func sendPieces(ctx context.Context, base, id string, src fileSrc, size int64, missing []int, progress *int64) error {
	if len(missing) == 0 {
		return nil
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	work := make(chan int, len(missing))
	for _, i := range missing {
		work <- i
	}
	close(work)
	workers := xferWorkers
	if len(missing) < workers {
		workers = len(missing)
	}
	var once sync.Once
	var firstErr error
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			bp := chunkBuf.Get().(*[]byte)
			defer chunkBuf.Put(bp)
			for i := range work {
				if ctx.Err() != nil {
					return
				}
				if err := sendPiece(ctx, base, id, src, size, i, (*bp)[:chunkLen(i, size)], progress); err != nil {
					once.Do(func() { firstErr = err; cancel() })
					return
				}
			}
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return firstErr
	}
	return ctx.Err()
}

func sendPiece(ctx context.Context, base, id string, src fileSrc, size int64, i int, buf []byte, progress *int64) error {
	if n, err := src.ReadAt(buf, int64(i)*chunkSize); n != len(buf) {
		return fmt.Errorf("%w: read: %v", errFatal, err)
	}
	crc := strconv.FormatUint(uint64(crc32.Checksum(buf, crcTable)), 16)
	u := fmt.Sprintf("%s/peer/x/chunk?id=%s&i=%d", base, url.QueryEscape(id), i)
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Duration(attempt*attempt) * 700 * time.Millisecond):
			}
		}
		var sent int64
		req, _ := http.NewRequestWithContext(ctx, "PUT", u, &countingReader{bytes.NewReader(buf), &sent})
		req.ContentLength = int64(len(buf))
		req.Header.Set("X-WildLink-CRC", crc)
		stop := make(chan struct{})
		go func() { // live progress while the piece is in flight
			var shown int64
			t := time.NewTicker(250 * time.Millisecond)
			defer t.Stop()
			for {
				select {
				case <-stop:
					atomic.AddInt64(progress, -shown)
					return
				case <-t.C:
					n := atomic.LoadInt64(&sent)
					atomic.AddInt64(progress, n-shown)
					shown = n
				}
			}
		}()
		resp, err := bulkHTTP.Do(req)
		close(stop)
		if err == nil {
			io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
			resp.Body.Close()
			switch {
			case resp.StatusCode < 300:
				atomic.AddInt64(progress, int64(len(buf)))
				return nil
			case resp.StatusCode == 404: // the receiver restarted: begin again
				return fmt.Errorf("receiver lost the transfer")
			default:
				err = fmt.Errorf("piece %d: status %d", i, resp.StatusCode)
			}
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		lastErr = err
	}
	return lastErr
}

// sendFile keeps a copy in "Sent" (so the sender can preview it) and sends it.
// Used for stickers, GIFs and anything else whose size isn't known up front.
// sticker is "custom" for a user sticker image, "" for a normal file.
func (a *App) sendFile(to, name string, src io.Reader, sticker string) (int, string) {
	name = cleanName(name)
	peers, later, err := a.audience(to)
	if err != nil {
		return 409, err.Error()
	}
	sentDir := filepath.Join(a.dlDir, "Sent")
	os.MkdirAll(sentDir, 0o755)
	keep := uniquePath(sentDir, name)
	out, err := os.Create(keep)
	if err != nil {
		return 500, err.Error()
	}
	bw := bufio.NewWriterSize(out, 1<<20)
	size, err := bigCopy(bw, src)
	if ferr := bw.Flush(); err == nil {
		err = ferr
	}
	out.Close()
	if err != nil {
		os.Remove(keep)
		return 500, err.Error()
	}
	f, err := os.Open(keep)
	if err != nil {
		return 500, err.Error()
	}
	defer f.Close()
	m := a.newMessage(to)
	m.File, m.FileSize, m.Sticker = name, size, sticker
	m.SavedAs = "Sent/" + filepath.Base(keep)
	code, msg := a.sendMessageFile(peers, later, m, plainSrc{f}, keep, sticker != "")
	if code >= 300 {
		os.Remove(keep)
	}
	return code, msg
}

// handleSendFile receives a file the person dropped into the window. With its size
// known, pieces start going out while the rest is still being copied in.
func (a *App) handleSendFile(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	size, err := strconv.ParseInt(q.Get("size"), 10, 64)
	if err != nil || size < 0 || (r.ContentLength >= 0 && r.ContentLength != size) {
		code, msg := a.sendFile(q.Get("to"), q.Get("name"), r.Body, "")
		reply(w, code, msg)
		return
	}
	to, name := q.Get("to"), cleanName(q.Get("name"))
	peers, later, err := a.audience(to)
	if err != nil {
		reply(w, 409, err.Error())
		return
	}
	sentDir := filepath.Join(a.dlDir, "Sent")
	os.MkdirAll(sentDir, 0o755)
	keep := uniquePath(sentDir, name)
	out, err := os.Create(keep)
	if err != nil {
		reply(w, 500, err.Error())
		return
	}
	rd, err := os.Open(keep)
	if err != nil {
		out.Close()
		reply(w, 500, err.Error())
		return
	}
	g := newGrowFile(rd, size)
	m := a.newMessage(to)
	m.File, m.FileSize, m.SavedAs = name, size, "Sent/"+filepath.Base(keep)
	type result struct {
		code int
		msg  string
	}
	done := make(chan result, 1)
	go func() {
		c, s := a.sendMessageFile(peers, later, m, g, keep, false)
		done <- result{c, s}
	}()

	bp := copyBuf.Get().(*[]byte)
	var copied int64
	var cerr error
	for {
		n, rerr := r.Body.Read(*bp)
		if n > 0 {
			if _, werr := out.Write((*bp)[:n]); werr != nil {
				cerr = werr
				break
			}
			copied += int64(n)
			g.grew(int64(n))
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			cerr = rerr
			break
		}
	}
	copyBuf.Put(bp)
	if err := out.Close(); cerr == nil {
		cerr = err
	}
	if cerr == nil && copied != size {
		cerr = io.ErrUnexpectedEOF
	}
	if cerr != nil {
		g.finish(cerr)
		a.cancelTransfer(m.ID)
	} else {
		g.finish(nil)
	}
	res := <-done
	rd.Close()
	if cerr != nil || res.code >= 300 {
		os.Remove(keep)
	}
	if cerr != nil {
		reply(w, 500, "couldn't read the file: "+cerr.Error())
		return
	}
	reply(w, res.code, res.msg)
}

// handleSendPaths sends files straight from where they are on this computer (picked
// with the native dialog): no copy is made, and sending starts at once. It returns
// immediately; progress and problems arrive as events.
func (a *App) handleSendPaths(w http.ResponseWriter, r *http.Request) {
	var req struct {
		To    string   `json:"to"`
		Paths []string `json:"paths"`
	}
	if json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req) != nil || len(req.Paths) == 0 {
		http.Error(w, "no files", 400)
		return
	}
	if _, _, err := a.audience(req.To); err != nil {
		reply(w, 409, err.Error())
		return
	}
	type item struct {
		path string
		size int64
	}
	var items []item
	for _, p := range req.Paths {
		st, err := os.Stat(p)
		if err != nil || !st.Mode().IsRegular() {
			http.Error(w, "can't read "+filepath.Base(p), 400)
			return
		}
		items = append(items, item{p, st.Size()})
	}
	w.WriteHeader(202)
	go func() {
		for _, it := range items {
			f, err := os.Open(it.path)
			if err != nil {
				a.publish(map[string]any{"type": "toast", "text": "Couldn't open " + filepath.Base(it.path)})
				continue
			}
			m := a.newMessage(req.To)
			m.File, m.FileSize, m.SavedAs = cleanName(filepath.Base(it.path)), it.size, "@ref:"+m.ID
			a.addRef(m.ID, it.path)
			peers, later, _ := a.audience(req.To) // asked per file: someone may have come or gone
			code, msg := a.sendMessageFile(peers, later, m, plainSrc{f}, it.path, false)
			f.Close()
			if code >= 300 {
				a.dropRef(m.ID)
				if code != 499 {
					a.publish(map[string]any{"type": "toast", "text": msg})
				}
			}
		}
	}()
}

func (a *App) cancelTransfer(id string) bool {
	a.mu.Lock()
	c := a.cancels[id]
	a.mu.Unlock()
	if c != nil {
		c()
	}
	return c != nil
}

func (a *App) handleCancel(w http.ResponseWriter, r *http.Request) {
	var req struct{ ID string }
	json.NewDecoder(r.Body).Decode(&req)
	if !a.cancelTransfer(req.ID) {
		http.Error(w, "that transfer has already finished", 404)
		return
	}
	w.WriteHeader(204)
}

// ---------- files sent without a copy ----------

func (a *App) loadRefs() {
	b, err := os.ReadFile(filepath.Join(a.dataDir, "sent-files.json"))
	if err == nil {
		json.Unmarshal(b, &a.refs)
	}
	if a.refs == nil {
		a.refs = map[string]string{}
	}
}

func (a *App) saveRefsLocked() {
	b, _ := json.Marshal(a.refs)
	os.WriteFile(filepath.Join(a.dataDir, "sent-files.json"), b, 0o644)
}

func (a *App) addRef(id, path string) {
	a.mu.Lock()
	a.refs[id] = path
	if len(a.refs) > 20000 { // keep only references still in the history
		live := map[string]bool{}
		for _, m := range a.history {
			live[m.ID] = true
		}
		for k := range a.refs {
			if !live[k] && k != id {
				delete(a.refs, k)
			}
		}
	}
	a.saveRefsLocked()
	a.mu.Unlock()
}

func (a *App) dropRef(id string) {
	a.mu.Lock()
	delete(a.refs, id)
	a.saveRefsLocked()
	a.mu.Unlock()
}

// ---------- receiving (chunked) ----------

type rxState struct {
	mu      sync.Mutex
	m       Message
	size    int64
	n       int
	have    []bool
	count   int
	dirty   int
	f       *os.File
	part    string
	destDir string
	got     int64 // bytes received, for progress (atomic)
	touched time.Time
	finish  func(string)
	saved   time.Time
	closed  bool // cancelled by the sender: the file is shut and its pieces are gone
}

func (st *rxState) missing() []int {
	out := []int{}
	for i, h := range st.have {
		if !h {
			out = append(out, i)
		}
	}
	return out
}

// saveMapLocked records which pieces have arrived, so a restart can resume.
func (st *rxState) saveMapLocked() {
	b := make([]byte, 0, len(st.have)+40)
	b = append(b, fmt.Sprintf("WLMAP %d %d\n", st.size, chunkSize)...)
	for _, h := range st.have {
		if h {
			b = append(b, '1')
		} else {
			b = append(b, '0')
		}
	}
	os.WriteFile(st.part+".map", b, 0o644)
	markHidden(st.part + ".map")
	st.dirty, st.saved = 0, time.Now()
}

func loadMap(path string, size int64, n int) []bool {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	nl := bytes.IndexByte(b, '\n')
	if nl < 0 || string(b[:nl]) != fmt.Sprintf("WLMAP %d %d", size, chunkSize) || len(b)-nl-1 != n {
		return nil
	}
	have := make([]bool, n)
	for i, c := range b[nl+1:] {
		have[i] = c == '1'
	}
	return have
}

func (a *App) handleXBegin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", 405)
		return
	}
	var req xBeginReq
	var m Message
	if json.NewDecoder(io.LimitReader(r.Body, 256<<10)).Decode(&req) != nil || json.Unmarshal(req.Msg, &m) != nil ||
		m.ID == "" || m.File == "" || req.Size < 0 || req.Chunk != chunkSize {
		http.Error(w, "bad transfer request", 400)
		return
	}
	m.File, m.SavedAs = cleanName(m.File), ""
	a.noteSender(r, m)

	a.mu.Lock()
	st := a.rx[m.ID]
	have := st == nil && a.seen[m.ID]
	a.mu.Unlock()
	if have { // a second delivery of a file that already arrived
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"missing": []int{}})
		return
	}
	if st == nil {
		var err error
		if st, err = a.openRx(m, req.Size); err != nil {
			code := 500
			if strings.Contains(err.Error(), "disk space") {
				code = 507
			}
			http.Error(w, err.Error(), code)
			return
		}
	}
	st.mu.Lock()
	st.touched = time.Now()
	missing := st.missing()
	st.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"missing": missing})
}

func (a *App) openRx(m Message, size int64) (*rxState, error) {
	destDir := a.dlDir
	if m.Sticker != "" {
		destDir = filepath.Join(a.dlDir, "Stickers")
	}
	os.MkdirAll(destDir, 0o755)
	part := a.partPath(destDir, m.ID)
	n := int((size + chunkSize - 1) / chunkSize)
	have := loadMap(part+".map", size, n)
	if st, err := os.Stat(part); err != nil || st.Size() != size {
		have = nil
	}
	need := size
	if have != nil {
		for i, h := range have {
			if h {
				need -= chunkLen(i, size)
			}
		}
	}
	if free := freeSpace(destDir); free > 0 && need+(200<<20) > free {
		return nil, errors.New("not enough free disk space for this file")
	}
	f, err := os.OpenFile(part, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	markHidden(part)
	if have == nil {
		have = make([]bool, n)
		if err := f.Truncate(size); err != nil {
			f.Close()
			return nil, err
		}
	}
	st := &rxState{m: m, size: size, n: n, have: have, f: f, part: part, destDir: destDir, touched: time.Now(), finish: func(string) {}}
	for i, h := range have {
		if h {
			st.count++
			st.got += chunkLen(i, size)
		}
	}
	st.saveMapLocked()

	a.mu.Lock()
	if existing := a.rx[m.ID]; existing != nil { // lost a race with a parallel begin
		a.mu.Unlock()
		f.Close()
		return existing, nil
	}
	a.rx[m.ID] = st
	a.mu.Unlock()
	if m.Sticker == "" {
		st.finish = a.track(transfer{ID: m.ID, Dir: "in", Conv: conversationOf(m, a.cfg.ID), Who: m.FromName, Name: m.File, Size: size, FileSize: size},
			func() int64 { return atomic.LoadInt64(&st.got) })
	}
	return st, nil
}

func (a *App) handleXChunk(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPut {
		http.Error(w, "PUT only", 405)
		return
	}
	q := r.URL.Query()
	a.mu.Lock()
	st := a.rx[q.Get("id")]
	a.mu.Unlock()
	if st == nil {
		http.Error(w, "unknown transfer", 404)
		return
	}
	i, err := strconv.Atoi(q.Get("i"))
	if err != nil || i < 0 || i >= st.n {
		http.Error(w, "bad piece", 400)
		return
	}
	want := chunkLen(i, st.size)
	if r.ContentLength != want {
		http.Error(w, "bad piece length", 400)
		return
	}
	bp := chunkBuf.Get().(*[]byte)
	defer chunkBuf.Put(bp)
	buf := (*bp)[:want]
	var got int64
	_, err = io.ReadFull(&countingReader{r.Body, &got}, buf)
	atomic.AddInt64(&st.got, got)
	undo := func() { atomic.AddInt64(&st.got, -got) }
	if err != nil {
		undo()
		http.Error(w, "piece interrupted", 400)
		return
	}
	if strconv.FormatUint(uint64(crc32.Checksum(buf, crcTable)), 16) != r.Header.Get("X-WildLink-CRC") {
		undo()
		http.Error(w, "piece damaged in transit", 422)
		return
	}
	if _, err := st.f.WriteAt(buf, int64(i)*chunkSize); err != nil {
		undo()
		http.Error(w, err.Error(), 500)
		return
	}
	st.mu.Lock()
	if st.closed {
		st.mu.Unlock()
		http.Error(w, "transfer cancelled", 410)
		return
	}
	if st.have[i] {
		undo() // a retry of a piece we already had
	} else {
		st.have[i] = true
		st.count++
		st.dirty++
		if st.dirty >= 16 || time.Since(st.saved) > 2*time.Second {
			st.saveMapLocked()
		}
	}
	st.touched = time.Now()
	st.mu.Unlock()
	w.WriteHeader(204)
}

func (a *App) handleXEnd(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", 405)
		return
	}
	id := r.URL.Query().Get("id")
	a.mu.Lock()
	st := a.rx[id]
	have := st == nil && a.seen[id]
	a.mu.Unlock()
	if have {
		w.WriteHeader(204)
		return
	}
	if st == nil {
		http.Error(w, "unknown transfer", 404)
		return
	}
	st.mu.Lock()
	if st.closed {
		st.mu.Unlock()
		http.Error(w, "transfer cancelled", 410)
		return
	}
	if st.count < st.n {
		missing := st.missing()
		st.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(409)
		json.NewEncoder(w).Encode(map[string]any{"missing": missing})
		return
	}
	st.closed = true
	err := st.f.Close()
	a.mu.Lock()
	delete(a.rx, id)
	a.mu.Unlock()
	dest := uniquePath(st.destDir, st.m.File)
	if err == nil {
		err = os.Rename(st.part, dest)
	}
	st.mu.Unlock()
	if err != nil {
		st.finish("failed")
		os.Remove(st.part)
		os.Remove(st.part + ".map")
		http.Error(w, err.Error(), 500)
		return
	}
	os.Remove(st.part + ".map")
	setVisible(dest)
	st.finish("done")
	m := st.m
	rel, _ := filepath.Rel(a.dlDir, dest)
	m.FileSize, m.SavedAs = st.size, filepath.ToSlash(rel)
	a.noteSender(r, m)
	a.store(m)
	w.WriteHeader(204)
}

// handleXAbort: the sender cancelled. Stop waiting, and remove what had arrived.
func (a *App) handleXAbort(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", 405)
		return
	}
	id := r.URL.Query().Get("id")
	a.mu.Lock()
	st := a.rx[id]
	delete(a.rx, id)
	a.mu.Unlock()
	if st == nil {
		http.Error(w, "unknown transfer", 404)
		return
	}
	st.mu.Lock()
	if st.closed { // it finished, or was swept, a moment earlier
		st.mu.Unlock()
		w.WriteHeader(204)
		return
	}
	st.closed = true
	st.f.Close()
	os.Remove(st.part)
	os.Remove(st.part + ".map")
	st.mu.Unlock()
	st.finish("cancelled")
	w.WriteHeader(204)
}

// rxSweeper closes transfers whose sender went away (their pieces stay on disk for a
// day, so the sender can still resume).
func (a *App) rxSweeper() {
	for {
		time.Sleep(time.Minute)
		var stale []*rxState
		a.mu.Lock()
		for id, st := range a.rx {
			st.mu.Lock()
			idle := time.Since(st.touched) > 10*time.Minute
			st.mu.Unlock()
			if idle {
				stale = append(stale, st)
				delete(a.rx, id)
			}
		}
		a.mu.Unlock()
		for _, st := range stale {
			st.mu.Lock()
			was := st.closed
			if !was {
				st.saveMapLocked()
				st.f.Close()
				st.closed = true
			}
			st.mu.Unlock()
			if !was {
				st.finish("failed")
			}
		}
	}
}

// ---------- 2.x protocol and shared helpers (unchanged) ----------

type transfer struct {
	Type     string `json:"type"`
	ID       string `json:"id"`
	Dir      string `json:"dir"` // "in" or "out"
	Who      string `json:"who"`
	Conv     string `json:"conv"` // the chat it belongs to: "all" or the other person's id
	Name     string `json:"name"`
	Size     int64  `json:"size"` // total bytes to move (file size × recipients)
	FileSize int64  `json:"fileSize"`
	Done     int64  `json:"done"`
	Rate     int64  `json:"rate"`  // bytes per second, smoothed
	ETA      int64  `json:"eta"`   // seconds remaining, -1 when unknown
	State    string `json:"state"` // active, done, failed
}

// sendToPeer uploads the file, retrying on network trouble and picking up where it
// left off rather than starting a half-finished transfer again.
func (a *App) sendToPeer(p Peer, path string, size int64, metaHdr, msgID string, progress *int64) error {
	var lastErr error
	var offset int64
	for attempt := 0; attempt < 4; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Duration(attempt) * 2 * time.Second)
			if n, err := peerOffset(p, msgID); err == nil && n >= 0 && n <= size {
				offset = n
			} else {
				offset = 0
			}
		}
		atomic.StoreInt64(progress, offset)
		resume, err := a.sendChunk(p, path, offset, size, metaHdr, progress)
		if err == nil {
			return nil
		}
		lastErr = err
		if resume >= 0 && resume <= size { // receiver told us exactly where to continue
			offset = resume
		}
	}
	return lastErr
}

// sendChunk sends everything from offset onwards. The second return value is the
// offset the receiver wants next, or -1 if it didn't say.
func (a *App) sendChunk(p Peer, path string, offset, size int64, metaHdr string, progress *int64) (int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return -1, err
	}
	defer f.Close()
	if offset > 0 {
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			return -1, err
		}
	}
	req, err := http.NewRequest("POST", fmt.Sprintf("http://%s:%d/peer/file", p.IP, p.Port),
		&countingReader{bufio.NewReaderSize(f, 1<<20), progress})
	if err != nil {
		return -1, err
	}
	req.ContentLength = size - offset
	req.Header.Set("X-WildLink-Meta", metaHdr)
	req.Header.Set("X-WildLink-Offset", fmt.Sprint(offset))
	resp, err := bulkHTTP.Do(req)
	if err != nil {
		return -1, err
	}
	defer func() {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10)) // drain so the connection is reused
		resp.Body.Close()
	}()
	if resp.StatusCode < 300 {
		return -1, nil
	}
	want := int64(-1)
	if h := resp.Header.Get("X-WildLink-Offset"); h != "" {
		fmt.Sscanf(h, "%d", &want)
	}
	return want, fmt.Errorf("status %d", resp.StatusCode)
}

// peerOffset asks a colleague how much of this file they already received.
func peerOffset(p Peer, msgID string) (int64, error) {
	resp, err := quickHTTP.Get(fmt.Sprintf("http://%s:%d/peer/file/offset?id=%s", p.IP, p.Port, url.QueryEscape(msgID)))
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	var out struct{ Offset int64 }
	if json.NewDecoder(io.LimitReader(resp.Body, 1<<10)).Decode(&out) != nil {
		return 0, fmt.Errorf("bad reply")
	}
	return out.Offset, nil
}

// partPrefix starts the name of a transfer that hasn't finished.
const partPrefix = ".wildlink-part-"

func (a *App) partPath(destDir, msgID string) string {
	return filepath.Join(destDir, partPrefix+cleanName(msgID))
}

// handlePeerFileOffset tells a sender how much of a part-finished file we already have.
func (a *App) handlePeerFileOffset(w http.ResponseWriter, r *http.Request) {
	var n int64
	for _, dir := range []string{a.dlDir, filepath.Join(a.dlDir, "Stickers")} {
		if st, err := os.Stat(a.partPath(dir, r.URL.Query().Get("id"))); err == nil {
			n = st.Size()
			break
		}
	}
	json.NewEncoder(w).Encode(map[string]int64{"offset": n})
}

func (a *App) handlePeerFile(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", 405)
		return
	}
	raw, err := base64.StdEncoding.DecodeString(r.Header.Get("X-WildLink-Meta"))
	var m Message
	if err != nil || json.Unmarshal(raw, &m) != nil || m.ID == "" || m.File == "" {
		http.Error(w, "bad file metadata", 400)
		return
	}
	m.File = cleanName(m.File)
	destDir := a.dlDir
	if m.Sticker != "" {
		destDir = filepath.Join(a.dlDir, "Stickers")
	}
	os.MkdirAll(destDir, 0o755)

	total := m.FileSize
	if total <= 0 {
		total = r.ContentLength
	}
	if free := freeSpace(destDir); free > 0 && total > 0 && total+(100<<20) > free {
		http.Error(w, "not enough free disk space for this file", 507)
		return
	}

	part := a.partPath(destDir, m.ID)
	var offset int64
	fmt.Sscanf(r.Header.Get("X-WildLink-Offset"), "%d", &offset)
	have := int64(0)
	if st, err := os.Stat(part); err == nil {
		have = st.Size()
	}
	if offset != have { // out of step: tell the sender exactly where to continue from
		w.Header().Set("X-WildLink-Offset", fmt.Sprint(have))
		http.Error(w, "resume from a different offset", 409)
		return
	}
	f, err := os.OpenFile(part, os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	markHidden(part)
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		f.Close()
		http.Error(w, err.Error(), 500)
		return
	}

	got := offset
	finish := func(string) {}
	if m.Sticker == "" {
		finish = a.track(transfer{ID: m.ID, Dir: "in", Conv: conversationOf(m, a.cfg.ID), Who: m.FromName, Name: m.File, Size: total, FileSize: total},
			func() int64 { return atomic.LoadInt64(&got) })
	}
	bw := bufio.NewWriterSize(f, 1<<20)
	n, err := bigCopy(bw, &countingReader{r.Body, &got})
	flushErr := bw.Flush()
	f.Close()
	if err != nil || flushErr != nil {
		// Keep what arrived: the sender picks up from here on its next attempt.
		finish("failed")
		http.Error(w, "transfer interrupted", 500)
		return
	}
	if total > 0 && offset+n < total {
		finish("failed")
		http.Error(w, "transfer incomplete", 500)
		return
	}

	dest := uniquePath(destDir, m.File)
	if err := os.Rename(part, dest); err != nil {
		finish("failed")
		os.Remove(part)
		http.Error(w, err.Error(), 500)
		return
	}
	setVisible(dest)
	finish("done")
	rel, _ := filepath.Rel(a.dlDir, dest)
	m.FileSize, m.SavedAs = offset+n, filepath.ToSlash(rel)
	a.noteSender(r, m)
	a.store(m)
	w.WriteHeader(204)
}

// sweepParts clears part-finished transfers that nobody came back for.
func (a *App) sweepParts() {
	for _, dir := range []string{a.dlDir, filepath.Join(a.dlDir, "Stickers")} {
		ents, _ := os.ReadDir(dir)
		for _, e := range ents {
			if !strings.HasPrefix(e.Name(), ".wildlink-part-") {
				continue
			}
			if info, err := e.Info(); err == nil && time.Since(info.ModTime()) > 24*time.Hour {
				os.Remove(filepath.Join(dir, e.Name()))
			}
		}
	}
}

// bigCopy is io.Copy with a 1 MB buffer.
func bigCopy(dst io.Writer, src io.Reader) (int64, error) {
	b := copyBuf.Get().(*[]byte)
	defer copyBuf.Put(b)
	return io.CopyBuffer(struct{ io.Writer }{dst}, struct{ io.Reader }{src}, *b)
}

func (c *countingReader) Read(b []byte) (int, error) {
	n, err := c.r.Read(b)
	atomic.AddInt64(c.n, int64(n))
	return n, err
}

// track pushes progress for a file transfer to the UI until the returned func is called.
func (a *App) track(t transfer, read func() int64) func(state string) {
	t.Type, t.State, t.ETA = "transfer", "active", -1
	quit := make(chan struct{})
	a.publish(t)
	go func() {
		tk := time.NewTicker(500 * time.Millisecond)
		defer tk.Stop()
		last, lastAt, rate := read(), time.Now(), 0.0
		for {
			select {
			case <-quit:
				return
			case now := <-tk.C:
				n := read()
				if secs := now.Sub(lastAt).Seconds(); secs > 0 {
					sample := float64(n-last) / secs
					if rate == 0 {
						rate = sample
					} else {
						rate = rate*0.6 + sample*0.4 // smooth out bursts
					}
				}
				last, lastAt = n, now
				t.Done, t.Rate, t.ETA = n, int64(rate), -1
				if rate > 1 && t.Size > n {
					t.ETA = int64(float64(t.Size-n) / rate)
				}
				a.publish(t)
			}
		}
	}()
	return func(state string) {
		close(quit)
		t.Done, t.State, t.ETA = read(), state, 0
		a.publish(t)
	}
}

type countingReader struct {
	r io.Reader
	n *int64
}
