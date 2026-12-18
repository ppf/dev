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
	status := http.StatusCreated
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		seen, bodies = append(seen, r), append(bodies, string(b))
		w.WriteHeader(status)
	}))
	defer srv.Close()
	ctx := context.Background()
	const auth = "vapid t=x, k=y"

	got, err := Send(ctx, srv.Client(), srv.URL+"/token", []byte("body"), auth, "abc", 3600)
	if got != http.StatusCreated || err != nil {
		t.Fatalf("%d, %v, want 201", got, err)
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

	if _, err := Send(ctx, srv.Client(), srv.URL+"/token", nil, auth, "", 3600); err != nil {
		t.Fatal(err)
	}
	if _, ok := seen[1].Header["Topic"]; ok {
		t.Error("an empty topic still sends a Topic header")
	}

	status = http.StatusGone
	if got, err := Send(ctx, srv.Client(), srv.URL+"/token", nil, auth, "", 3600); got != http.StatusGone || err != nil {
		t.Errorf("%d, %v, want 410", got, err)
	}

	if _, err := Send(ctx, srv.Client(), srv.URL+"/token", nil, auth, "", 0); err == nil || len(seen) != 3 {
		t.Errorf("ttl 0: %v after %d requests, want an error and 3", err, len(seen))
	}

	srv.Close()
	_, err = Send(ctx, srv.Client(), srv.URL+"/secret-token", nil, auth, "", 3600)
	if err == nil || strings.Contains(err.Error(), "secret-token") {
		t.Errorf("a closed server: %v, want an error without the address's path", err)
	}
	// A bad address fails before any request, and is quoted by net/http's own error
	_, err = Send(ctx, srv.Client(), "https://x.example/secret-token\x7f", nil, auth, "", 3600)
	if err == nil || strings.Contains(err.Error(), "secret-token") {
		t.Errorf("a bad address: %v, want an error without the address's path", err)
	}
}
