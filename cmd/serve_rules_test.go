package cmd

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ppf/dev/internal/openbot"
	"github.com/ppf/dev/internal/rules"
	"github.com/ppf/dev/internal/serve"
)

func TestManagerRules(t *testing.T) {
	rulesDir, stateDir := setupRulesEnv(t)
	writeTestRule(t, rulesDir, "_all", "7.md", sampleRule("local_check", "Ponowienie", "Zdanie.", "Raz."))
	writeTestRule(t, rulesDir, "shop", "12.md", sampleRule("work_order", "Literówki", "Od razu.", ""))
	writeTestRule(t, rulesDir, "blog", "18.md", sampleRule("draft", "Zdjęcia", "Z katalogu.", ""))
	writeTestRule(t, rulesDir, "blog", "21.md", "no frontmatter\u202e here\r\n")
	writeTestRule(t, rulesDir, "shop", "30.md", sampleRule("work_order", "Wycofana", "Zdanie.", ""))
	gone := writeTestRule(t, rulesDir, "shop", "31.md", sampleRule("work_order", "Usunięta", "Zdanie.", "Stary tekst."))
	// Scopes the filter can't take, or whose name hides a character: their rules show, the filter doesn't offer them
	writeTestRule(t, rulesDir, "_old", "40.md", sampleRule("work_order", "Stara", "Zdanie.", ""))
	writeTestRule(t, rulesDir, "sh\u202eop", "41.md", sampleRule("work_order", "Ukryta", "Zdanie.", ""))
	store, err := rules.DefaultStore()
	if err != nil {
		t.Fatal(err)
	}
	approve := func(scope string, n int) {
		t.Helper()
		found, err := store.Find(n)
		if err != nil || len(found) != 1 {
			t.Fatalf("find %d: %v %v", n, found, err)
		}
		if _, err := store.Approve(scope, n, found[0].SHA256, "cli"); err != nil {
			t.Fatal(err)
		}
	}
	approve("_all", 7)
	approve("shop", 12)
	approve("shop", 30)
	approve("shop", 31)
	if found, _ := store.Find(30); len(found) == 1 {
		if _, err := store.Withdraw("shop", 30, found[0].ApprovedSHA256, "cli"); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Remove(gone); err != nil {
		t.Fatal(err)
	}
	writeTestRule(t, rulesDir, "_all", "7.md", sampleRule("local_check", "Ponowienie", "Zdanie.", "Trzy razy."))

	res, err := managerRules("")
	if err != nil {
		t.Fatal(err)
	}
	by := map[int]serve.ManagerRule{}
	for _, r := range res.Rules {
		n, err := strconv.Atoi(r.Number)
		if err != nil {
			t.Fatalf("rule number %q: %v", r.Number, err)
		}
		by[n] = r
	}
	if len(res.Rules) != 8 || res.Damaged || strings.Join(res.Projects, ",") != "blog,shop" {
		t.Fatalf("every rule: %d rules, damaged %v, projects %v", len(res.Rules), res.Damaged, res.Projects)
	}
	changed := by[7]
	if changed.State != "changed" || changed.Scope != "_all" || changed.ApprovedAt == nil || changed.ApprovedVia != "cli" ||
		!strings.Contains(changed.Diff, "-Raz.") || !strings.Contains(changed.Diff, "+Trzy razy.") || !strings.Contains(changed.Text, "Trzy razy.") {
		t.Errorf("a rule changed after its approval: %+v", changed)
	}
	if a := by[12]; a.State != "active" || a.Name != "Literówki" || a.Type != "work_order" || a.Pick != "recommended" || a.Summary != "Od razu." || a.Diff != "" ||
		!strings.Contains(a.Text, "## "+rules.Sections[0]) || a.Unseen {
		t.Errorf("an active rule: %+v", a)
	}
	if w := by[18]; w.State != "waiting" || w.ApprovedAt != nil {
		t.Errorf("a rule nobody approved: %+v", w)
	}
	bad := by[21]
	if bad.State != "invalid" || bad.Reason == "" || bad.Name != "21.md" || !bad.Unseen || !strings.Contains(bad.Text, "[U+202E]") || strings.ContainsAny(bad.Text, "\u202e\r") {
		t.Errorf("a broken rule with a character nobody sees: %+v", bad)
	}
	if w := by[30]; w.State != "withdrawn" || w.WithdrawnAt == nil || w.WithdrawnVia != "cli" || w.ApprovedAt == nil {
		t.Errorf("a withdrawn rule: %+v", w)
	}
	if d := by[31]; d.State != "deleted" || !strings.Contains(d.Text, "Stary tekst.") || d.Name != "Usunięta" {
		t.Errorf("a rule whose file is gone, with its last approved text: %+v", d)
	}
	if h := by[41]; !h.Unseen || h.Scope != "sh[U+202E]op" {
		t.Errorf("a scope with a character nobody sees: %+v", h)
	}
	raw, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), rulesDir) || strings.Contains(string(raw), `"path"`) {
		t.Errorf("the answer names a path on this machine:\n%s", raw)
	}

	res, err = managerRules("shop")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Rules) != 4 || res.Rules[0].Number != "7" || res.Rules[1].Number != "12" || strings.Join(res.Projects, ",") != "blog,shop" {
		t.Errorf("one project: %+v, projects %v; want its rule, the rule of all projects, and every project to pick from", res.Rules, res.Projects)
	}
	for _, bad := range []string{"../shop", "_old"} {
		var ref serve.Refused
		if _, err = managerRules(bad); !errors.As(err, &ref) || ref.Code != http.StatusBadRequest {
			t.Errorf("project %q is no name: %v, want a 400", bad, err)
		}
	}

	// The rules' approvals nobody can read: an error with the rules, none of them in use, and never an empty list
	if err := os.WriteFile(filepath.Join(stateDir, "rules", "approvals.jsonl"), []byte("corrupt\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, project := range []string{"", "shop"} {
		res, err = managerRules(project)
		if err != nil || !res.Damaged || len(res.Rules) == 0 {
			t.Fatalf("damaged approvals, project %q: %+v, %v", project, res, err)
		}
		for _, r := range res.Rules {
			if r.State != "invalid" || (r.Number != "21" && r.Number != "40" && r.Number != "41" && r.Reason != "its approvals can't be read") {
				t.Errorf("damaged approvals: rule %s is %s, reason %q; want invalid, without the file's path", r.Number, r.State, r.Reason)
			}
		}
	}

	// A rules folder nobody can read is an error too
	if err := os.RemoveAll(rulesDir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rulesDir, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if res, err = managerRules(""); err == nil {
		t.Errorf("a rules folder that is a file: %+v, want an error", res)
	}
}

// approvedRule writes scope's rule number and approves it as a terminal does; it returns the approved text's digest.
func approvedRule(t *testing.T, store *rules.Store, rulesDir, scope string, number int, name string) string {
	t.Helper()
	writeTestRule(t, rulesDir, scope, strconv.Itoa(number)+".md", sampleRule("work_order", name, "Zdanie.", ""))
	found, err := store.Find(number)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range found {
		if r.Scope == scope {
			if _, err := store.Approve(scope, number, r.SHA256, "cli"); err != nil {
				t.Fatal(err)
			}
			return r.SHA256
		}
	}
	t.Fatalf("rule %d of %s not found", number, scope)
	return ""
}

func TestManagerWithdrawRule(t *testing.T) {
	rulesDir, stateDir := setupRulesEnv(t)
	store, err := rules.DefaultStore()
	if err != nil {
		t.Fatal(err)
	}
	sha := approvedRule(t, store, rulesDir, "shop", 12, "Literówki")
	other := approvedRule(t, store, rulesDir, "blog", 16, "Zdjęcia")
	changed := approvedRule(t, store, rulesDir, "shop", 14, "Zmieniona")
	deleted := approvedRule(t, store, rulesDir, "shop", 15, "Usunięta")
	big := approvedRule(t, store, rulesDir, "shop", 9007199254740993, "Wielka")
	every := approvedRule(t, store, rulesDir, rules.AllScope, 7, "Wszędzie")
	hidden := approvedRule(t, store, rulesDir, "sh\u200bop", 17, "Ukryta")
	writeTestRule(t, rulesDir, "shop", "13.md", sampleRule("work_order", "Czeka", "Zdanie.", ""))
	writeTestRule(t, rulesDir, "shop", "14.md", sampleRule("work_order", "Zmieniona", "Inne zdanie.", ""))
	if err := os.Remove(filepath.Join(rulesDir, "shop", "15.md")); err != nil {
		t.Fatal(err)
	}
	found, err := store.Find(13)
	if err != nil || len(found) != 1 {
		t.Fatalf("find 13: %v %v", found, err)
	}
	unapproved := found[0].SHA256

	journal := func() []rules.Record {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(stateDir, "rules", "approvals.jsonl"))
		if err != nil {
			t.Fatal(err)
		}
		var recs []rules.Record
		for line := range strings.Lines(string(raw)) {
			var rec rules.Record
			if err := json.Unmarshal([]byte(line), &rec); err != nil {
				t.Fatal(err)
			}
			recs = append(recs, rec)
		}
		return recs
	}
	state := func(scope string, number int) rules.Rule {
		t.Helper()
		found, err := store.Find(number)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range found {
			if r.Scope == scope {
				return r
			}
		}
		t.Fatalf("rule %d of %s not found", number, scope)
		return rules.Rule{}
	}
	user := &openbot.Device{ID: "d1", Label: "Chrome on Mac"}
	before := len(journal())

	for _, tc := range []struct {
		why    string
		scope  string
		number string
		sha    string
		device *openbot.Device
		code   int
	}{
		{"no device", "shop", "12", sha, nil, http.StatusForbidden},
		{"a device with no name", "shop", "12", sha, &openbot.Device{}, http.StatusForbidden},
		{"no digest, which the store reads as any approval", "shop", "12", "", user, http.StatusBadRequest},
		{"a scope that is no name", "../shop", "12", sha, user, http.StatusBadRequest},
		{"no number", "shop", "", sha, user, http.StatusBadRequest},
		{"a number that is none", "shop", "0", sha, user, http.StatusBadRequest},
		{"a number written another way", "shop", "012", sha, user, http.StatusBadRequest},
		{"a number with more than digits", "shop", "12 ", sha, user, http.StatusBadRequest},
		{"the number a JS number would round 9007199254740993 to", "shop", "9007199254740992", big, user, http.StatusConflict},
		{"another text's digest", "shop", "12", changed, user, http.StatusConflict},
		{"a digest that is none", "shop", "12", "abc", user, http.StatusBadRequest},
		{"the digest of another project's rule", "shop", "12", other, user, http.StatusConflict},
		{"another project than the rule's", "blog", "12", sha, user, http.StatusConflict},
		{"another project's rule under this project's name", "shop", "16", other, user, http.StatusConflict},
		{"a rule nobody approved", "shop", "13", unapproved, user, http.StatusConflict},
		{"a rule changed since its approval", "shop", "14", changed, user, http.StatusConflict},
		{"a rule whose file is gone", "shop", "15", deleted, user, http.StatusConflict},
		{"no such rule", "shop", "99", sha, user, http.StatusConflict},
		{"a scope as the page writes a character nobody sees", "sh[U+200B]op", "17", hidden, user, http.StatusConflict},
	} {
		var ref serve.Refused
		if _, err := managerWithdrawRule(tc.scope, tc.number, tc.sha, tc.device); !errors.As(err, &ref) || ref.Code != tc.code {
			t.Errorf("%s: %v, want a %d", tc.why, err, tc.code)
		}
	}
	if got := len(journal()); got != before {
		t.Fatalf("refused withdrawals wrote %d records", got-before)
	}
	if a, b := state("shop", 12), state("shop", 14); a.State != rules.StateActive || b.State != rules.StateChanged {
		t.Fatalf("refused withdrawals changed the rules: %s, %s", a.State, b.State)
	}

	at, err := managerWithdrawRule("shop", "12", sha, user)
	if err != nil {
		t.Fatal(err)
	}
	recs := journal()
	last := recs[len(recs)-1]
	if !at.Equal(last.At) {
		t.Errorf("the withdrawal answers %s, want the record's own time %s", at, last.At)
	}
	if len(recs) != before+1 || last.Action != rules.ActionWithdraw || last.Scope != "shop" || last.Number != 12 || last.SHA256 != sha || last.Via != "web" {
		t.Fatalf("the withdrawal's record: %d new, last %+v", len(recs)-before, last)
	}
	if r := state("shop", 12); r.State != rules.StateWithdrawn || r.WithdrawnVia != "web" || r.Usable() {
		t.Errorf("the withdrawn rule: %+v", r)
	}
	if r := state("blog", 16); r.State != rules.StateActive {
		t.Errorf("another project's rule is %s, want it left active", r.State)
	}
	res, err := managerRules("")
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range res.Rules {
		if r.Number == "17" {
			if r.State != "active" || r.ApprovedSHA256 != "" || !r.Unseen {
				t.Errorf("an active rule whose scope the page can't send back as it is: %+v, want no digest, so the command and no button", r)
			}
			continue
		}
		if (r.ApprovedSHA256 != "") != (r.State == "active") || (r.Scope == "blog" && r.ApprovedSHA256 != other) {
			t.Errorf("rule %s of %s, %s, shows the digest %q: only an active rule has one to withdraw by", r.Number, r.Scope, r.State, r.ApprovedSHA256)
		}
	}

	// A number past 2^53 is withdrawn by its own digits
	if _, err := managerWithdrawRule("shop", "9007199254740993", big, user); err != nil || state("shop", 9007199254740993).State != rules.StateWithdrawn {
		t.Errorf("a rule with a number past 2^53: %v, state %s", err, state("shop", 9007199254740993).State)
	}
	before++

	// A rule of all projects is withdrawn under their scope
	if _, err := managerWithdrawRule(rules.AllScope, "7", every, user); err != nil || state(rules.AllScope, 7).State != rules.StateWithdrawn {
		t.Errorf("a rule of all projects: %v, state %s", err, state(rules.AllScope, 7).State)
	}
	before++

	// A second tap, or the same request sent again, writes nothing
	var ref serve.Refused
	if _, err := managerWithdrawRule("shop", "12", sha, user); !errors.As(err, &ref) || ref.Code != http.StatusConflict || len(journal()) != before+1 {
		t.Errorf("a second withdrawal: %v and %d records, want a 409 and no record", err, len(journal())-before-1)
	}

	// The terminal's withdrawal writes the same record but for its way
	if _, _, err := execute(t, "", "rules", "withdraw", "16", "--scope", "blog"); err != nil {
		t.Fatal(err)
	}
	recs = journal()
	cli := recs[len(recs)-1]
	if cli.Action != last.Action || cli.Via != "cli" || cli.SHA256 != other || (cli.Text == "") != (last.Text == "") {
		t.Errorf("the terminal's record %+v and the page's %+v differ in more than the rule and the way", cli, last)
	}
	for _, rec := range recs[before:] {
		if rec.Action != rules.ActionWithdraw {
			t.Errorf("the page wrote a record that is no withdrawal: %+v", rec)
		}
	}
}

