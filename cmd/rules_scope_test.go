package cmd

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/rules"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

const secretReason = "alpha-private-feedback"

func decisionStores(t *testing.T, project, socket string) (boss, user todo.Store) {
	t.Helper()
	s, err := todo.DecisionStore(project, socket)
	if err != nil {
		t.Fatal(err)
	}
	return s.WithJournalActor("boss:boss-"+project, "cli"), s.WithJournalActor("user", "cli")
}

// answerAsks has the user answer n asks of type kind with pick, a second apart from at.
func answerAsks(t *testing.T, project, socket, kind, pick string, n int, at time.Time) {
	t.Helper()
	boss, user := decisionStores(t, project, socket)
	for i := range n {
		ts := at.Add(time.Duration(i) * time.Second)
		q := fmt.Sprintf("%s %s at %d?", kind, pick, ts.UnixNano())
		id, err := boss.Add(todo.Item{Text: q, Options: []string{"Run (Recommended)", "Skip"}, Type: kind}, ts)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := user.AnswerPick(id, q, pick, "", "cli", 0, ts.Add(time.Millisecond)); err != nil {
			t.Fatal(err)
		}
	}
}

func answerRefs(t *testing.T, project, socket, kind string) []string {
	t.Helper()
	s, _ := decisionStores(t, project, socket)
	recs, err := s.ReadDecisions(todo.DecisionReadOptions{IncludeAnswers: true}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	var refs []string
	for _, r := range recs {
		if r.Type == kind {
			refs = append(refs, fmt.Sprintf("%s:%d", r.Project, r.Seq))
		}
	}
	return refs
}

func tempFile(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "in.md")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func mustRun(t *testing.T, in string, args ...string) string {
	t.Helper()
	out, _, err := execute(t, in, args...)
	if err != nil {
		t.Fatalf("dev %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return out
}

func TestRulesReadsScopeFeedbackToItsProject(t *testing.T) {
	rulesDir, _, socket := setupLearningEnv(t)
	withTerminal(t, true)
	text := sampleRule("draft", "Drafty", "Rozstrzyga drafty.", "Warunek 1.")
	narrowed := sampleRule("draft", "Drafty", "Rozstrzyga drafty.", "Warunek 2.")
	writeTestRule(t, rulesDir, "_all", "1.md", text)
	writeTestRule(t, rulesDir, "_all", "2.md", sampleRule("local_check", "Testy", "Sprawdzenia.", "Warunek 1."))
	mustRun(t, "yes\n", "rules", "approve", "1")
	mustRun(t, "yes\n", "rules", "approve", "2")

	// Alpha's decision under the shared rule #1, which the user disagrees with.
	boss, _ := decisionStores(t, "alpha", socket)
	now := time.Now().Add(-time.Hour)
	id, err := boss.Add(todo.Item{Text: "Draft?", Options: []string{"Save (Recommended)", "Ask"}, Type: "draft"}, now)
	if err != nil {
		t.Fatal(err)
	}
	reason := todo.DecisionReason{Knew: "ready", Why: "fits", Basis: "rule:1", Unless: "VIP"}
	if _, err := boss.WithJournalActor("manager", "cli").SettleWithRule(id, "Draft?", "Save", reason, 1, func(todo.Item) bool { return false }, now); err != nil {
		t.Fatal(err)
	}
	recs, err := boss.ReadDecisions(todo.DecisionReadOptions{}, time.Now())
	if err != nil || len(recs) != 1 {
		t.Fatalf("decisions = %+v, %v", recs, err)
	}
	ref := fmt.Sprintf("alpha:%d", recs[0].Seq)
	mustRun(t, "", "todo", "rate", "alpha", fmt.Sprint(recs[0].Seq), "disagree", "--why-not", secretReason)
	mustRun(t, "", "rules", "propose", "1", "--direction", "narrow", "--file", tempFile(t, narrowed))

	// Evidence from both projects for the shared rule #2 and for a new kind.
	answerAsks(t, "alpha", socket, "local_check", "Run", 3, now)
	answerAsks(t, "beta", socket, "local_check", "Run", 2, now.Add(time.Minute))
	mustRun(t, "", "rules", "propose", "2", "--direction", "broaden", "--file", tempFile(t, sampleRule("local_check", "Testy", "Sprawdzenia.", "Warunek 2.")))
	answerAsks(t, "alpha", socket, "other", "Run", 3, now)
	answerAsks(t, "beta", socket, "other", "Run", 2, now.Add(time.Minute))
	alphaRefs := append(answerRefs(t, "alpha", socket, "local_check"), answerRefs(t, "alpha", socket, "other")...)
	betaRefs := append(answerRefs(t, "beta", socket, "local_check"), answerRefs(t, "beta", socket, "other")...)
	kindRefs := append(answerRefs(t, "alpha", socket, "other"), answerRefs(t, "beta", socket, "other")...)
	mustRun(t, "", "rules", "propose-kind", "ci_retry", "--rule-number", "12", "--refs", strings.Join(kindRefs, ","), "--pick", "Run",
		"--kind-file", tempFile(t, sampleKindDoc("ci_retry", "_all", "Ponowienie CI", "")),
		"--rule-file", tempFile(t, sampleRule("ci_retry", "Retry", "Ponawia.", "")))

	reads := [][]string{
		{"rules"}, {"rules", "--project", "beta"}, {"rules", "--json"},
		{"rules", "show", "1"}, {"rules", "show", "1", "--json"},
		{"rules", "show", "2"}, {"rules", "show", "2", "--json"},
		{"rules", "kinds"}, {"rules", "kinds", "--json"},
		{"rules", "show-kind", "ci_retry"}, {"rules", "show-kind", "ci_retry", "--json"},
	}
	readAll := func() string {
		t.Helper()
		var b strings.Builder
		for _, args := range reads {
			b.WriteString(mustRun(t, "", args...))
		}
		return b.String()
	}
	missing := func(out string, wants ...string) {
		t.Helper()
		for _, want := range wants {
			if !strings.Contains(out, want) {
				t.Errorf("output lacks %q", want)
			}
		}
	}
	leaks := func(out string, secrets ...string) {
		t.Helper()
		for _, secret := range secrets {
			if strings.Contains(out, secret) {
				t.Errorf("output shows %q", secret)
			}
		}
	}
	allAlpha := append([]string{secretReason, ref}, alphaRefs...)

	// The user reads everything.
	missing(readAll(), append(allAlpha, betaRefs...)...)

	t.Setenv("CLAUDECODE", "1")
	for name, scope := range map[string]func(*tmux.Client) (bool, string, error){
		"beta's boss": func(*tmux.Client) (bool, string, error) { return false, "beta", nil },
		"a worker":    func(*tmux.Client) (bool, string, error) { return false, "", errors.New("no coordinator") },
	} {
		t.Run(name, func(t *testing.T) {
			withRulesCallerScope(t, false, "")
			rulesCallerScope = scope
			out := readAll()
			leaks(out, allAlpha...)
			if name == "beta's boss" {
				missing(out, betaRefs...)
			} else {
				leaks(out, betaRefs...)
			}
			// The rule, its text, its paused state and the proposal stay readable.
			missing(out, "Warunek 1.", `"state": "paused"`, "State: paused", "Warunek 2.", "5/5 (5 user answers")
		})
	}

	t.Run("alpha's boss", func(t *testing.T) {
		withRulesCallerScope(t, false, "alpha")
		out := readAll()
		missing(out, allAlpha...)
		leaks(out, betaRefs...)
	})
	t.Run("the manager", func(t *testing.T) {
		withRulesCallerScope(t, true, "")
		missing(readAll(), append(allAlpha, betaRefs...)...)
	})
}

func TestRulesKindDisabledReasonStaysVisible(t *testing.T) {
	for _, via := range []string{"disable-kind", "rating"} {
		r := rules.Rule{State: rules.StatePaused, PausedVia: via, PausedReason: "kind disabled: ci_retry"}
		got := feedbackScope{project: "beta"}.rule(r).PausedReason
		if want := via == "disable-kind"; (got != "") != want {
			t.Errorf("reason of a pause via %s = %q, want shown %v", via, got, want)
		}
	}
	// An overrule's reference names its item when the journal can't be read.
	r := rules.Rule{PausedVia: "overrule", PausedReason: "why", PausedDecision: "beta:#7"}
	if got := (feedbackScope{project: "beta"}).rule(r); got.PausedReason == "" {
		t.Error("beta's own overrule is hidden from its boss")
	}
	if got := (feedbackScope{project: "alpha"}).rule(r); got.PausedReason != "" || got.PausedDecision != "" {
		t.Errorf("beta's overrule shown to alpha: %+v", got)
	}
}

// breakSource makes project's journal source binding unreadable.
func breakSource(t *testing.T, stateDir, project string) {
	t.Helper()
	p := filepath.Join(stateDir, "openbot", project, "source")
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(p, 0o700); err != nil {
		t.Fatal(err)
	}
}

func TestRulesApproveRefusesStaleBroadeningEvidence(t *testing.T) {
	setup := func(t *testing.T) (socket string) {
		rulesDir, _, socket := setupLearningEnv(t)
		withTerminal(t, true)
		writeTestRule(t, rulesDir, "alpha", "1.md", sampleRule("local_check", "Testy", "Sprawdzenia.", "Warunek 1."))
		mustRun(t, "yes\n", "rules", "approve", "1")
		answerAsks(t, "alpha", socket, "local_check", "Run", 5, time.Now().Add(-time.Hour))
		mustRun(t, "", "rules", "propose", "1", "--direction", "broaden", "--file", tempFile(t, sampleRule("local_check", "Testy", "Sprawdzenia.", "Warunek 2.")))
		return socket
	}
	refused := func(t *testing.T, out string, err error) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), "evidence") {
			t.Fatalf("approval on stale evidence = %v, want a refusal", err)
		}
		for _, want := range []string{"Streak: 0/5", "different_pick"} {
			if !strings.Contains(out, want) {
				t.Errorf("refusal doesn't show the current evidence %q:\n%s", want, out)
			}
		}
		if show := mustRun(t, "", "rules", "show", "1"); !strings.Contains(show, "State: active") || !strings.Contains(show, "Opis: ") || !strings.Contains(show, "-Warunek 1.") {
			t.Errorf("the rule changed:\n%s", show)
		}
	}

	t.Run("reset before the prompt", func(t *testing.T) {
		socket := setup(t)
		answerAsks(t, "alpha", socket, "local_check", "Skip", 1, time.Now().Add(-time.Minute))
		out, _, err := execute(t, "yes\n", "rules", "approve", "1")
		refused(t, out, err)
		if strings.Contains(out, `Type "yes"`) {
			t.Error("asked for a yes on stale evidence")
		}
	})
	t.Run("reset while the prompt is open", func(t *testing.T) {
		socket := setup(t)
		var out bytes.Buffer
		root := newRootCmd()
		root.SetOut(&out)
		root.SetIn(&mutatingReader{r: strings.NewReader("yes\n"), onRead: func() {
			answerAsks(t, "alpha", socket, "local_check", "Skip", 1, time.Now().Add(-time.Minute))
		}})
		root.SetArgs([]string{"rules", "approve", "1"})
		err := root.Execute()
		refused(t, out.String(), err)
	})
	for _, hidden := range []bool{false, true} {
		t.Run(fmt.Sprintf("reset in another project, its journal source unreadable %v", hidden), func(t *testing.T) {
			rulesDir, stateDir, socket := setupLearningEnv(t)
			withTerminal(t, true)
			writeTestRule(t, rulesDir, "_all", "1.md", sampleRule("local_check", "Testy", "Sprawdzenia.", "Warunek 1."))
			mustRun(t, "yes\n", "rules", "approve", "1")
			answerAsks(t, "alpha", socket, "local_check", "Run", 5, time.Now().Add(-time.Hour))
			mustRun(t, "", "rules", "propose", "1", "--direction", "broaden", "--file", tempFile(t, sampleRule("local_check", "Testy", "Sprawdzenia.", "Warunek 2.")))
			answerAsks(t, "beta", socket, "local_check", "Skip", 1, time.Now().Add(-time.Minute))
			if !hidden {
				out, _, err := execute(t, "yes\n", "rules", "approve", "1")
				refused(t, out, err)
				return
			}
			breakSource(t, stateDir, "beta")
			_, _, err := execute(t, "yes\n", "rules", "approve", "1")
			if err == nil || !strings.Contains(err.Error(), `"beta"`) {
				t.Fatalf("approval past beta's unreadable journal source = %v, want a refusal naming beta", err)
			}
			if show := mustRun(t, "", "rules", "show", "1"); !strings.Contains(show, "-Warunek 1.") {
				t.Errorf("the rule changed:\n%s", show)
			}
			// The decision history still shows the other projects.
			if out := mustRun(t, "", "todo", "decisions", "--all", "--answers"); !strings.Contains(out, "alpha:") {
				t.Errorf("alpha's decisions are gone:\n%s", out)
			}
		})
	}
	t.Run("more matching answers", func(t *testing.T) {
		socket := setup(t)
		answerAsks(t, "alpha", socket, "local_check", "Run", 1, time.Now().Add(-time.Minute))
		mustRun(t, "yes\n", "rules", "approve", "1")
		if show := mustRun(t, "", "rules", "show", "1"); !strings.Contains(show, "Warunek 2.") {
			t.Errorf("broadening not applied:\n%s", show)
		}
	})
}

