package serve

import (
	"bufio"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fast makes the board check and the ping quick for a test.
func fast(t *testing.T, check, beat time.Duration) {
	c, b := checkEvery, beatEvery
	checkEvery, beatEvery = check, beat
	t.Cleanup(func() { checkEvery, beatEvery = c, b })
}

// stream is an open /v1/events: events has each one as {event, data}, closed once it ended.
type stream struct {
	res    *http.Response
	events chan [2]string
}

func open(t *testing.T, url string) *stream {
	t.Helper()
	return openPath(t, url+"/v1/events")
}

// client gives up on a stream that never answers, not on an open one.
var client = &http.Client{Transport: &http.Transport{ResponseHeaderTimeout: 5 * time.Second}}

func openPath(t *testing.T, fullURL string) *stream {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, fullURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	return openReq(t, req)
}

func openReq(t *testing.T, req *http.Request) *stream {
	t.Helper()
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = res.Body.Close() })
	if res.StatusCode != http.StatusOK || res.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("events: %d %q", res.StatusCode, res.Header.Get("Content-Type"))
	}
	s := &stream{res: res, events: make(chan [2]string, 64)}
	go func() {
		defer close(s.events)
		sc, ev := bufio.NewScanner(res.Body), [2]string{}
		for sc.Scan() {
			switch line := sc.Text(); {
			case strings.HasPrefix(line, "event: "):
				ev[0] = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "data: "):
				ev[1] = strings.TrimPrefix(line, "data: ")
			case line == "":
				s.events <- ev
				ev = [2]string{}
			}
		}
	}()
	return s
}

// next is the stream's next event of kind, skipping others; ok false when the stream ended or within is up.
func (s *stream) next(kind string, within time.Duration) (string, bool) {
	deadline := time.After(within)
	for {
		select {
		case ev, ok := <-s.events:
			if !ok {
				return "", false
			}
			if ev[0] == kind {
				return ev[1], true
			}
		case <-deadline:
			return "", false
		}
	}
}

// ended is whether the stream closed within d.
func (s *stream) ended(d time.Duration) bool {
	deadline := time.After(d)
	for {
		select {
		case _, ok := <-s.events:
			if !ok {
				return true
			}
		case <-deadline:
			return false
		}
	}
}

// server serves h with timeouts far shorter than the test waits: a stream outlives them.
func server(t *testing.T, h http.Handler) *httptest.Server {
	srv := httptest.NewUnstartedServer(h)
	srv.Config.ReadTimeout, srv.Config.WriteTimeout = 200*time.Millisecond, 200*time.Millisecond
	srv.Start()
	t.Cleanup(srv.Close)
	return srv
}

// A stream needs a session, as /v1/board does.
func TestEventsUnpaired(t *testing.T) {
	auth := &Auth{Dir: t.TempDir(), Now: time.Now}
	h := Handler(Config{Now: time.Now, Guard: auth.Session, Pair: http.HandlerFunc(auth.Pair),
		Lists: func() (json.RawMessage, error) { return json.RawMessage(lists), nil }})
	if w := get(t, h, "/v1/events", ""); w.Code != http.StatusUnauthorized || strings.Contains(w.Body.String(), "event:") {
		t.Errorf("unpaired: %d %s, want 401", w.Code, w.Body)
	}
}

// A stream names the board's ETag at once (the one /v1/board answers), again on a change only, pings, and outlives
// the server's read and write timeouts; with no stream open the board isn't read.
func TestEventsOnChange(t *testing.T) {
	fast(t, 20*time.Millisecond, 100*time.Millisecond)
	var mu sync.Mutex
	l := lists
	var reads atomic.Int32
	now := time.Unix(1700000000, 0)
	h := Handler(Config{Version: "v1", Now: func() time.Time { return now }, Guard: noGuard, Pair: http.NotFoundHandler(),
		Lists: func() (json.RawMessage, error) {
			reads.Add(1)
			mu.Lock()
			defer mu.Unlock()
			return json.RawMessage(l), nil
		}})
	srv := server(t, h)
	s := open(t, srv.URL)
	tag, ok := s.next("board", time.Second)
	etag := get(t, h, "/v1/board", "").Header().Get("ETag")
	if !ok || tag != etag {
		t.Fatalf("first event %q %v, want the board's ETag %q", tag, ok, etag)
	}
	if _, ok := s.next("ping", time.Second); !ok {
		t.Fatal("no ping")
	}
	time.Sleep(400 * time.Millisecond) // past both timeouts, the board unchanged
	mu.Lock()
	l = strings.Replace(lists, "Read", "Read it", 1)
	mu.Unlock()
	changed, ok := s.next("board", time.Second)
	if !ok || changed == tag || changed != get(t, h, "/v1/board", "").Header().Get("ETag") {
		t.Fatalf("after a change: %q %v, want the new ETag", changed, ok)
	}
	select {
	case ev := <-s.events:
		if ev[0] == "board" {
			t.Errorf("a second board event %q with no change", ev[1])
		}
	case <-time.After(150 * time.Millisecond):
	}
	_ = s.res.Body.Close()
	if !settles(&reads, 2*time.Second) {
		t.Fatal("the board is still read with no stream open")
	}
	// The watch starts again for new streams, and tells each of them
	a, b := open(t, srv.URL), open(t, srv.URL)
	for _, s := range []*stream{a, b} {
		if tag, ok := s.next("board", time.Second); !ok || tag != changed {
			t.Fatalf("reopened: first event %q %v, want %q", tag, ok, changed)
		}
	}
	mu.Lock()
	l = lists
	mu.Unlock()
	for i, s := range []*stream{a, b} {
		if tag, ok := s.next("board", time.Second); !ok || tag != etag {
			t.Errorf("stream %d after a second change: %q %v, want %q", i, tag, ok, etag)
		}
	}
}