// A rule whose file changes or goes while the withdrawal waits for the lock is left as it is.
func TestManagerWithdrawRuleChangedInTheQueue(t *testing.T) {
	for why, change := range map[string]func(path string) error{
		"changed": func(path string) error {
			return os.WriteFile(path, []byte(sampleRule("work_order", "Literówki", "Inne zdanie.", "")), 0o600)
		},
		"gone": os.Remove,
	} {
		t.Run(why, func(t *testing.T) {
			rulesDir, stateDir := setupRulesEnv(t)
			store, err := rules.DefaultStore()
			if err != nil {
				t.Fatal(err)
			}
			sha := approvedRule(t, store, rulesDir, "shop", 12, "Literówki")
			path := filepath.Join(rulesDir, "shop", "12.md")
			original, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			// A reader's lock: reading goes on beside it, the write waits
			lock, err := os.Open(filepath.Join(stateDir, "rules", "approvals.lock"))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = lock.Close() }()
			if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_SH); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() {
				_, err := managerWithdrawRule("shop", "12", sha, &openbot.Device{ID: "d1"})
				done <- err
			}()
			select {
			case err := <-done:
				t.Fatalf("the withdrawal did not wait for the lock: %v", err)
			case <-time.After(300 * time.Millisecond):
			}
			if err := change(path); err != nil {
				t.Fatal(err)
			}
			if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_UN); err != nil {
				t.Fatal(err)
			}
			var ref serve.Refused
			if err := <-done; !errors.As(err, &ref) || ref.Code != http.StatusConflict {
				t.Errorf("the withdrawal: %v, want a 409", err)
			}
			if err := os.WriteFile(path, original, 0o600); err != nil {
				t.Fatal(err)
			}
			found, err := store.Find(12)
			if err != nil || len(found) != 1 {
				t.Fatalf("find: %v %v", found, err)
			}
			if found[0].State != rules.StateActive {
				t.Errorf("with the approved text put back the rule is %s, want it still active", found[0].State)
			}
		})
	}
}

