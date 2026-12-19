package cmd

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ppf/dev/internal/openbot"
	"github.com/ppf/dev/internal/serve"
)

func ratesServer(t *testing.T, kind serve.Kind) (srv *httptest.Server, dir string, actions *[]string) {
	t.Helper()
	dir = filepath.Join(os.Getenv("XDG_STATE_HOME"), "dev", "serve")
	cfg := serveConfig(io.Discard, dir, kind)
	cfg.Lists = func() (json.RawMessage, error) { return json.RawMessage(`[]`), nil }
	cfg.ManagerState = func() (serve.ManagerState, error) { return serve.ManagerState{}, nil }
	cfg.ManagerStateWithLimit = nil
	actions = new([]string)
	cfg.ManagerRateDecision = func(project string, seq uint64, verdict, whyNot, pick string, d *openbot.Device) (serve.ManagerDecisionRateResult, error) {
		*actions = append(*actions, "decision:"+d.Label)
		return serve.ManagerDecisionRateResult{OK: true, Project: project, Seq: seq}, nil
	}
	cfg.ManagerRateHandoff = func(id, verdict, whyNot string, d *openbot.Device) (serve.ManagerRateResult, error) {
		*actions = append(*actions, "handoff:"+d.Label)
		return serve.ManagerRateResult{OK: true, ID: id}, nil
	}
	cfg.Overrule = func(boss string, id int, text, option, reason string, d *openbot.Device) error {
		*actions = append(*actions, "overrule:"+d.Label)
		return nil
	}
	cfg.ManagerWithdrawRule = func(scope, number, sha string, d *openbot.Device) (time.Time, error) {
		*actions = append(*actions, "withdraw:"+d.Label)
		return time.Time{}, nil
	}
	srv = httptest.NewServer(serve.Handler(cfg))
	t.Cleanup(srv.Close)
	return srv, dir, actions
}

func TestServeRatesRight(t *testing.T) {
	setupRulesEnv(t)
	withTerminal(t, true)
	srv, dir, actions := ratesServer(t, serve.Loopback)
	host := strings.TrimPrefix(srv.URL, "http://")
	mac := "Chrome on Mac (" + host + ")"
	bot := "Chrome on Mac (bot) (" + host + ")"
	macCookie := pairDevice(t, srv, dir, "Chrome on Mac", "all")
	botCookie := pairDevice(t, srv, dir, "Chrome on Mac (bot)", "all")
	with := func(c *http.Cookie) func(*http.Request) { return func(r *http.Request) { r.AddCookie(c) } }

	endpoints := []struct {
		path string
		body string
	}{
		{"/v1/manager/decisions/rate", `{"project":"dev","seq":1,"verdict":"agree"}`},
		{"/v1/manager/handoffs/rate", `{"id":"H1","verdict":"agree"}`},
		{"/v1/overrule", `{"boss":"boss-dev","id":1,"text":"Ship?","option":"Hold"}`},
		{"/v1/manager/rules/withdraw", `{"scope":"dev","number":"1","approved_sha256":"abc"}`},
	}

	// Newly paired devices start with rates=no (even with --scope all).
	for _, ep := range endpoints {
		if code, body := call(t, srv, http.MethodPost, ep.path, ep.body, with(macCookie)); code != http.StatusForbidden || !strings.Contains(body, "dev serve rates") {
			t.Errorf("mac %s before on: %d %s", ep.path, code, body)
		}
		if code, _ := call(t, srv, http.MethodPost, ep.path, ep.body, with(botCookie)); code != http.StatusForbidden {
			t.Errorf("bot %s before on: %d", ep.path, code)
		}
	}
	if _, body := call(t, srv, http.MethodGet, "/v1/manager/state", "", with(macCookie)); strings.Contains(body, `"may_rate": true`) {
		t.Errorf("state before on unexpectedly has may_rate=true: %s", body)
	}
	if _, body := call(t, srv, http.MethodGet, "/v1/board", "", with(macCookie)); strings.Contains(body, `"may_rate": true`) {
		t.Errorf("board before on unexpectedly has may_rate=true: %s", body)
	}

	// dev serve rates on allows onMac browsers (unlike answers).
	if out, _, err := execute(t, "", "serve", "rates", "on", mac); err != nil || out != mac+" can now rate and overrule decisions\n" {
		t.Fatalf("rates on: %q %v", out, err)
	}
	if _, body := call(t, srv, http.MethodGet, "/v1/manager/state", "", with(macCookie)); !strings.Contains(body, `"may_rate": true`) {
		t.Errorf("state after on missing may_rate=true: %s", body)
	}
	if _, body := call(t, srv, http.MethodGet, "/v1/board", "", with(macCookie)); !strings.Contains(body, `"may_rate": true`) {
		t.Errorf("board after on missing may_rate=true: %s", body)
	}

	// mac succeeds on every endpoint; bot still gets 403.
	for _, ep := range endpoints {
		if code, body := call(t, srv, http.MethodPost, ep.path, ep.body, with(macCookie)); code != http.StatusOK {
			t.Errorf("mac %s after on: %d %s", ep.path, code, body)
		}
		if code, _ := call(t, srv, http.MethodPost, ep.path, ep.body, with(botCookie)); code != http.StatusForbidden {
			t.Errorf("bot %s: %d, want 403", ep.path, code)
		}
	}
	if len(*actions) != 4 {
		t.Errorf("actions = %v, want 4", *actions)
	}

	// dev serve rates and dev serve devices list rates=yes/no accurately.
	if out, _, err := execute(t, "", "serve", "rates"); err != nil || !strings.Contains(out, "yes  "+mac+"  paired ") || !strings.Contains(out, "no   "+bot+"  paired ") {
		t.Errorf("serve rates output = %q, err = %v", out, err)
	}
	if out, _, err := execute(t, "", "serve", "devices"); err != nil ||
		!strings.Contains(out, mac+"  answers=no  questions=no  rates=yes  paired ") ||
		!strings.Contains(out, bot+"  answers=no  questions=no  rates=no  paired ") {
		t.Errorf("serve devices output = %q, err = %v", out, err)
	}

	// Plain HTTP LAN refuses rates even with ScopeRates.
	lan, _, lanActions := ratesServer(t, serve.LAN)
	lanCookie := *macCookie
	lanCookie.Name = "dev_session_" + lan.URL[strings.LastIndex(lan.URL, ":")+1:]
	for _, ep := range endpoints {
		if code, _ := call(t, lan, http.MethodPost, ep.path, ep.body, with(&lanCookie)); code != http.StatusForbidden {
			t.Errorf("LAN %s: %d, want 403", ep.path, code)
		}
	}
	if len(*lanActions) != 0 {
		t.Errorf("LAN actions = %v, want none", *lanActions)
	}

	// dev serve rates off revokes access at once; re-pairing under the same name starts with rates=no.
	if out, _, err := execute(t, "", "serve", "rates", "off", mac); err != nil || out != mac+" can no longer rate or overrule decisions\n" {
		t.Fatalf("rates off: %q %v", out, err)
	}
	for _, ep := range endpoints {
		if code, _ := call(t, srv, http.MethodPost, ep.path, ep.body, with(macCookie)); code != http.StatusForbidden {
			t.Errorf("mac %s after off: %d, want 403", ep.path, code)
		}
	}
	if _, _, err := execute(t, "", "serve", "rates", "on", mac); err != nil {
		t.Fatal(err)
	}
	repaired := pairDevice(t, srv, dir, "Chrome on Mac", "all")
	if code, _ := call(t, srv, http.MethodPost, "/v1/overrule", `{"boss":"boss-dev","id":1,"text":"Ship?","option":"Hold"}`, with(repaired)); code != http.StatusForbidden {
		t.Errorf("repaired mac /v1/overrule: %d, want 403", code)
	}
}

