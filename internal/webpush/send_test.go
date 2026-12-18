package webpush

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSend(t *testing.T) {
	var seen []*http.Request
	var bodies []string
	status, reply := http.StatusCreated, ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		seen, bodies = append(seen, r), append(bodies, string(b))
		w.WriteHeader(status)
		_, _ = io.WriteString(w, reply)
	}))
	defer srv.Close()
	ctx := context.Background()
	const auth = "vapid t=x, k=y"

	got, why, err := Send(ctx, srv.Client(), srv.URL+"/token", []byte("body"), auth, "abc", 3600)
	if got != http.StatusCreated || why != "" || err != nil {
		t.Fatalf("%d, %q, %v, want 201", got, why, err)
	}
	r := seen[0]
	if r.Method != http.MethodPost || bodies[0] != "body" {
		t.Errorf("%s %q, want POST body", r.Method, bodies[0])
	}
	for h, want := range map[string]string{
		"Content-Encoding": "aes128gcm", "Content-Type": "application/octet-stream", "TTL": "3600", "Urgency": "high",
		"Authorization": auth, "Topic": "abc",
	} {
		if r.Header.Get(h) != want {
			t.Errorf("%s: %q, want %q", h, r.Header.Get(h), want)
		}
	}

	if _, _, err := Send(ctx, srv.Client(), srv.URL+"/token", nil, auth, "", 3600); err != nil {
		t.Fatal(err)
	}
	if _, ok := seen[1].Header["Topic"]; ok {
		t.Error("an empty topic still sends a Topic header")
	}

	status, reply = http.StatusGone, `{"reason":"Unregistered"}`
	if got, why, err := Send(ctx, srv.Client(), srv.URL+"/token", nil, auth, "", 3600); got != http.StatusGone || why != "Unregistered" || err != nil {
		t.Errorf("%d, %q, %v, want 410 Unregistered", got, why, err)
	}
	// A reason that is no plain word could draw on the terminal or quote the address
	for _, reply = range []string{`{"reason":"\u001b[2Jgone"}`, `{"reason":"see /token"}`, `{"reason":"` + strings.Repeat("a", 65) + `"}`, "<html>", `{"reason":7}`} {
		if got, why, err := Send(ctx, srv.Client(), srv.URL+"/token", nil, auth, "", 3600); got != http.StatusGone || why != "" || err != nil {
			t.Errorf("%s: %d, %q, %v, want 410 and no reason", reply, got, why, err)
		}
	}
	asked := len(seen)

	if _, _, err := Send(ctx, srv.Client(), srv.URL+"/token", nil, auth, "", 0); err == nil || len(seen) != asked {
		t.Errorf("ttl 0: %v after %d requests, want an error and %d", err, len(seen), asked)
	}

	srv.Close()
	_, _, err = Send(ctx, srv.Client(), srv.URL+"/secret-token", nil, auth, "", 3600)
	if err == nil || strings.Contains(err.Error(), "secret-token") {
		t.Errorf("a closed server: %v, want an error without the address's path", err)
	}
	// A bad address fails before any request, and is quoted by net/http's own error
	_, _, err = Send(ctx, srv.Client(), "https://x.example/secret-token\x7f", nil, auth, "", 3600)
	if err == nil || strings.Contains(err.Error(), "secret-token") {
		t.Errorf("a bad address: %v, want an error without the address's path", err)
	}
}
