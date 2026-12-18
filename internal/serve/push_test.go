package serve

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func pushPaired(t *testing.T, dir string, pairIDs ...string) {
	t.Helper()
	var sessions []session
	for _, id := range pairIDs {
		sessions = append(sessions, session{Device: id, Hash: hash(id), Scopes: []string{ScopeBoard, ScopeManager}, PairID: id})
	}
	if err := writeFile(dir, sessionFile, sessions); err != nil {
		t.Fatal(err)
	}
}

func TestPushSubs(t *testing.T) {
	dir := t.TempDir()
	if subs, err := PushSubs(dir); err != nil || len(subs) != 0 {
		t.Fatalf("an empty folder: %v, %v", subs, err)
	}
	pushPaired(t, dir, "a", "b")
	byPair := func() map[string]PushSub {
		t.Helper()
		subs, err := PushSubs(dir)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]PushSub{}
		for _, s := range subs {
			got[s.PairID] = s
		}
		if len(got) != len(subs) {
			t.Fatalf("%d entries for %d devices", len(subs), len(got))
		}
		return got
	}
	for _, s := range []PushSub{{PairID: "a", Endpoint: "one"}, {PairID: "b", Endpoint: "two"}, {PairID: "a", Endpoint: "three"}} {
		if err := SetPushSub(dir, s); err != nil {
			t.Fatal(err)
		}
	}
	if got := byPair(); len(got) != 2 || got["a"].Endpoint != "three" || got["b"].Endpoint != "two" {
		t.Errorf("after three sets: %+v", got)
	}
	if st, err := os.Stat(filepath.Join(dir, pushFile)); err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("%s: %v, %v, want mode 0600", pushFile, st.Mode().Perm(), err)
	}
	for range 2 {
		if err := DropPushSub(dir, "a"); err != nil {
			t.Fatal(err)
		}
	}
	if got := byPair(); len(got) != 1 || got["b"].Endpoint != "two" {
		t.Errorf("after the drop: %+v", got)
	}
	if err := SetPushSub(dir, PushSub{Endpoint: "x"}); err == nil {
		t.Error("an empty PairID: no error")
	}
	if err := os.WriteFile(filepath.Join(dir, pushFile), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := PushSubs(dir); err == nil {
		t.Error("a broken file: no error")
	}
}

// A request that passed the guard and is stored after its pairing ended, or lost /manager, leaves nothing: the entry
// would hold the address against the device's next pairing.
func TestPushSubUnpaired(t *testing.T) {
	dir := t.TempDir()
	if err := writeFile(dir, sessionFile, []session{{Device: "a", PairID: "a", Scopes: []string{ScopeBoard, ScopeManager}}, {Device: "board", PairID: "board", Scopes: []string{ScopeBoard}}}); err != nil {
		t.Fatal(err)
	}
	for _, pairID := range []string{"gone", "board"} {
		if err := SetPushSub(dir, PushSub{PairID: pairID, Endpoint: "one"}); !errors.Is(err, ErrPushUnpaired) {
			t.Errorf("%s: %v, want ErrPushUnpaired", pairID, err)
		}
	}
	if err := SetPushSub(dir, PushSub{PairID: "a", Endpoint: "one"}); err != nil {
		t.Errorf("the paired device after them: %v", err)
	}
	if subs, err := PushSubs(dir); err != nil || len(subs) != 1 || subs[0].PairID != "a" {
		t.Errorf("stored %v, %v, want a's alone", subs, err)
	}
}

func TestPushSubTaken(t *testing.T) {
	dir := t.TempDir()
	pushPaired(t, dir, "a", "b")
	if err := SetPushSub(dir, PushSub{PairID: "a", Endpoint: "one"}); err != nil {
		t.Fatal(err)
	}
	if err := SetPushSub(dir, PushSub{PairID: "b", Endpoint: "one"}); !errors.Is(err, ErrPushTaken) {
		t.Errorf("another device's address: %v, want ErrPushTaken", err)
	}
	if err := SetPushSub(dir, PushSub{PairID: "a", Endpoint: "one", Origin: "again"}); err != nil {
		t.Errorf("the same device again: %v", err)
	}
	// Gone is for the subscription that was refused, not for one the device made since
	if err := DropPushGone(dir, PushSub{PairID: "a", Endpoint: "one"}); err != nil {
		t.Fatal(err)
	}
	if subs, err := PushSubs(dir); err != nil || len(subs) != 1 {
		t.Fatalf("an older subscription dropped the newer one: %v, %v", subs, err)
	}
	if err := DropPushGone(dir, PushSub{PairID: "a", Endpoint: "one", Origin: "again"}); err != nil {
		t.Fatal(err)
	}
	if subs, err := PushSubs(dir); err != nil || len(subs) != 0 {
		t.Errorf("after the drop: %v, %v", subs, err)
	}
}

