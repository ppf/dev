package cmd

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ppf/dev/internal/serve"
)

// pushServer is dev serve's own config on the state directory dev serve push reads.
func pushServer(t *testing.T, kind serve.Kind) (*httptest.Server, string) {
	t.Helper()
	_, state := setupRulesEnv(t)
	withTerminal(t, true)
	dir := filepath.Join(state, "serve")
	srv := httptest.NewServer(serve.Handler(serveConfig(io.Discard, dir, kind)))
	t.Cleanup(srv.Close)
	return srv, dir
}

// pushDeviceKeys is what a browser gives when it subscribes: its key pair and auth secret.
type pushDeviceKeys struct {
	key  *ecdh.PrivateKey
	auth []byte
}

func newPushDeviceKeys(t *testing.T) pushDeviceKeys {
	t.Helper()
	key, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	auth := make([]byte, 16)
	_, _ = rand.Read(auth)
	return pushDeviceKeys{key, auth}
}

func (d pushDeviceKeys) p256dh() string {
	return base64.RawURLEncoding.EncodeToString(d.key.PublicKey().Bytes())
}

func (d pushDeviceKeys) secret() string { return base64.RawURLEncoding.EncodeToString(d.auth) }

func (d pushDeviceKeys) body(endpoint string) string {
	return `{"endpoint":"` + endpoint + `","expirationTime":null,"keys":{"p256dh":"` + d.p256dh() + `","auth":"` + d.secret() + `"}}`
}