func TestRulesApproveKindRefusesStaleEvidence(t *testing.T) {
	propose := func(t *testing.T, pick, projects string) (stateDir, socket string) {
		_, stateDir, socket = setupLearningEnv(t)
		withTerminal(t, true)
		answerAsks(t, "alpha", socket, "other", pick, 5, time.Now().Add(-time.Hour))
		mustRun(t, "", "rules", "propose-kind", "ci_retry", "--rule-number", "12", "--rule-scope", "alpha", "--pick", pick,
			"--refs", strings.Join(answerRefs(t, "alpha", socket, "other"), ","),
			"--kind-file", tempFile(t, sampleKindDoc("ci_retry", projects, "Ponowienie CI", "")),
			"--rule-file", tempFile(t, sampleRule("ci_retry", "Retry", "Ponawia.", "")))
		return stateDir, socket
	}

	t.Run("reset", func(t *testing.T) {
		_, socket := propose(t, "Run", "alpha")
		answerAsks(t, "alpha", socket, "other", "Skip", 1, time.Now().Add(-time.Minute))
		out, _, err := execute(t, "yes\n", "rules", "approve-kind", "ci_retry")
		if err == nil || !strings.Contains(err.Error(), "evidence") || !strings.Contains(out, "Streak: 0/5") {
			t.Fatalf("approve-kind on stale evidence = %v:\n%s", err, out)
		}
		if show := mustRun(t, "", "rules", "show-kind", "ci_retry"); !strings.Contains(show, "State: waiting") {
			t.Errorf("the kind changed:\n%s", show)
		}
	})
	t.Run("reset while the prompt is open", func(t *testing.T) {
		_, socket := propose(t, "Run", "alpha")
		var out bytes.Buffer
		root := newRootCmd()
		root.SetOut(&out)
		root.SetIn(&mutatingReader{r: strings.NewReader("yes\n"), onRead: func() {
			answerAsks(t, "alpha", socket, "other", "Skip", 1, time.Now().Add(-time.Minute))
		}})
		root.SetArgs([]string{"rules", "approve-kind", "ci_retry"})
		if err := root.Execute(); err == nil || !strings.Contains(err.Error(), "evidence") || !strings.Contains(out.String(), "Streak: 0/5") {
			t.Fatalf("approve-kind on evidence reset during the prompt = %v:\n%s", err, out.String())
		}
		if show := mustRun(t, "", "rules", "show-kind", "ci_retry"); !strings.Contains(show, "State: waiting") {
			t.Errorf("the kind changed:\n%s", show)
		}
	})
	t.Run("a listed project's journal lost its source", func(t *testing.T) {
		stateDir, socket := propose(t, "Run", "alpha, beta")
		answerAsks(t, "beta", socket, "other", "Skip", 1, time.Now().Add(-time.Minute))
		if err := os.Remove(filepath.Join(stateDir, "openbot", "beta", "source")); err != nil {
			t.Fatal(err)
		}
		if _, _, err := execute(t, "yes\n", "rules", "approve-kind", "ci_retry"); err == nil || !strings.Contains(err.Error(), `"beta"`) {
			t.Fatalf("approve-kind past beta's unbound journal = %v, want a refusal naming beta", err)
		}
	})
	t.Run("disable-kind lists decisions past an unreadable journal", func(t *testing.T) {
		stateDir, socket := propose(t, "Run", "alpha")
		mustRun(t, "yes\n", "rules", "approve-kind", "ci_retry")
		answerAsks(t, "beta", socket, "other", "Run", 1, time.Now().Add(-time.Minute))
		breakSource(t, stateDir, "beta")
		if out := mustRun(t, "", "rules", "disable-kind", "ci_retry"); strings.Contains(out, "unavailable") {
			t.Errorf("no recent decisions after disabling:\n%s", out)
		}
	})
	// The streak was of a pick other than the recommended one: the approval checks the same pick.
	t.Run("own pick still holds", func(t *testing.T) {
		propose(t, "Skip", "alpha")
		mustRun(t, "yes\n", "rules", "approve-kind", "ci_retry")
	})
}