// Damaged kinds leave a rule of a built-in type active, so it can still be withdrawn.
func TestManagerWithdrawRuleBesideDamagedKinds(t *testing.T) {
	rulesDir, stateDir := setupRulesEnv(t)
	store, err := rules.DefaultStore()
	if err != nil {
		t.Fatal(err)
	}
	sha := approvedRule(t, store, rulesDir, "shop", 12, "Literówki")
	writeTestRule(t, rulesDir, "shop", "13.md", sampleRule("deploy", "Własny rodzaj", "Zdanie.", ""))
	writeTestKind(t, rulesDir, "deploy.md", sampleKindDoc("deploy", "shop", "Wdrożenie", ""))
	if err := os.WriteFile(store.KindApprovalsPath(), []byte("damaged\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := managerWithdrawRule("shop", "12", sha, &openbot.Device{ID: "d1"}); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(stateDir, "rules", "approvals.jsonl"))
	if err != nil || strings.Count(string(raw), `"withdraw"`) != 1 {
		t.Errorf("the journal: %s, %v; want one withdrawal", raw, err)
	}
}

// The whole server: the rates right is asked on each request, and a withdrawal reaches the store only with it.
func TestServeWithdrawRule(t *testing.T) {
	rulesDir, _ := setupRulesEnv(t)
	withTerminal(t, true)
	store, err := rules.DefaultStore()
	if err != nil {
		t.Fatal(err)
	}
	sha := approvedRule(t, store, rulesDir, "shop", 12, "Literówki")
	dir := filepath.Join(os.Getenv("XDG_STATE_HOME"), "dev", "serve")
	cfg := serveConfig(io.Discard, dir, serve.Loopback)
	cfg.Lists = func() (json.RawMessage, error) { return json.RawMessage(`[]`), nil }
	srv := httptest.NewServer(serve.Handler(cfg))
	t.Cleanup(srv.Close)
	mac := pairDevice(t, srv, dir, "Chrome on Mac", "all")
	body := `{"scope":"shop","number":"12","approved_sha256":"` + sha + `"}`
	with := func(c *http.Cookie) func(*http.Request) { return func(r *http.Request) { r.AddCookie(c) } }
	active := func() bool {
		t.Helper()
		found, err := store.Find(12)
		if err != nil || len(found) != 1 {
			t.Fatalf("find: %v %v", found, err)
		}
		return found[0].State == rules.StateActive
	}

	if code, text := call(t, srv, http.MethodPost, "/v1/manager/rules/withdraw", body, with(mac)); code != http.StatusForbidden || !strings.Contains(text, "dev serve rates") || !active() {
		t.Fatalf("a device without the rates right: %d %s, rule active %v", code, text, active())
	}
	if _, _, err := execute(t, "", "serve", "rates", "on", "Chrome on Mac ("+strings.TrimPrefix(srv.URL, "http://")+")"); err != nil {
		t.Fatal(err)
	}
	for why, edit := range map[string]func(*http.Request){
		"a token in place of the browser's cookie": func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+mac.Value) },
		"another site":   func(r *http.Request) { r.AddCookie(mac); r.Header.Set("Origin", "http://evil.example") },
		"no page header": func(r *http.Request) { r.AddCookie(mac); r.Header.Del("X-Dev-Page") },
	} {
		if code, text := call(t, srv, http.MethodPost, "/v1/manager/rules/withdraw", body, edit); code != http.StatusForbidden || !active() {
			t.Errorf("%s: %d %s, rule active %v; want a 403 and the rule left", why, code, text, active())
		}
	}
	for _, path := range []string{"/v1/manager/rules/approve", "/v1/manager/rules"} {
		if code, _ := call(t, srv, http.MethodPost, path, `{"scope":"shop","number":"12","sha256":"`+sha+`"}`, with(mac)); code != http.StatusNotFound && code != http.StatusMethodNotAllowed {
			t.Errorf("POST %s: %d, want no such route", path, code)
		}
	}
	if code, text := call(t, srv, http.MethodPost, "/v1/manager/rules/withdraw", body, with(mac)); code != http.StatusOK || active() {
		t.Fatalf("the user's device: %d %s, rule active %v", code, text, active())
	}
	if code, _ := call(t, srv, http.MethodPost, "/v1/manager/rules/withdraw", body, with(mac)); code != http.StatusConflict {
		t.Errorf("a second withdrawal: %d, want a 409", code)
	}
}

