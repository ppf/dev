package cmd

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/auto"
	"github.com/ppf/dev/internal/serve"
)

func TestServeAutoModeCLIAndEndpoints(t *testing.T) {
	setupBotDecisionsCLI(t, `
[[project]]
name = "alpha"
path = "/tmp/alpha"
[project.auto_mode]
enabled = true
todo = true
allow_actions = ["todo_answer"]
`)
	origTerm := hasTerminal
	hasTerminal = func() bool { return true }
	t.Cleanup(func() { hasTerminal = origTerm })

	dir := filepath.Join(os.Getenv("XDG_STATE_HOME"), "dev", "serve")
	cfg := serveConfig(io.Discard, dir, serve.Tailnet)
	cfg.ManagerState = func() (serve.ManagerState, error) { return serve.ManagerState{}, nil }
	cfg.ManagerStateWithLimit = nil
	srv := httptest.NewServer(serve.Handler(cfg))
	t.Cleanup(srv.Close)

	phoneCookie := pairDevice(t, srv, dir, "iPhone", "all")
	macCookie := pairDevice(t, srv, dir, "Chrome on Mac", "all")

	// CLI refuses Mac device.
	if _, _, err := runRootCLI("", "serve", "auto-mode", "on", "Chrome on Mac"); err == nil || !strings.Contains(err.Error(), "on a Mac") {
		t.Fatalf("serve auto-mode on Mac = %v, want on a Mac refusal", err)
	}
	// CLI grants phone device.
	out, _, err := runRootCLI("", "serve", "auto-mode", "on", "iPhone")
	if err != nil || !strings.Contains(out, "iPhone") {
		t.Fatalf("serve auto-mode on iPhone = %q, err=%v", out, err)
	}
	// Phone enables via HTTP.
	code, body := call(t, srv, http.MethodPost, "/v1/manager/auto-mode/on", `{"duration":"45m","bot_id":"bot-1"}`, func(r *http.Request) {
		r.AddCookie(phoneCookie)
	})
	var onSt auto.Status
	if code != http.StatusOK || json.Unmarshal([]byte(body), &onSt) != nil || !onSt.Active {
		t.Fatalf("phone POST on = %d %s", code, body)
	}

	// Mac can disable via HTTP.
	code, body = call(t, srv, http.MethodPost, "/v1/manager/auto-mode/off", `{}`, func(r *http.Request) {
		r.AddCookie(macCookie)
	})
	var offSt auto.Status
	if code != http.StatusOK || json.Unmarshal([]byte(body), &offSt) != nil || offSt.Active {
		t.Fatalf("mac POST off = %d %s", code, body)
	}

	// Phone re-enabling without bot_id (as /manager UI does) must preserve existing bot_id pin ("bot-1").
	code, body = call(t, srv, http.MethodPost, "/v1/manager/auto-mode/on", `{"duration":"30m"}`, func(r *http.Request) {
		r.AddCookie(phoneCookie)
	})
	var reOnSt auto.Status
	if code != http.StatusOK || json.Unmarshal([]byte(body), &reOnSt) != nil || !reOnSt.Active || reOnSt.BotID != "bot-1" {
		t.Fatalf("phone POST on without bot_id = %d %s, want active with preserved bot_id=bot-1", code, body)
	}
	call(t, srv, http.MethodPost, "/v1/manager/auto-mode/off", `{}`, func(r *http.Request) {
		r.AddCookie(macCookie)
	})

	// Audit endpoint filters stopped vs decided.
	st, err := auto.Open()
	if err != nil {
		t.Fatal(err)
	}
	_ = st.RecordStopped(auto.AuditEntry{At: time.Now(), Project: "alpha", ItemID: 1, GateCode: auto.GateClearOffer, Reason: "clear offer", Source: "pending"})
	code, body = call(t, srv, http.MethodGet, "/v1/manager/auto-mode/audit?filter=stopped", "", func(r *http.Request) {
		r.AddCookie(macCookie)
	})
	if code != http.StatusOK {
		t.Fatalf("GET audit = %d %s", code, body)
	}
	var auditResp serve.AutoModeAuditResponse
	if err := json.Unmarshal([]byte(body), &auditResp); err != nil {
		t.Fatal(err)
	}
	if auditResp.Total != 1 || len(auditResp.Entries) != 1 || auditResp.Entries[0].GateCode != auto.GateClearOffer {
		t.Fatalf("auditResp = %+v", auditResp)
	}
}