func TestRulesApproveKindRefusesUnapprovedFileBeforePrompt(t *testing.T) {
	rulesDir, _, socket := setupLearningEnv(t)
	withTerminal(t, true)
	answerAsks(t, "alpha", socket, "other", "Run", 5, time.Now().Add(-time.Hour))
	mustRun(t, "", "rules", "propose-kind", "ci_retry", "--rule-number", "12", "--pick", "Run",
		"--refs", strings.Join(answerRefs(t, "alpha", socket, "other"), ","),
		"--kind-file", tempFile(t, sampleKindDoc("ci_retry", "alpha", "Ponowienie CI", "")),
		"--rule-file", tempFile(t, sampleRule("ci_retry", "Retry", "Ponawia.", "")))
	for _, text := range []string{"moje notatki\n", sampleKindDoc("ci_retry", "alpha", "Moje ponowienia", "")} {
		path := writeTestKind(t, rulesDir, "ci_retry.md", text)
		out, _, err := execute(t, "yes\n", "rules", "approve-kind", "ci_retry")
		if err == nil || !strings.Contains(err.Error(), "move it away") || strings.Contains(out, "Type \"yes\"") {
			t.Errorf("approve-kind over %q = %v, want a refusal before the prompt:\n%s", text, err, out)
		}
		if got, rerr := os.ReadFile(path); rerr != nil || string(got) != text {
			t.Errorf("file = %q, %v, want it untouched", got, rerr)
		}
	}
}
