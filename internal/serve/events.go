package serve

import (
	"fmt"
	"log"
	"net/http"
	"sync"
	"time"
)

var (
	// checkEvery is how often the board, and the manager state, is read while a stream wants it: the sidebars read the
	// board every 2 s.
	checkEvery = time.Second
	// beatEvery is how often a stream says it is alive (the page takes one quiet for 40 s as dropped) and checks the
	// Guard again, so an unpaired device's stream ends.
	beatEvery = 15 * time.Second
)

// writeWait bounds each write on a stream, in place of the server's WriteTimeout, which would end it.
const writeWait = 10 * time.Second

// watch shares one read among the open streams, made only while one is open; each stream gets its tag when it changes.
type watch struct {
	read    func(was string) string // was: the tag before, "" at the start
	mu      sync.Mutex
	subs    map[chan string]struct{}
	running bool
	cur     string
}

func newWatch(read func(was string) string) *watch {
	return &watch{read: read, subs: map[chan string]struct{}{}}
}

// subscribe gives a stream the current tag now, then each change; the func ends it.
func (w *watch) subscribe() (<-chan string, func()) {
	ch := make(chan string, 1)
	w.mu.Lock()
	if !w.running {
		w.running = true
		// Unlocked: a slow read mustn't hold up the other streams
		w.mu.Unlock()
		cur := w.read("")
		w.mu.Lock()
		w.publish(cur)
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

// publish makes cur the current tag and gives it to each stream; w.mu is held.
func (w *watch) publish(cur string) {
	w.cur = cur
	for ch := range w.subs {
		select { // only the latest counts
		case <-ch:
		default:
		}
		ch <- cur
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
		cur := w.read(was)
		w.mu.Lock()
		if cur != w.cur {
			w.publish(cur)
		}
		w.mu.Unlock()
	}
}

// boardTag is the board's ETag, "" when it can't be read: logged once, when it was readable before (was).
func (cfg Config) boardTag(was string) string {
	_, tag, err := cfg.read()
	if err != nil && was != "" {
		log.Printf("dev serve: %v", err)
	}
	return tag
}

// events is GET /v1/events, a server-sent event stream: "board" with the board's ETag at once and on each change,
// "manager" with the manager's stream version likewise (none while it can't be read), also when the device gets or loses
// the right to answer prompts, and "ping" every beatEvery.
// ?manager=0 (the board page) leaves "manager" out, and its state unbuilt. It ends when the Guard refuses it (a session
// gone) or the server shuts down (the request's context).
func (cfg Config) events() http.Handler {
	boards := newWatch(cfg.boardTag)
	managers := newWatch(func(string) string { return cfg.managerVersion() })
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rc := http.NewResponseController(w)
		send := func(event, data string) bool {
			_ = rc.SetWriteDeadline(time.Now().Add(writeWait))
			if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, data); err != nil {
				return false
			}
			return rc.Flush() == nil
		}
		board, done := boards.subscribe()
		defer done()
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		lastBoard := <-board
		if !send("board", lastBoard) { // before the manager state, which may take long to build
			return
		}
		var manager <-chan string
		// Opt-out: manager pages, also ones loaded before the parameter existed, ask for plain /v1/events
		if r.URL.Query().Get("manager") != "0" {
			ch, done := managers.subscribe()
			defer done()
			manager = ch
		}
		beat := time.NewTicker(beatEvery)
		defer beat.Stop()
		var lastManager string
		right := func() string {
			if cfg.MayAnswerDialogs != nil && cfg.MayAnswerDialogs(r) {
				return "+answers"
			}
			return ""
		}
		lastRight := right()
		for {
			select {
			case <-r.Context().Done():
				return
			case tag := <-board:
				if tag != lastBoard && !send("board", tag) {
					return
				}
				lastBoard = tag
			case tag := <-manager:
				if tag != "" && tag != lastManager && !send("manager", tag+lastRight) {
					return
				}
				lastManager = tag
			case <-beat.C:
				if !cfg.paired(r) || !send("ping", "") {
					return
				}
				if now := right(); now != lastRight && lastManager != "" {
					if !send("manager", lastManager+now) {
						return
					}
					lastRight = now
				}
			}
		}
	})
}

// paired is whether r still passes the Guard.
func (cfg Config) paired(r *http.Request) bool { return passes(cfg.Guard, r) }

// passes is whether guard lets r through.
func passes(guard func(http.Handler) http.Handler, r *http.Request) bool {
	ok := false
	guard(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { ok = true })).ServeHTTP(discard{}, r)
	return ok
}

// discard is a ResponseWriter that keeps nothing.
type discard struct{}

func (discard) Header() http.Header         { return http.Header{} }
func (discard) Write(b []byte) (int, error) { return len(b), nil }
func (discard) WriteHeader(int)             {}