// A rule's number goes to the page as its digits: a JSON number past 2^53 would reach it as another rule's.
func TestManagerRuleNumberIsText(t *testing.T) {
	rulesDir, _ := setupRulesEnv(t)
	writeTestRule(t, rulesDir, "shop", "9007199254740993.md", sampleRule("work_order", "Wielka", "Zdanie.", ""))
	writeTestRule(t, rulesDir, "shop", "x.md", "no number\n")
	res, err := managerRules("")
	if err != nil || len(res.Rules) != 2 {
		t.Fatalf("rules: %+v, %v", res.Rules, err)
	}
	raw, err := json.Marshal(res.Rules)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(raw); strings.Count(got, `"number"`) != 1 || !strings.Contains(got, `"number":"9007199254740993"`) {
		t.Errorf("the rules' numbers: %s; want the big one as a string of its digits and none for the file without a number", got)
	}
}

// Approving a rule stays in the terminal: nothing dev serve is built from approves one.
func TestServeNeverApprovesARule(t *testing.T) {
	files, err := filepath.Glob("serve*.go")
	if err != nil || len(files) == 0 {
		t.Fatalf("dev serve's files: %v %v", files, err)
	}
	approves := regexp.MustCompile(`\.Approve\w*\(`)
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if found := approves.FindString(string(raw)); found != "" {
			t.Errorf("%s calls %s: the page withdraws an approval and never gives one", f, found)
		}
	}
}