func TestPushSwitch(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "serve")
	for _, want := range []bool{false, true, true, false, false} {
		if err := PushSwitch(dir, want); err != nil {
			t.Fatal(err)
		}
		if on, err := PushOn(dir); err != nil || on != want {
			t.Errorf("%v, %v, want %v", on, err, want)
		}
	}
}

// A device that is unpaired, or whose pairing another replaced, gets no notification
func TestUnpairDropsPush(t *testing.T) {
	s := newAuthed(t)
	for _, device := range []string{"phone", "pad", "watch"} {
		if w := s.pair(s.code(t), device); w.Code != http.StatusOK {
			t.Fatalf("pair %s: %d %s", device, w.Code, w.Body)
		}
	}
	// paired gives every pairing /manager, which a subscription needs, and lists them
	paired := func() []session {
		t.Helper()
		sessions, err := readSessions(s.dir)
		if err != nil {
			t.Fatal(err)
		}
		for i := range sessions {
			sessions[i].Scopes = []string{ScopeBoard, ScopeManager}
		}
		if err := writeFile(s.dir, sessionFile, sessions); err != nil {
			t.Fatal(err)
		}
		return sessions
	}
	for _, sess := range paired() {
		if err := SetPushSub(s.dir, PushSub{PairID: sess.PairID, Endpoint: sess.Device}); err != nil {
			t.Fatal(err)
		}
	}
	targets := func() string {
		t.Helper()
		got, err := PushTargets(s.dir)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, target := range got {
			names = append(names, target.Device+"="+target.Endpoint)
		}
		slices.Sort(names)
		return strings.Join(names, " ")
	}
	if got := targets(); got != "pad=pad phone=phone watch=watch" {
		t.Fatalf("targets: %s", got)
	}
	if _, err := Unpair(s.dir, "phone"); err != nil {
		t.Fatal(err)
	}
	subs, err := PushSubs(s.dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(subs) != 2 || targets() != "pad=pad watch=watch" {
		t.Errorf("after unpair phone: %d subscriptions, targets %s", len(subs), targets())
	}
	if w := s.pair(s.code(t), "pad"); w.Code != http.StatusOK {
		t.Fatalf("pair pad again: %d", w.Code)
	}
	if got := targets(); got != "watch=watch" {
		t.Errorf("after pad paired anew: %s", got)
	}
	// and the pad can subscribe with the address its browser kept
	for _, sess := range paired() {
		if sess.Device == "pad" {
			if err := SetPushSub(s.dir, PushSub{PairID: sess.PairID, Endpoint: "pad"}); err != nil {
				t.Errorf("the pad subscribes anew: %v", err)
			}
		}
	}
	if got := targets(); got != "pad=pad watch=watch" {
		t.Errorf("after pad subscribed anew: %s", got)
	}
	// A subscriptions file that can't be read doesn't keep a device paired
	if err := os.WriteFile(filepath.Join(s.dir, pushFile), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := Unpair(s.dir, ""); err == nil || len(got) != 2 {
		t.Errorf("unpair all with a broken file: %v, %v, want both dropped and an error", got, err)
	}
	if sessions, err := readSessions(s.dir); err != nil || len(sessions) != 0 {
		t.Errorf("sessions left: %v, %v", sessions, err)
	}
}

// A test server shows the row but stores nothing: its one device is no one's phone
func TestPushTestDevice(t *testing.T) {
	dir := t.TempDir()
	if err := PushSwitch(dir, true); err != nil {
		t.Fatal(err)
	}
	h := Handler(Config{Guard: TestGuard, PushGuard: TestGuard, PushDir: dir, Pair: TestPairRefused()})
	do := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Host = "127.0.0.1:1"
		req.Header.Set("Origin", "http://127.0.0.1:1")
		req.Header.Set("X-Dev-Page", "1")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}
	if w := do(http.MethodGet, "/v1/manager/push", ""); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"on": true`) {
		t.Errorf("state: %d %s", w.Code, w.Body)
	}
	for _, path := range []string{"/v1/manager/push/subscribe", "/v1/manager/push/unsubscribe"} {
		if w := do(http.MethodPost, path, `{}`); w.Code != http.StatusForbidden {
			t.Errorf("%s: %d, want 403", path, w.Code)
		}
	}
	// Without a guard the routes refuse, as a server that never heard of notifications
	h = Handler(Config{Guard: TestGuard, PushDir: dir, Pair: TestPairRefused()})
	if w := do(http.MethodGet, "/v1/manager/push", ""); w.Code != http.StatusForbidden {
		t.Errorf("no guard: %d, want 403", w.Code)
	}
}
