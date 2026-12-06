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
// ETag when it changes ("" while it can't be read), plus optional manager stream invalidation ticks.
type watch struct {
	read       func() (board, string, error)
	mgrVersion func() string
	mu         sync.Mutex
	subs       map[chan streamTags]struct{}
	running    bool
	cur        streamTags
}

func newWatch(read func() (board, string, error), mgrVersion func() string) *watch {
	return &watch{read: read, mgrVersion: mgrVersion, subs: map[chan streamTags]struct{}{}}
}

// subscribe gives a stream the current tags now, then each change; the func ends it.
func (w *watch) subscribe() (<-chan streamTags, func()) {
	ch := make(chan streamTags, 1)
	w.mu.Lock()
	if !w.running {
		w.running = true
		// Unlocked: a slow board read mustn't hold up the other streams
		w.mu.Unlock()
		cur := streamTags{board: w.etag(""), manager: w.mver()}
		w.mu.Lock()
		w.cur = cur
		for sub := range w.subs {
			select {
			case <-sub:
			default:
			}
			sub <- cur
		}
		go w.run()
	}
	w.subs[ch] = struct{}{}
	ch <- w.cur
	w.mu.Unlock()
	return ch, func() {
		w.mu.Lock()
		delete(w.subs, ch)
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
			w.mu.Unlock()
			return
		}
		was := w.cur
		w.mu.Unlock()
		cur := streamTags{board: w.etag(was.board), manager: w.mver()}
		w.mu.Lock()
		if cur != w.cur {
			w.cur = cur
			for ch := range w.subs {
				select { // only the latest counts
				case <-ch:
				default:
				}
				ch <- cur
			}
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
		ch, done := wt.subscribe()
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
				if cur.manager != "" && (first || cur.manager != last.manager) {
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