// settles is whether n stops growing (for 5 checks in a row) within d.
func settles(n *atomic.Int32, d time.Duration) bool {
	for deadline, last, still := time.Now().Add(d), n.Load(), 0; time.Now().Before(deadline); {
		time.Sleep(checkEvery)
		if now := n.Load(); now != last {
			last, still = now, 0
		} else if still++; still == 5 {
			return true
		}
	}
	return false
}

// A stream whose session is dropped ends at its next ping.
func TestEventsSessionGone(t *testing.T) {
	fast(t, 20*time.Millisecond, 50*time.Millisecond)
	var paired atomic.Bool
	paired.Store(true)
	guard := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !paired.Load() {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
	srv := server(t, Handler(Config{Now: time.Now, Guard: guard, Pair: http.NotFoundHandler(),
		Lists: func() (json.RawMessage, error) { return json.RawMessage(lists), nil }}))
	s := open(t, srv.URL)
	if _, ok := s.next("ping", time.Second); !ok {
		t.Fatal("no ping while paired")
	}
	paired.Store(false)
	if !s.ended(time.Second) {
		t.Error("the stream outlived its session")
	}
}

// The manager state is built only while a stream wants it; one opened later gets the current version at once.
func TestEventsManagerOnDemand(t *testing.T) {
	fast(t, 20*time.Millisecond, 100*time.Millisecond)
	var version atomic.Value
	version.Store("m1")
	var reads atomic.Int32
	srv := server(t, Handler(Config{Now: time.Now, Guard: noGuard, Pair: http.NotFoundHandler(),
		Lists: func() (json.RawMessage, error) { return json.RawMessage(lists), nil },
		ManagerState: func() (ManagerState, error) {
			reads.Add(1)
			return ManagerState{StreamVersion: version.Load().(string)}, nil
		}}))

	boardPage := openPath(t, srv.URL+"/v1/events?manager=0")
	if _, ok := boardPage.next("board", time.Second); !ok {
		t.Fatal("the board page got no board event")
	}
	if ev, ok := boardPage.next("manager", 120*time.Millisecond); ok || reads.Load() != 0 {
		t.Fatalf("with a board page only: manager event %q %v, state built %d times; want none", ev, ok, reads.Load())
	}

	a, b := open(t, srv.URL), open(t, srv.URL)
	for _, want := range []string{"m1", "m2"} {
		version.Store(want)
		for i, s := range []*stream{a, b} {
			if got, ok := s.next("manager", time.Second); !ok || got != want {
				t.Fatalf("manager page %d: event %q %v, want %q", i, got, ok, want)
			}
		}
	}
	_ = a.res.Body.Close()
	version.Store("m3")
	if got, ok := b.next("manager", time.Second); !ok || got != "m3" {
		t.Fatalf("after the other manager page left: event %q %v, want m3", got, ok)
	}
	_ = b.res.Body.Close()
	if !settles(&reads, 2*time.Second) {
		t.Fatal("the manager state is still built with a board page only")
	}

	version.Store("m4")
	if got, ok := open(t, srv.URL).next("manager", time.Second); !ok || got != "m4" {
		t.Fatalf("a manager page back again: event %q %v, want m4", got, ok)
	}
}

// A slow manager state build holds up no board page, and a manager page opened during it, the board page leaving
// meanwhile, still gets each later change.
func TestEventsAnswersRight(t *testing.T) {
	fast(t, 20*time.Millisecond, 50*time.Millisecond)
	var may atomic.Bool
	srv := server(t, Handler(Config{Now: time.Now, Guard: noGuard, Pair: http.NotFoundHandler(),
		Lists:            func() (json.RawMessage, error) { return json.RawMessage(lists), nil },
		ManagerState:     func() (ManagerState, error) { return ManagerState{StreamVersion: "m1"}, nil },
		MayAnswerDialogs: func(*http.Request) bool { return may.Load() }}))
	s := open(t, srv.URL)
	for _, step := range []struct {
		may  bool
		want string
	}{{false, "m1"}, {true, "m1+answers"}, {false, "m1"}} {
		may.Store(step.may)
		if got, ok := s.next("manager", time.Second); !ok || got != step.want {
			t.Fatalf("right %v: event %q %v, want %q", step.may, got, ok, step.want)
		}
	}
}

func TestEventsSlowManager(t *testing.T) {
	fast(t, 20*time.Millisecond, 100*time.Millisecond)
	var list, version atomic.Value
	list.Store(lists)
	version.Store("m1")
	building, built := make(chan struct{}, 1), make(chan struct{})
	release := sync.OnceFunc(func() { close(built) })
	srv := server(t, Handler(Config{Now: time.Now, Guard: noGuard, Pair: http.NotFoundHandler(),
		Lists: func() (json.RawMessage, error) { return json.RawMessage(list.Load().(string)), nil },
		ManagerState: func() (ManagerState, error) {
			select {
			case building <- struct{}{}:
			default:
			}
			<-built
			return ManagerState{StreamVersion: version.Load().(string)}, nil
		}}))
	t.Cleanup(release) // before the server's Close, which waits for the streams

	boardPage := openPath(t, srv.URL+"/v1/events?manager=0")
	first, ok := boardPage.next("board", time.Second)
	if !ok {
		t.Fatal("the board page got no board event")
	}
	managerPage := open(t, srv.URL)
	if tag, ok := managerPage.next("board", time.Second); !ok || tag != first {
		t.Fatalf("the manager page during the build: board event %q %v, want %q", tag, ok, first)
	}
	select {
	case <-building:
	case <-time.After(5 * time.Second):
		t.Fatal("no manager state build for the manager page")
	}
	list.Store(strings.Replace(lists, "Read", "Read it", 1))
	if tag, ok := boardPage.next("board", time.Second); !ok || tag == first {
		t.Fatalf("during the build: board event %q %v, want the new ETag", tag, ok)
	}
	_ = boardPage.res.Body.Close()
	time.Sleep(5 * checkEvery) // the watch sees the board page gone
	release()
	for _, want := range []string{"m1", "m2"} {
		version.Store(want)
		if got, ok := managerPage.next("manager", time.Second); !ok || got != want {
			t.Fatalf("the manager page: event %q %v, want %q", got, ok, want)
		}
	}
	list.Store(lists)
	for tag := ""; tag != first; {
		if tag, ok = managerPage.next("board", time.Second); !ok {
			t.Fatal("the manager page missed a board change")
		}
	}
}

// A stream that joins during the first read waits for that read's tag and never gets an empty initial value.
func TestWatchJoinDuringFirstRead(t *testing.T) {
	fast(t, 10*time.Millisecond, time.Second)
	reading, finish := make(chan struct{}, 1), make(chan struct{})
	w := newWatch(func(was string) string {
		if was == "" {
			reading <- struct{}{}
			<-finish
		}
		return "m1"
	})
	firstLeft := make(chan struct{})
	go func() {
		_, leave := w.subscribe()
		leave()
		close(firstLeft)
	}()
	<-reading
	joined := make(chan struct {
		ch    <-chan string
		leave func()
	}, 1)
	go func() {
		ch, leave := w.subscribe()
		joined <- struct {
			ch    <-chan string
			leave func()
		}{ch, leave}
	}()
	select {
	case <-joined:
		t.Fatal("second subscriber returned before initial read completed")
	case <-time.After(30 * time.Millisecond):
	}
	close(finish)
	sub := <-joined
	select {
	case got := <-sub.ch:
		if got != "m1" {
			t.Errorf("initial tag after seed: %q, want m1", got)
		}
	case <-time.After(5 * time.Second):
		t.Error("the joined stream never got the first read's tag")
	}
	<-firstLeft
	sub.leave()
	for running := true; running; time.Sleep(checkEvery) { // run reads checkEvery, which the cleanup resets
		w.mu.Lock()
		running = w.running
		w.mu.Unlock()
	}
}

func TestEventsStrippedBoardETag(t *testing.T) {
	fast(t, 20*time.Millisecond, 100*time.Millisecond)
	var mu sync.Mutex
	curLists := `[{"boss":"boss-a","items":[{"id":1,"text":"Approve?","status":"decide","options":["Yes"],"hand_on":{"target_boss":"boss-b","brief":"secret"}}]}]`
	h := Handler(Config{
		Version: "v1",
		Now:     func() time.Time { return time.Unix(1700000000, 0) },
		Guard:   noGuard,
		Pair:    http.NotFoundHandler(),
		HasManagerScope: func(r *http.Request) bool {
			return r.Header.Get("X-Manager") == "1"
		},
		Lists: func() (json.RawMessage, error) {
			mu.Lock()
			defer mu.Unlock()
			return json.RawMessage(curLists), nil
		},
	})
	srv := server(t, h)

	openWithHeader := func(manager bool) *stream {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, srv.URL+"/v1/events?manager=0", nil)
		if err != nil {
			t.Fatal(err)
		}
		if manager {
			req.Header.Set("X-Manager", "1")
		}
		return openReq(t, req)
	}
	boardETag := func(manager bool) string {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/v1/board", nil)
		if manager {
			req.Header.Set("X-Manager", "1")
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("/v1/board manager=%v: %d", manager, rec.Code)
		}
		return rec.Header().Get("ETag")
	}

	mgrETag := boardETag(true)
	plainETag := boardETag(false)
	if mgrETag == "" || plainETag == "" || mgrETag == plainETag {
		t.Fatalf("expected distinct ETags: manager=%q plain=%q", mgrETag, plainETag)
	}

	mgrStream := openWithHeader(true)
	plainStream := openWithHeader(false)
	if got, ok := mgrStream.next("board", time.Second); !ok || got != mgrETag {
		t.Fatalf("manager SSE board tag = %q %v, want %q", got, ok, mgrETag)
	}
	if got, ok := plainStream.next("board", time.Second); !ok || got != plainETag {
		t.Fatalf("non-manager SSE board tag = %q %v, want %q", got, ok, plainETag)
	}

	// Mutating only hand_on notifies manager streams without emitting a redundant event to non-manager streams.
	mu.Lock()
	curLists = strings.Replace(curLists, "secret", "secret-2", 1)
	mu.Unlock()
	nextMgrETag := boardETag(true)
	if got, ok := mgrStream.next("board", time.Second); !ok || got != nextMgrETag {
		t.Fatalf("manager SSE after hand_on change = %q %v, want %q", got, ok, nextMgrETag)
	}
	if got, ok := plainStream.next("board", 100*time.Millisecond); ok {
		t.Fatalf("non-manager SSE emitted redundant board event %q on hand_on-only change", got)
	}

	// Mutating visible item text updates both streams with their respective ETags.
	mu.Lock()
	curLists = strings.Replace(curLists, "Approve?", "Approve now?", 1)
	mu.Unlock()
	finalMgrETag := boardETag(true)
	finalPlainETag := boardETag(false)
	if got, ok := mgrStream.next("board", time.Second); !ok || got != finalMgrETag {
		t.Fatalf("manager SSE after text change = %q %v, want %q", got, ok, finalMgrETag)
	}
	if got, ok := plainStream.next("board", time.Second); !ok || got != finalPlainETag {
		t.Fatalf("non-manager SSE after text change = %q %v, want %q", got, ok, finalPlainETag)
	}
}