// open decrypts an aes128gcm message as the device does (RFC 8291).
func (d pushDeviceKeys) open(t *testing.T, msg []byte) string {
	t.Helper()
	if len(msg) < 86 || msg[20] != 65 {
		t.Fatalf("a message of %d bytes without a 65-byte sender key", len(msg))
	}
	salt, asPublic, sealed := msg[:16], msg[21:86], msg[86:]
	as, err := ecdh.P256().NewPublicKey(asPublic)
	if err != nil {
		t.Fatal(err)
	}
	shared, err := d.key.ECDH(as)
	if err != nil {
		t.Fatal(err)
	}
	expand := func(key []byte, info string, n int) []byte {
		out, err := hkdf.Expand(sha256.New, key, info, n)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	extract := func(secret, salt []byte) []byte {
		out, err := hkdf.Extract(sha256.New, secret, salt)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	ikm := expand(extract(shared, d.auth), "WebPush: info\x00"+string(d.key.PublicKey().Bytes())+string(asPublic), 32)
	prk := extract(ikm, salt)
	block, err := aes.NewCipher(expand(prk, "Content-Encoding: aes128gcm\x00", 16))
	if err != nil {
		t.Fatal(err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := gcm.Open(nil, expand(prk, "Content-Encoding: nonce\x00", 12), sealed, nil)
	if err != nil {
		t.Fatalf("the device can't decrypt the message: %v", err)
	}
	return strings.TrimSuffix(string(plain), "\x02")
}

// pairID is the pair id of the paired device named device, which a loopback pairing ends with its address.
func pairID(t *testing.T, dir, device string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	var sessions []struct {
		Device string `json:"device"`
		PairID string `json:"pair_id"`
	}
	if err := json.Unmarshal(b, &sessions); err != nil {
		t.Fatal(err)
	}
	for _, s := range sessions {
		if s.PairID != "" && (s.Device == device || strings.HasPrefix(s.Device, device+" (")) {
			return s.PairID
		}
	}
	t.Fatalf("no paired device %q", device)
	return ""
}

const applePush = "https://web.push.apple.com/"

// The routes exist for a paired browser with the manager right once the user turned notifications on, never on a LAN
// bind, and store only an address of Apple's push service with keys a browser makes.
func TestPushRoutes(t *testing.T) {
	srv, dir := pushServer(t, serve.Loopback)
	phone, pad := pairDevice(t, srv, dir, "iPhone", "manager"), pairDevice(t, srv, dir, "iPad", "manager")
	board := pairDevice(t, srv, dir, "board only", "board")
	keys := newPushDeviceKeys(t)
	from := func(c *http.Cookie) func(*http.Request) {
		return func(r *http.Request) {
			r.Header.Set("Origin", srv.URL)
			if c != nil {
				r.AddCookie(c)
			}
		}
	}
	const state, subscribe, unsubscribe = "/v1/manager/push", "/v1/manager/push/subscribe", "/v1/manager/push/unsubscribe"
	post := func(path, body string, c *http.Cookie) int {
		t.Helper()
		code, _ := call(t, srv, http.MethodPost, path, body, from(c))
		return code
	}
	stored := func() int {
		t.Helper()
		subs, err := serve.PushSubs(dir)
		if err != nil {
			t.Fatal(err)
		}
		return len(subs)
	}

	// Off, as it starts: nothing to subscribe to, and no key is made
	if code, got := call(t, srv, http.MethodGet, state, "", from(phone)); code != http.StatusOK || strings.Contains(got, "key") || !strings.Contains(got, `"on": false`) {
		t.Errorf("off: %d %s", code, got)
	}
	if a, b := post(subscribe, keys.body(applePush+"a"), phone), post(unsubscribe, "", phone); a != http.StatusNotFound || b != http.StatusNotFound || stored() != 0 {
		t.Errorf("off: subscribe %d, unsubscribe %d, %d stored, want 404 404 0", a, b, stored())
	}
	if _, err := os.Stat(filepath.Join(dir, "push-key.json")); !os.IsNotExist(err) {
		t.Errorf("off made a key: %v", err)
	}

	if _, _, err := execute(t, "", "serve", "push", "on"); err != nil {
		t.Fatal(err)
	}
	for path, method := range map[string]string{state: http.MethodGet, subscribe: http.MethodPost, unsubscribe: http.MethodPost} {
		if code, _ := call(t, srv, method, path, keys.body(applePush+"a"), from(nil)); code != http.StatusUnauthorized {
			t.Errorf("%s without a cookie: %d, want 401", path, code)
		}
		if code, _ := call(t, srv, method, path, keys.body(applePush+"a"), from(board)); code != http.StatusForbidden {
			t.Errorf("%s without the manager right: %d, want 403", path, code)
		}
		if code, _ := call(t, srv, method, path, keys.body(applePush+"a"), func(r *http.Request) { from(phone)(r); r.Header.Set("Origin", "https://evil.example") }); code != http.StatusForbidden {
			t.Errorf("%s from another origin: %d, want 403", path, code)
		}
		if code, _ := call(t, srv, method, path, keys.body(applePush+"a"), func(r *http.Request) { from(phone)(r); r.Header.Set("Authorization", "Bearer x") }); code != http.StatusForbidden {
			t.Errorf("%s with a bearer token: %d, want 403", path, code)
		}
	}
	if code, _ := call(t, srv, http.MethodPost, subscribe, keys.body(applePush+"a"), func(r *http.Request) { from(phone)(r); r.Header.Del("X-Dev-Page") }); code != http.StatusForbidden {
		t.Errorf("subscribe without the page's header: %d, want 403", code)
	}
	if code, _ := call(t, srv, http.MethodGet, subscribe, "", from(phone)); code != http.StatusMethodNotAllowed {
		t.Errorf("GET subscribe: %d, want 405", code)
	}

	short := keys
	short.auth = keys.auth[:15]
	offCurve := `{"endpoint":"` + applePush + `a","keys":{"p256dh":"` + base64.RawURLEncoding.EncodeToString(append([]byte{4}, make([]byte, 64)...)) + `","auth":"` + keys.secret() + `"}}`
	for name, body := range map[string]string{
		"a made-up address":     keys.body("https://example.com/x"),
		"plain http":            keys.body("http://web.push.apple.com/a"),
		"a short auth secret":   short.body(applePush + "a"),
		"a key off the curve":   offCurve,
		"a key of 64 bytes":     `{"endpoint":"` + applePush + `a","keys":{"p256dh":"` + keys.p256dh()[:86] + `","auth":"` + keys.secret() + `"}}`,
		"no keys":               `{"endpoint":"` + applePush + `a"}`,
		"what isn't JSON":       "x",
		"an address of the Mac": keys.body(srv.URL + "/v1/health"),
	} {
		if code := post(subscribe, body, phone); code != http.StatusBadRequest || stored() != 0 {
			t.Errorf("%s: %d with %d stored, want 400 and none", name, code, stored())
		}
	}
	if code, _ := call(t, srv, http.MethodPost, subscribe, keys.body(applePush+"a"), withCookie(phone)); code != http.StatusBadRequest || stored() != 0 {
		t.Errorf("no Origin: %d with %d stored, want 400 and none", code, stored())
	}

	if code := post(subscribe, keys.body(applePush+"a"), phone); code != http.StatusOK {
		t.Fatalf("subscribe: %d", code)
	}
	subs, err := serve.PushSubs(dir)
	if err != nil {
		t.Fatal(err)
	}
	want := serve.PushSub{PairID: pairID(t, dir, "iPhone"), Endpoint: applePush + "a", P256dh: keys.p256dh(), Auth: keys.secret(), Origin: srv.URL}
	if len(subs) != 1 || subs[0] != want {
		t.Errorf("stored %+v, want the phone's alone", subs)
	}
	if code := post(subscribe, newPushDeviceKeys(t).body(applePush+"a"), pad); code != http.StatusConflict || stored() != 1 {
		t.Errorf("another device with the same address: %d with %d stored, want 409 and 1", code, stored())
	}
	code, got := call(t, srv, http.MethodGet, state, "", from(phone))
	var st struct {
		On, Subscribed bool
		Key            string
	}
	if err := json.Unmarshal([]byte(got), &st); err != nil || code != http.StatusOK || !st.On || !st.Subscribed {
		t.Fatalf("the phone's state: %d %s", code, got)
	}
	if pub, err := base64.RawURLEncoding.DecodeString(st.Key); err != nil || len(pub) != 65 || pub[0] != 4 {
		t.Errorf("key %q: want 65 bytes of a public key", st.Key)
	}
	if _, got := call(t, srv, http.MethodGet, state, "", from(pad)); !strings.Contains(got, `"subscribed": false`) || !strings.Contains(got, st.Key) {
		t.Errorf("the pad's state: %s", got)
	}
	// One address has one spelling: its host in another case, or with an empty port, is the same address
	for _, alias := range []string{"https://WEB.push.apple.com/a", "https://web.push.apple.com:/a"} {
		if code := post(subscribe, newPushDeviceKeys(t).body(alias), pad); code != http.StatusConflict || stored() != 1 {
			t.Errorf("another device with %s: %d with %d stored, want 409 and 1", alias, code, stored())
		}
	}
	if code := post(subscribe, keys.body("https://Web.Push.Apple.com/B?c=D"), phone); code != http.StatusOK || stored() != 1 {
		t.Errorf("subscribe anew: %d with %d stored, want 200 and 1", code, stored())
	}
	if subs, err := serve.PushSubs(dir); err != nil || len(subs) != 1 || subs[0].Endpoint != applePush+"B?c=D" {
		t.Errorf("stored %+v, %v, want the host in lower case and the rest as it came", subs, err)
	}
	if code := post(unsubscribe, "", pad); code != http.StatusOK || stored() != 1 {
		t.Errorf("the pad unsubscribes: %d with %d stored: it dropped another device's", code, stored())
	}
	if code := post(unsubscribe, "", phone); code != http.StatusOK || stored() != 0 {
		t.Errorf("unsubscribe: %d with %d stored", code, stored())
	}

	lan, lanDir := pushServer(t, serve.LAN)
	if _, _, err := execute(t, "", "serve", "push", "on"); err != nil {
		t.Fatal(err)
	}
	c := pairDevice(t, lan, lanDir, "iPhone", "all")
	for path, method := range map[string]string{state: http.MethodGet, subscribe: http.MethodPost, unsubscribe: http.MethodPost} {
		if code, _ := call(t, lan, method, path, keys.body(applePush+"a"), func(r *http.Request) { r.AddCookie(c); r.Header.Set("Origin", lan.URL) }); code != http.StatusForbidden {
			t.Errorf("%s on a LAN bind: %d, want 403", path, code)
		}
	}
}

// pushStub stands in for the push service: it keeps what each address got and answers as told.
type pushStub struct {
	*httptest.Server
	mu      sync.Mutex
	got     map[string][]byte
	headers map[string]http.Header
}

func newPushStub(t *testing.T, answer map[string]func(http.ResponseWriter)) *pushStub {
	t.Helper()
	s := &pushStub{got: map[string][]byte{}, headers: map[string]http.Header{}}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.got[r.URL.Path], s.headers[r.URL.Path] = b, r.Header
		s.mu.Unlock()
		if a := answer[r.URL.Path]; a != nil {
			a(w)
			return
		}
		w.WriteHeader(http.StatusCreated)
	}))
	t.Cleanup(s.Close)
	orig := pushAudience
	t.Cleanup(func() { pushAudience = orig })
	pushAudience = func(string) (string, error) { return "https://web.push.apple.com", nil }
	return s
}

// dev serve push test sends the fixed text, encrypted for each device, and names no address in what it prints
func TestPushTest(t *testing.T) {
	srv, dir := pushServer(t, serve.Tailnet)
	run := func() (string, error) {
		t.Helper()
		out, errOut, err := execute(t, "", "serve", "push", "test")
		return out + errOut, err
	}
	if _, err := run(); err == nil || !strings.Contains(err.Error(), "are off") {
		t.Errorf("off: %v", err)
	}
	if _, _, err := execute(t, "", "serve", "push", "on"); err != nil {
		t.Fatal(err)
	}
	if _, err := run(); err == nil || !strings.Contains(err.Error(), "no device") {
		t.Errorf("no subscription: %v", err)
	}

	elsewhere := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("a redirect was followed") }))
	defer elsewhere.Close()
	stub := newPushStub(t, map[string]func(http.ResponseWriter){
		"/pad-token": func(w http.ResponseWriter) { w.WriteHeader(http.StatusGone) },
		"/mac-token": func(w http.ResponseWriter) {
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"reason":"BadJwtToken"}`)
		},
		"/tv-token": func(w http.ResponseWriter) { w.WriteHeader(http.StatusNotFound) },
		"/car-token": func(w http.ResponseWriter) { // hangs up without an answer
			if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
				_ = conn.Close()
			}
		},
		"/watch-token": func(w http.ResponseWriter) {
			w.Header().Set("Location", elsewhere.URL)
			w.WriteHeader(http.StatusTemporaryRedirect)
		},
	})
	keys := map[string]pushDeviceKeys{}
	var phone *http.Cookie
	for device, endpoint := range map[string]string{"iPhone": stub.URL + "/phone-token", "iPad": stub.URL + "/pad-token", "Mac": stub.URL + "/mac-token",
		"Watch": stub.URL + "/watch-token", "TV": stub.URL + "/tv-token", "Car": stub.URL + "/car-token"} {
		c := pairDevice(t, srv, dir, device, "manager")
		if device == "iPhone" {
			phone = c
		}
		keys[device] = newPushDeviceKeys(t)
		sub := serve.PushSub{PairID: pairID(t, dir, device), Endpoint: endpoint, P256dh: keys[device].p256dh(), Auth: keys[device].secret(), Origin: "https://mac.example.ts.net"}
		if err := serve.SetPushSub(dir, sub); err != nil {
			t.Fatal(err)
		}
	}
	before := time.Now()
	out, err := run()
	if err == nil || !strings.Contains(err.Error(), "5 of 6") {
		t.Errorf("five devices missed it: %v", err)
	}
	for _, want := range []string{"iPhone: sent\n", "iPad: the push service no longer knows it (410): subscription removed\n", "TV: the push service no longer knows it (404): subscription removed\n",
		"Mac: refused (403 BadJwtToken)\n", "Watch: refused (307)\n", "Car: not sent: push: "} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in:\n%s", want, out)
		}
	}
	if strings.Contains(strings.ReplaceAll(out, "BadJwtToken", ""), "token") || strings.Contains(out, strings.TrimPrefix(stub.URL, "http://")) {
		t.Errorf("the output names an address:\n%s", out)
	}
	for device, k := range keys {
		if strings.Contains(out, k.p256dh()) || strings.Contains(out, k.secret()) {
			t.Errorf("the output has %s's key", device)
		}
	}

	stub.mu.Lock()
	msg, h := stub.got["/phone-token"], stub.headers["/phone-token"]
	stub.mu.Unlock()
	const want = `{"web_push":8030,"notification":{"title":"dev","body":"Coś czeka na Ciebie","navigate":"https://mac.example.ts.net/manager"}}`
	if got := keys["iPhone"].open(t, msg); got != want {
		t.Errorf("the phone reads %s\nwant %s", got, want)
	}
	if bytes.Contains(msg, []byte("czeka")) {
		t.Error("the text left in the clear")
	}
	if h.Get("TTL") != "3600" || h.Get("Content-Encoding") != "aes128gcm" || h.Get("Topic") != "" {
		t.Errorf("headers: %v", h)
	}
	token, _, _ := strings.Cut(strings.TrimPrefix(h.Get("Authorization"), "vapid t="), ", k=")
	var claims struct {
		Aud, Sub string
		Exp      int64
	}
	if parts := strings.Split(token, "."); len(parts) != 3 {
		t.Fatalf("Authorization: %q", h.Get("Authorization"))
	} else if b, err := base64.RawURLEncoding.DecodeString(parts[1]); err != nil || json.Unmarshal(b, &claims) != nil {
		t.Fatalf("claims: %v", err)
	}
	if exp := time.Unix(claims.Exp, 0); claims.Aud != "https://web.push.apple.com" || claims.Sub != vapidContact || exp.Before(before.Add(12*time.Hour-time.Minute)) || exp.After(time.Now().Add(12*time.Hour)) {
		t.Errorf("claims %+v", claims)
	}

	subs, err := serve.PushSubs(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(subs) != 4 {
		t.Errorf("%d subscriptions left, want all but the pad's and the TV's", len(subs))
	}
	for _, s := range subs {
		if strings.HasSuffix(s.Endpoint, "/pad-token") || strings.HasSuffix(s.Endpoint, "/tv-token") {
			t.Error("a subscription the push service no longer knows is still there")
		}
	}

	// The key the page subscribes with is the one that signs
	_, got := call(t, srv, http.MethodGet, "/v1/manager/push", "", func(r *http.Request) { r.AddCookie(phone); r.Header.Set("Origin", srv.URL) })
	var st struct{ Key string }
	if _, k, _ := strings.Cut(h.Get("Authorization"), ", k="); json.Unmarshal([]byte(got), &st) != nil || st.Key == "" || st.Key != k {
		t.Errorf("the page gets another key than the one that signed: %s", got)
	}

	// The list names the devices that are still subscribed, and nothing of their subscriptions
	list, _, err := execute(t, "", "serve", "push")
	if err != nil || strings.Count(list, "\n") != 5 || !strings.HasPrefix(list, "phone notifications: on\n") || strings.Contains(list, "iPad") || strings.Contains(list, "token") {
		t.Errorf("list: %v\n%s", err, list)
	}
	for _, device := range []string{"iPhone", "Mac", "Watch", "Car"} {
		if !strings.Contains(list, device+"\n") {
			t.Errorf("the list lacks %s:\n%s", device, list)
		}
	}

	// Without the test's hook an address that isn't Apple's gets nothing
	pushAudience = func(e string) (string, error) { return "", os.ErrInvalid }
	stub.mu.Lock()
	clear(stub.got)
	stub.mu.Unlock()
	if out, err := run(); err == nil || strings.Contains(out, "sent\n") || len(stub.got) != 0 {
		t.Errorf("a refused address: %v, %d requests\n%s", err, len(stub.got), out)
	}
}

// A send that waits doesn't outlive the user's change: a device unpaired meanwhile, or one that subscribed anew, gets
// nothing, and nothing goes out once notifications are off
func TestPushTestRechecks(t *testing.T) {
	srv, dir := pushServer(t, serve.Tailnet)
	if _, _, err := execute(t, "", "serve", "push", "on"); err != nil {
		t.Fatal(err)
	}
	var during func()
	stub := newPushStub(t, map[string]func(http.ResponseWriter){"/phone-token": func(w http.ResponseWriter) {
		during()
		w.WriteHeader(http.StatusCreated)
	}})
	subscribe := func(device string) serve.PushSub {
		t.Helper()
		keys := newPushDeviceKeys(t)
		sub := serve.PushSub{PairID: pairID(t, dir, device), Endpoint: stub.URL + "/" + strings.ToLower(strings.TrimPrefix(device, "i")) + "-token", P256dh: keys.p256dh(), Auth: keys.secret(), Origin: "https://mac.example.ts.net"}
		if err := serve.SetPushSub(dir, sub); err != nil {
			t.Fatal(err)
		}
		return sub
	}
	for _, device := range []string{"iPhone", "iPad", "iPod"} { // the phone is sent to first
		pairDevice(t, srv, dir, device, "manager")
		subscribe(device)
	}
	got := func() string {
		t.Helper()
		stub.mu.Lock()
		defer stub.mu.Unlock()
		paths := slices.Sorted(maps.Keys(stub.got))
		clear(stub.got)
		return strings.Join(paths, " ")
	}

	during = func() {
		if dropped, err := serve.Unpair(dir, "iPad"); err != nil || len(dropped) != 1 {
			t.Errorf("unpair: %v, %v", dropped, err)
		}
		subscribe("iPod") // new keys: the message for the old ones is not sent
	}
	out, _, err := execute(t, "", "serve", "push", "test")
	if err == nil || !strings.Contains(err.Error(), "2 of 3") || got() != "/phone-token" {
		t.Errorf("a device unpaired and one subscribed anew while the first send waited: %v\n%s", err, out)
	}
	for _, want := range []string{"iPhone: sent\n", "iPad: unpaired or subscribed anew meanwhile: not sent\n", "iPod: unpaired or subscribed anew meanwhile: not sent\n"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in:\n%s", want, out)
		}
	}

	during = func() {
		if err := serve.PushSwitch(dir, false); err != nil {
			t.Error(err)
		}
	}
	out, _, err = execute(t, "", "serve", "push", "test")
	if err == nil || !strings.Contains(err.Error(), "turned off meanwhile") || got() != "/phone-token" {
		t.Errorf("turned off while the first send waited: %v\n%s", err, out)
	}
}

func TestPushOnlyTheUser(t *testing.T) {
	_, dir := pushServer(t, serve.Loopback)
	for _, args := range [][]string{{"on"}, {"off"}, {"test"}} {
		withTerminal(t, false)
		if _, _, err := execute(t, "", append([]string{"serve", "push"}, args...)...); err == nil || !strings.Contains(err.Error(), "outside a terminal") {
			t.Errorf("%v outside a terminal: %v", args, err)
		}
		withTerminal(t, true)
		t.Setenv("CLAUDECODE", "1")
		if _, _, err := execute(t, "", append([]string{"serve", "push"}, args...)...); err == nil || !strings.Contains(err.Error(), "agent's session") {
			t.Errorf("%v in an agent's session: %v", args, err)
		}
		t.Setenv("CLAUDECODE", "")
	}
	if on, err := serve.PushOn(dir); err != nil || on {
		t.Errorf("on after refusals: %v, %v", on, err)
	}
	if out, _, err := execute(t, "", "serve", "push"); err != nil || out != "phone notifications: off\n" {
		t.Errorf("list: %q, %v", out, err)
	}
	if _, _, err := execute(t, "", "serve", "push", "on"); err != nil {
		t.Fatal(err)
	}
	if out, _, err := execute(t, "", "serve", "push"); err != nil || out != "phone notifications: on\n" {
		t.Errorf("list: %q, %v", out, err)
	}
	if _, _, err := execute(t, "", "serve", "push", "off"); err != nil {
		t.Fatal(err)
	}
	if on, err := serve.PushOn(dir); err != nil || on {
		t.Errorf("on after off: %v, %v", on, err)
	}
}