func TestServeRatesRefused(t *testing.T) {
	setupRulesEnv(t)
	srv, dir, _ := ratesServer(t, serve.Loopback)
	at := " (" + strings.TrimPrefix(srv.URL, "http://") + ")"
	pairDevice(t, srv, dir, "Chrome on Mac", "all")
	file := filepath.Join(dir, "sessions.json")
	before, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name, device, env, want string
		terminal                bool
	}{
		{"an agent's session", "Chrome on Mac" + at, "CLAUDECODE", "refused in an agent's session", true},
		{"a worker dev started", "Chrome on Mac" + at, "DEV_AGENT", "refused in an agent's session", true},
		{"OpenBot", "Chrome on Mac" + at, "OPENBOT_AGENT_PROCESS", "bot callers may only", true},
		{"another bot", "Chrome on Mac" + at, "DEV_BOT_PROCESS", "bot callers may only", true},
		{"no terminal", "Chrome on Mac" + at, "", "refused outside a terminal", false},
		{"no such device", "Chrome on Mac", "", "no paired device named", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			withTerminal(t, tt.terminal)
			if tt.env != "" {
				t.Setenv(tt.env, "1")
			}
			if _, _, err := execute(t, "", "serve", "rates", "on", tt.device); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("on: %v, want %q", err, tt.want)
			}
			if tt.env != "" || !tt.terminal {
				if _, _, err := execute(t, "", "serve", "rates", "off", tt.device); err == nil || !strings.Contains(err.Error(), tt.want) {
					t.Errorf("off: %v, want %q", err, tt.want)
				}
			}
		})
	}
	if after, err := os.ReadFile(file); err != nil || !bytes.Equal(before, after) {
		t.Errorf("a refused call changed the sessions: %v", err)
	}
}

func TestServeRatesNotPaired(t *testing.T) {
	setupRulesEnv(t)
	for _, flag := range []string{"rates", "board,rates", "all,rates"} {
		if scopes, err := parseServeScopes(flag); err == nil {
			t.Errorf("--scope %s gave %q", flag, scopes)
		}
	}
	srv, dir, _ := ratesServer(t, serve.Loopback)
	code, err := serve.NewScopedCode(dir, []string{"board", "dialogs", "manager", "rates"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if status, body := call(t, srv, http.MethodPost, "/v1/pair", `{"code":"`+code+`","device":"Chrome on Mac"}`, func(*http.Request) {}); status != http.StatusOK {
		t.Fatalf("pair: %d %s", status, body)
	}
	if devices, err := serve.Devices(dir); err != nil || len(devices) != 1 || devices[0].Rates {
		t.Errorf("devices %+v %v", devices, err)
	}
}

func TestServeSetRatesConcurrent(t *testing.T) {
	setupRulesEnv(t)
	srv, dir, _ := ratesServer(t, serve.Loopback)
	at := " (" + strings.TrimPrefix(srv.URL, "http://") + ")"
	pairDevice(t, srv, dir, "Chrome on Mac", "all")
	pairDevice(t, srv, dir, "iPhone", "all")
	var wg sync.WaitGroup
	for _, device := range []string{"Chrome on Mac", "iPhone"} {
		wg.Go(func() {
			for i := range 41 {
				if err := serve.SetRates(dir, device+at, i%2 == 0); err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
	if devices, err := serve.Devices(dir); err != nil || len(devices) != 2 || !devices[0].Rates || !devices[1].Rates {
		t.Errorf("devices %+v %v", devices, err)
	}
}
