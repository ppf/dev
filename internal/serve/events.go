package serve

import (
	"fmt"
	"log"
	"net/http"
	"sync"
	"time"
)

var (
	// checkEvery is how often the board is read while a stream is open: the sidebars read it every 2 s.
	checkEvery = time.Second
	// beatEvery is how often a stream says it is alive (the page takes one quiet for 40 s as dropped) and checks the
	// Guard again, so an unpaired phone's stream ends.
	beatEvery = 15 * time.Second
)

// writeWait bounds each write on a stream, in place of the server's WriteTimeout, which would end it.
const writeWait = 10 * time.Second

type streamTags struct {
	board   string
	manager string
}

// watch shares one board read among the open streams, made only while one is open; each stream gets the board's
// ETag when it changes ("" while it can't be read), plus manager stream invalidation ticks while a manager stream is open.
type watch struct {
	read       func() (board, string, error)
	mgrVersion func() string
	mu         sync.Mutex
	subs       map[chan streamTags]bool // true: wants manager ticks
	mgrSubs    int
	running    bool
	cur        streamTags
}

func newWatch(read func() (board, string, error), mgrVersion func() string) *watch {
	return &watch{read: read, mgrVersion: mgrVersion, subs: map[chan streamTags]bool{}}
}

func (w *watch) notifyLocked() {
	for ch := range w.subs {
		select { // only the latest counts
		case <-ch:
		default:
		}
		ch <- w.cur
	}
}

// subscribe gives a stream the current tags now, then each change; the func ends it.
// Manager state is read only when wantManager is true.
func (w *watch) subscribe(wantManager bool) (<-chan streamTags, func()) {
	ch := make(chan streamTags, 1)
	w.mu.Lock()
	startRun := !w.running
	if startRun {
		w.running = true
	}
	needMgr := wantManager && w.mgrSubs == 0
	if wantManager {
		w.mgrSubs++
	}
	if startRun || needMgr {
		// Unlocked: a slow board or manager read mustn't hold up the other streams
		w.mu.Unlock()
		var board, mgr string
		if startRun {
			board = w.etag("")
		}
		if needMgr {
			mgr = w.mver()
		}
		w.mu.Lock()
		if startRun {
			w.cur.board = board
		}
		if needMgr {
			w.cur.manager = mgr
		}
		w.notifyLocked()
		if startRun {
			go w.run()
		}
	}
	w.subs[ch] = wantManager
	ch <- w.cur
	w.mu.Unlock()
	return ch, func() {
		w.mu.Lock()
		if mgr, ok := w.subs[ch]; ok {
			if mgr {
				w.mgrSubs--
				if w.mgrSubs == 0 {
					w.cur.manager = ""
				}
			}
			delete(w.subs, ch)
		}
		w.mu.Unlock()
	}
}

func (w *watch) run() {
	t := time.NewTicker(checkEvery)
	defer t.Stop()
	for range t.C {
		w.mu.Lock()
		if len(w.subs) == 0 {
			w.running = false
			w.cur = streamTags{}
			w.mu.Unlock()
			return
		}
		was := w.cur
		needMgr := w.mgrSubs > 0
		w.mu.Unlock()
		board := w.etag(was.board)
		var mgr string
		if needMgr {
			mgr = w.mver()
		}
		w.mu.Lock()
		next := w.cur
		next.board = board
		if needMgr {
			if w.mgrSubs > 0 {
				next.manager = mgr
			} else {
				next.manager = ""
			}
		}
		if next != w.cur {
			w.cur = next
			w.notifyLocked()
		}
		w.mu.Unlock()
	}
}

func (w *watch) mver() string {
	if w.mgrVersion == nil {
		return ""
	}
	return w.mgrVersion()
}

// etag is the board's ETag, "" when it can't be read: logged once, when it was readable before (was).
func (w *watch) etag(was string) string {
	_, tag, err := w.read()
	if err != nil && was != "" {
		log.Printf("dev serve: %v", err)
	}
	return tag
}

// events is GET /v1/events, a server-sent event stream: "board" with the board's ETag at once and on each change,
// "manager" tick when manager stream version changes, and "ping" every beatEvery. It ends when the Guard refuses it (a session gone) or the server shuts down (the request's
// context).
func (cfg Config) events(wt *watch) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rc := http.NewResponseController(w)
		send := func(event, data string) bool {
			_ = rc.SetWriteDeadline(time.Now().Add(writeWait))
			if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, data); err != nil {
				return false
			}
			return rc.Flush() == nil
		}
		wantManager := r.URL.Query().Get("manager") == "1"
		ch, done := wt.subscribe(wantManager)
		defer done()
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		beat := time.NewTicker(beatEvery)
		defer beat.Stop()
		var last streamTags
		first := true
		for {
			select {
			case <-r.Context().Done():
				return
			case cur := <-ch:
				if first || cur.board != last.board {
					if !send("board", cur.board) {
						return
					}
				}
				if wantManager && cur.manager != "" && (first || cur.manager != last.manager) {
					if !send("manager", cur.manager) {
						return
					}
				}
				last = cur
				first = false
			case <-beat.C:
				if !cfg.paired(r) || !send("ping", "") {
					return
				}
			}
		}
	})
}

// paired is whether r still passes the Guard.
func (cfg Config) paired(r *http.Request) bool {
	ok := false
	cfg.Guard(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { ok = true })).ServeHTTP(discard{}, r)
	return ok
}

// discard is a ResponseWriter that keeps nothing.
type discard struct{}

func (discard) Header() http.Header         { return http.Header{} }
func (discard) Write(b []byte) (int, error) { return len(b), nil }
func (discard) WriteHeader(int)             {}
