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

// watch shares one read among the open streams, made only while one is open; each stream gets its value when it changes.
type watch[T comparable] struct {
	read    func(was T) T // was: the value before, zero at the start
	mu      sync.Mutex
	subs    map[chan T]struct{}
	running bool
	seeded  chan struct{}
	cur     T
}

func newWatch[T comparable](read func(was T) T) *watch[T] {
	return &watch[T]{read: read, subs: map[chan T]struct{}{}}
}

// subscribe gives a stream the current value now, then each change; the func ends it.
func (w *watch[T]) subscribe() (<-chan T, func()) {
	ch := make(chan T, 1)
	w.mu.Lock()
	for {
		if !w.running {
			w.running = true
			seeded := make(chan struct{})
			w.seeded = seeded
			// Unlocked: a slow read mustn't hold up the other streams
			w.mu.Unlock()
			var zero T
			cur := w.read(zero)
			w.mu.Lock()
			w.publish(cur)
			w.seeded = nil
			close(seeded)
			go w.run()
			break
		}
		if w.seeded == nil {
			break
		}
		seeded := w.seeded
		w.mu.Unlock()
		<-seeded
		w.mu.Lock()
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

// publish makes cur the current value and gives it to each stream; w.mu is held.
func (w *watch[T]) publish(cur T) {
	w.cur = cur
	for ch := range w.subs {
		select { // only the latest counts
		case <-ch:
		default:
		}
		ch <- cur
	}
}

func (w *watch[T]) run() {
	t := time.NewTicker(checkEvery)
	defer t.Stop()
	for range t.C {
		w.mu.Lock()
		if len(w.subs) == 0 {
			w.running = false
			var zero T
			w.cur = zero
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

type boardTags struct {
	full         string
	fullRate     string
	stripped     string
	strippedRate string
}

// boardTag returns the permission-variant board ETags (manager/stripped x may_rate), zero when unreadable (logged once).
func (cfg Config) boardTag(was boardTags) boardTags {
	b, full, err := cfg.read()
	if err != nil {
		if was.full != "" {
			log.Printf("dev serve: %v", err)
		}
		return boardTags{}
	}
	_, fullRate := withMayRate(b, full)
	strippedBoard, stripped := stripBoard(b, full)
	strippedRate := fullRate
	if stripped != full {
		_, strippedRate = withMayRate(strippedBoard, stripped)
	}
	return boardTags{full: full, fullRate: fullRate, stripped: stripped, strippedRate: strippedRate}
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
		allowHandOn := cfg.HasManagerScope != nil && cfg.HasManagerScope(r)
		pickBoard := func(tags boardTags, mayRate bool) string {
			if allowHandOn {
				if mayRate {
					return tags.fullRate
				}
				return tags.full
			}
			if mayRate {
				return tags.strippedRate
			}
			return tags.stripped
		}
		board, done := boards.subscribe()
		defer done()
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		lastTags := <-board
		initMayRate := cfg.mayRate(r)
		lastBoard := pickBoard(lastTags, initMayRate)
		if !send("board", lastBoard) { // before the manager state, which may take long to build
			return
		}
		sendBoard := func(tags boardTags, mayRate bool) bool {
			tag := pickBoard(tags, mayRate)
			if tag == lastBoard {
				return true
			}
			if !send("board", tag) {
				return false
			}
			lastBoard = tag
			return true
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
		var lastManager, lastSent string
		right := func(mayRate bool) string {
			var s string
			if cfg.mayAnswer(r) {
				s += "+answers"
			}
			if mayRate {
				s += "+rates"
			}
			return s
		}
		lastRight := right(initMayRate)
		sendManager := func(tag, ans string) bool {
			if tag == "" {
				return true
			}
			data := tag + ans
			if data == lastSent {
				return true
			}
			if !send("manager", data) {
				return false
			}
			lastSent = data
			return true
		}
		for {
			select {
			case <-r.Context().Done():
				return
			case tags := <-board:
				lastTags = tags
				if !sendBoard(lastTags, cfg.mayRate(r)) {
					return
				}
			case tag := <-manager:
				if tag != "" {
					lastManager = tag
					now := right(cfg.mayRate(r))
					lastRight = now
					if !sendManager(tag, now) {
						return
					}
				}
			case <-beat.C:
				if !cfg.paired(r) || !send("ping", "") {
					return
				}
				nowMayRate := cfg.mayRate(r)
				if !sendBoard(lastTags, nowMayRate) {
					return
				}
				if now := right(nowMayRate); now != lastRight {
					lastRight = now
					if !sendManager(lastManager, now) {
						return
					}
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