func TestEventsAnswersRightAcrossBlankManager(t *testing.T) {
	fast(t, 20*time.Millisecond, 50*time.Millisecond)
	var may atomic.Bool
	var version atomic.Value
	version.Store("m1")
	srv := server(t, Handler(Config{
		Now:   time.Now,
		Guard: noGuard,
		Pair:  http.NotFoundHandler(),
		Lists: func() (json.RawMessage, error) { return json.RawMessage(lists), nil },
		ManagerState: func() (ManagerState, error) {
			return ManagerState{StreamVersion: version.Load().(string)}, nil
		},
		MayAnswerDialogs: func(*http.Request) bool { return may.Load() },
	}))
	s := open(t, srv.URL)
	if got, ok := s.next("manager", time.Second); !ok || got != "m1" {
		t.Fatalf("initial manager = %q %v, want m1", got, ok)
	}
	// Transient blank manager version while answers right flips on.
	version.Store("")
	time.Sleep(40 * time.Millisecond)
	may.Store(true)
	if got, ok := s.next("manager", time.Second); !ok || got != "m1+answers" {
		t.Fatalf("right flip during blank manager = %q %v, want m1+answers", got, ok)
	}
	// Recovery to the same version must not emit a stale event without +answers.
	version.Store("m1")
	if got, ok := s.next("manager", 120*time.Millisecond); ok {
		t.Fatalf("unexpected manager event on recovery: %q", got)
	}
	// Subsequent version update carries +answers.
	version.Store("m2")
	if got, ok := s.next("manager", time.Second); !ok || got != "m2+answers" {
		t.Fatalf("after recovery = %q %v, want m2+answers", got, ok)
	}
}

func TestEventsBoardMayRateETagAndToggle(t *testing.T) {
	fast(t, 20*time.Millisecond, 50*time.Millisecond)
	curLists := `[{"boss":"boss-a","items":[{"id":1,"text":"Approve?","status":"decide","hand_on":{"id":"H1","summary":"secret"}}]}]`
	var mayRate atomic.Bool
	now := time.Unix(1700000000, 0)
	h := Handler(Config{
		Version:         "v1",
		Now:             func() time.Time { return now },
		Guard:           noGuard,
		Pair:            http.NotFoundHandler(),
		HasManagerScope: func(r *http.Request) bool { return r.Header.Get("X-Manager") == "1" },
		MayRate:         func(r *http.Request) bool { return r.Header.Get("X-Rate") == "1" || mayRate.Load() },
		Lists:           func() (json.RawMessage, error) { return json.RawMessage(curLists), nil },
	})
	srv := server(t, h)

	boardETag := func(manager, rate bool) string {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/v1/board", nil)
		if manager {
			req.Header.Set("X-Manager", "1")
		}
		if rate {
			req.Header.Set("X-Rate", "1")
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("/v1/board manager=%v rate=%v: %d", manager, rate, rec.Code)
		}
		return rec.Header().Get("ETag")
	}
	openBoard := func(manager, rate bool) *stream {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, srv.URL+"/v1/events?manager=0", nil)
		if err != nil {
			t.Fatal(err)
		}
		if manager {
			req.Header.Set("X-Manager", "1")
		}
		if rate {
			req.Header.Set("X-Rate", "1")
		}
		return openReq(t, req)
	}

	mgrNoRate := boardETag(true, false)
	mgrRate := boardETag(true, true)
	plainNoRate := boardETag(false, false)
	plainRate := boardETag(false, true)
	if len(map[string]struct{}{mgrNoRate: {}, mgrRate: {}, plainNoRate: {}, plainRate: {}}) != 4 {
		t.Fatalf("expected 4 distinct ETags, got mgr=(%q,%q) plain=(%q,%q)", mgrNoRate, mgrRate, plainNoRate, plainRate)
	}

	// Initial board SSE event matches permission-aware /v1/board ETag for both manager and non-manager streams.
	sMgrRate := openBoard(true, true)
	if got, ok := sMgrRate.next("board", time.Second); !ok || got != mgrRate {
		t.Fatalf("manager+rate SSE board tag = %q %v, want %q", got, ok, mgrRate)
	}
	sPlainRate := openBoard(false, true)
	if got, ok := sPlainRate.next("board", time.Second); !ok || got != plainRate {
		t.Fatalf("plain+rate SSE board tag = %q %v, want %q", got, ok, plainRate)
	}

	// Dynamic rates grant and revocation emit board SSE events to ?manager=0 subscribers without board mutations.
	sMgrToggle := openBoard(true, false)
	sPlainToggle := openBoard(false, false)
	if got, ok := sMgrToggle.next("board", time.Second); !ok || got != mgrNoRate {
		t.Fatalf("initial mgr toggle board tag = %q %v, want %q", got, ok, mgrNoRate)
	}
	if got, ok := sPlainToggle.next("board", time.Second); !ok || got != plainNoRate {
		t.Fatalf("initial plain toggle board tag = %q %v, want %q", got, ok, plainNoRate)
	}

	mayRate.Store(true)
	if got, ok := sMgrToggle.next("board", time.Second); !ok || got != mgrRate {
		t.Fatalf("after rates grant mgr board tag = %q %v, want %q", got, ok, mgrRate)
	}
	if got, ok := sPlainToggle.next("board", time.Second); !ok || got != plainRate {
		t.Fatalf("after rates grant plain board tag = %q %v, want %q", got, ok, plainRate)
	}

	mayRate.Store(false)
	if got, ok := sMgrToggle.next("board", time.Second); !ok || got != mgrNoRate {
		t.Fatalf("after rates revoke mgr board tag = %q %v, want %q", got, ok, mgrNoRate)
	}
	if got, ok := sPlainToggle.next("board", time.Second); !ok || got != plainNoRate {
		t.Fatalf("after rates revoke plain board tag = %q %v, want %q", got, ok, plainNoRate)
	}
}
