//go:build integration

package integration

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ppf/dev/internal/routines"
)

// routineTask has what a delivery could change: indents, blank lines, quotes, a tab and non-ASCII text.
const routineTask = "Sprawdź listę \"dev\":\n\n  1. `one` $HOME\n\t2. zażółć\n- dev boss inbox: nothing"

// tuiStub builds a claude and an agy that draw their empty input box, take each bracketed paste as a prompt, log it
// and their hooks' output, and run dev's hooks as the real ones do. Claude's turn costs USD 1.25.
func tuiStub(t *testing.T, dir string) {
	t.Helper()
	src := t.TempDir()
	writeFile(t, filepath.Join(src, "main.go"), `package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const dev = `+strconv.Quote(devBin)+`

var name = filepath.Base(os.Args[0])

// turn is how long a turn takes; DEV_STUB_TURN makes it long enough for a note to come before its Stop.
var turn = 200 * time.Millisecond

func logJSON(kind, text string) {
	f, err := os.OpenFile(os.Getenv("DEV_STUB_LOG")+".json", os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	_ = json.NewEncoder(f).Encode(map[string]string{"agent": name, "kind": kind, "text": text})
}

func run(in map[string]any, args ...string) string {
	data, _ := json.Marshal(in)
	cmd := exec.Command(dev, args...)
	cmd.Stdin = strings.NewReader(string(data))
	out, _ := cmd.Output()
	logJSON("hook", string(out))
	return string(out)
}

func hook(state, event, prompt string) {
	if name == "agy" {
		run(map[string]any{"hookEventName": event, "invocationNum": 0, "lastUserInput": prompt, "conversationId": "c1"}, "state", "--agy", state)
		return
	}
	in := map[string]any{"hook_event_name": event, "source": "startup", "session_id": "s1", "prompt": prompt}
	// A Stop that dev blocks with notes is one more turn, as in Claude: left out, the pane stays working for good
	if strings.Contains(run(in, "state", state), "\"decision\":\"block\"") {
		time.Sleep(turn)
		in["stop_hook_active"] = true
		run(in, "state", state)
	}
}

func main() {
	if len(os.Args) > 1 && !strings.HasPrefix(os.Args[1], "-") {
		if os.Args[1] == "models" {
			fmt.Println("gemini-3.8-flash-high\tGemini 3.8 Flash (High)")
			return
		}
		os.Exit(1)
	}
	logJSON("start", strings.Join(os.Args[1:], " "))
	if d, err := time.ParseDuration(os.Getenv("DEV_STUB_TURN")); err == nil {
		turn = d
	}
	if os.Getenv("DEV_STUB_HANG") != "" {
		time.Sleep(time.Hour)
	}
	stty := exec.Command("stty", "raw", "-echo")
	stty.Stdin = os.Stdin
	_ = stty.Run()
	rule := strings.Repeat("─", 40)
	draw := func() {
		box := rule + "\r\n❯ \r\n" + rule + "\r\n"
		if name == "agy" {
			box = rule + "\r\n>\r\n" + rule + "\r\n? for shortcuts\r\n"
		}
		fmt.Print("\x1b[H\x1b[2J\x1b[?2004h" + box)
	}
	draw()
	if name == "claude" {
		hook("idle", "SessionStart", "")
	}
	in := bufio.NewReader(os.Stdin)
	var got strings.Builder
	for {
		b, err := in.ReadByte()
		if err != nil {
			return
		}
		got.WriteByte(b)
		p := got.String()
		if b != '\r' || strings.Contains(p, "\x1b[200~") && !strings.Contains(p, "\x1b[201~") {
			continue
		}
		got.Reset()
		p = strings.TrimSuffix(p, "\r")
		if _, after, ok := strings.Cut(p, "\x1b[200~"); ok {
			p, _, _ = strings.Cut(after, "\x1b[201~")
		}
		// tmux pastes a line end as a carriage return
		p = strings.ReplaceAll(p, "\r", "\n")
		logJSON("prompt", p)
		if name == "agy" {
			hook("working", "PreInvocation", p)
		} else {
			hook("working", "UserPromptSubmit", p)
			run(map[string]any{"session_id": "s1", "cost": map[string]any{"total_cost_usd": 1.25}}, "statusline")
		}
		time.Sleep(turn)
		draw()
		hook("idle", "Stop", p)
	}
}
`)
	if err := os.Remove(filepath.Join(dir, "claude")); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"claude", "agy"} {
		build := exec.Command("go", "build", "-o", filepath.Join(dir, name), "main.go")
		build.Dir = src
		if out, err := build.CombinedOutput(); err != nil {
			t.Fatalf("build %s stub: %v\n%s", name, err, out)
		}
	}
}

type routineRig struct {
	*devServer
	env   []string
	cfg   string
	store routines.Store
}

// newRoutineRig is a private tmux server, home, config and state with project p, open to every agent.
func newRoutineRig(t *testing.T) *routineRig {
	t.Helper()
	d := newDevServer(t, "set -g @dev_notify off\n")
	stubs := filepath.SplitList(d.path)[0]
	tuiStub(t, stubs)
	codexTUIStub(t, stubs)
	stubDir, codexHome := filepath.Join(d.tmp, "codexstub"), filepath.Join(d.tmp, "codexhome")
	hooksFile := filepath.Join(codexHome, "hooks.json")
	writeFile(t, filepath.Join(stubDir, "queue"), "")
	writeFile(t, filepath.Join(codexHome, "config.toml"), codexTrust(hooksFile))
	writeFile(t, hooksFile, codexHooks+codexStartHook+"}}")
	repo, cfg, home := tempDir(t), t.TempDir(), t.TempDir()
	git(t, repo, "init", "-q")
	agyHooks := `{"dev":{"PreInvocation":[{"type":"command","command":"dev state --agy working"}],"PreToolUse":[{"type":"command","command":"dev state --agy working"}],"Stop":[{"type":"command","command":"dev state --agy idle"}]}}`
	writeFile(t, filepath.Join(repo, ".agents/hooks.json"), agyHooks)
	writeFile(t, filepath.Join(cfg, "dev", "manager", ".agents/hooks.json"), agyHooks)
	writeFile(t, filepath.Join(cfg, "dev", "projects.toml"), "[[project]]\nname = \"p\"\npath = \""+repo+"\"\nagents = [\"codex\", \"agy\"]\n")
	vars := map[string]string{"CODEX_STUB_DIR": stubDir, "DEV_BIN": devBin, "CODEX_HOME": codexHome, "XDG_CONFIG_HOME": cfg, "HOME": home}
	env := d.scriptEnv("TMUX_PANE=", "CLAUDECODE=", "DEV_AGENT=")
	for k, v := range vars {
		d.T("set-environment", "-g", k, v)
		env = append(env, k+"="+v)
	}
	return &routineRig{devServer: d, env: slices.Clip(env), cfg: cfg,
		store: routines.Store{ConfigPath: filepath.Join(cfg, "dev", "routines.toml"), StateDir: filepath.Join(d.tmp, "state", "dev", "routines"),
			Now: func() time.Time { return time.Now().Add(-23 * time.Hour) }}}
}

func (r *routineRig) define(t *testing.T, target, kind, model, effort, schedule, task string) {
	t.Helper()
	body := fmt.Sprintf("[[routine]]\nid = \"daily\"\nschedule = %q\ntarget = %q\nagent = %q\nmodel = %q\ncost_cap_usd_cents = 100\n", schedule, target, kind, model)
	if project, ok := strings.CutPrefix(target, "boss-"); ok {
		body += fmt.Sprintf("project = %q\n", project)
	}
	if effort != "" {
		body += fmt.Sprintf("effort = %q\n", effort)
	}
	writeFile(t, r.store.ConfigPath, body+"task = '''"+task+"'''\ndone = 'Reported'\n")
}

// approve approves the routine as of 23 hours ago.
func (r *routineRig) approve(t *testing.T) {
	t.Helper()
	e, err := r.store.Find("daily")
	if err == nil {
		err = r.store.Approve(e)
	}
	if err != nil {
		t.Fatal(err)
	}
}

func (r *routineRig) poll(t *testing.T) {
	t.Helper()
	if _, errOut, status := runDev(r.env, "", "channels", "poll"); status != "0" {
		t.Fatalf("poll: %s %s", status, errOut)
	}
}

func (r *routineRig) tick(t *testing.T) {
	t.Helper()
	if _, errOut, status := runDev(r.env, "", "routines", "tick"); status != "0" {
		t.Fatalf("tick: %s %s", status, errOut)
	}
}

func (r *routineRig) last(t *testing.T) routines.Run {
	t.Helper()
	runs, err := r.store.Runs()
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) == 0 {
		return routines.Run{}
	}
	return runs[len(runs)-1]
}

// deliveredAgo moves the last run's delivery back, not while a tick the poll started still writes it.
func (r *routineRig) deliveredAgo(t *testing.T, ago time.Duration) {
	t.Helper()
	lock, err := os.Open(filepath.Join(r.store.StateDir, "tick.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Close() }()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	runs, err := r.store.Runs()
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now().Add(-ago)
	runs[len(runs)-1].Deliver = &at
	data, _ := json.Marshal(runs)
	writeFile(t, filepath.Join(r.store.StateDir, "runs.json"), string(data))
}

func (r *routineRig) log() string {
	data, _ := os.ReadFile(filepath.Join(r.store.StateDir, "tick.log"))
	return string(data)
}

// given is every text the stubs got: typed or pasted prompts, hook output, and what Codex's rollout holds.
func (r *routineRig) given(t *testing.T) (all []string) {
	t.Helper()
	data, _ := os.ReadFile(r.stubLog + ".json")
	for line := range strings.Lines(string(data)) {
		var e struct{ Kind, Text string }
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatal(err)
		}
		if e.Kind != "start" {
			all = append(all, e.Text)
		}
	}
	data, _ = os.ReadFile(filepath.Join(r.tmp, "codexstub", "rollout.jsonl"))
	for line := range strings.Lines(string(data)) {
		var m struct {
			Payload struct{ Content []struct{ Text string } }
		}
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatal(err)
		}
		for _, c := range m.Payload.Content {
			all = append(all, c.Text)
		}
	}
	return all
}

func (r *routineRig) wantOnce(t *testing.T, task string) {
	t.Helper()
	n := 0
	for _, text := range r.given(t) {
		n += strings.Count(text, "Task:\n"+task+"\nDone when:\nReported")
	}
	check(t, "the exact text, once", strconv.Itoa(n), "1")
}

// The minute tick starts a closed boss or manager on the approved agent, model and effort, hands it the approved text
// once at its time, and records the run.
func TestRoutineStartsClosedTarget(t *testing.T) {
	// turn: a long one lets the note of the passed cap come while the task's turn runs, so its Stop hands it over
	for _, tt := range []struct{ name, target, kind, model, effort, cost, turn string }{
		{"claude", "boss-p", "claude", "opus", "high", "USD 1.25", ""},
		{"codex", "boss-p", "codex", "gpt-6.3-astra", "medium", "unknown", ""},
		{"agy", "boss-p", "agy", "gemini-3.8-flash-high", "", "unknown", ""},
		{"manager claude", "manager", "claude", "opus", "medium", "USD 1.25", "3s"},
		{"manager agy", "manager", "agy", "gemini-3.8-flash-high", "", "unknown", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := newRoutineRig(t)
			if tt.turn != "" {
				r.T("set-environment", "-g", "DEV_STUB_TURN", tt.turn)
			}
			// Only the first waits for its minute to come: the others are due from the start
			at := time.Now()
			if tt.name == "claude" {
				at = at.Add(time.Minute)
			}
			r.define(t, tt.target, tt.kind, tt.model, tt.effort, "daily "+at.Format("15:04"), routineTask)
			r.approve(t)
			if tt.name == "claude" {
				r.tick(t)
				if r.last(t).Routine != "" && time.Now().Format("15:04") < at.Format("15:04") {
					t.Fatal("❌ ran before its time")
				}
				for time.Now().Format("15:04") != at.Format("15:04") {
					time.Sleep(time.Second)
				}
			}
			r.poll(t)
			defer func() {
				if t.Failed() {
					run, _ := json.Marshal(r.last(t))
					screen, _ := r.Try("list-panes", "-a", "-F", "#{session_name} #{pane_id} #{@agent_state} #{@agent_waiting_for} #{@agent_since} #{pane_current_command}")
					stubs, _ := os.ReadFile(r.stubLog + ".json")
					t.Logf("%s\n%s\n%s\n%s", run, r.log(), screen, stubs)
				}
			}()
			waitFor(t, "the task delivered", func() bool { return r.last(t).Deliver != nil })
			waitFor(t, "the agent got it", func() bool { return strings.Contains(strings.Join(r.given(t), "\n"), "zażółć") })
			r.poll(t)
			r.tick(t)
			r.wantOnce(t, routineTask)
			check(t, "started as approved", r.T("show-option", "-qv", "-t", "="+tt.target+":", "@dev_model")+" "+r.T("show-option", "-qv", "-t", "="+tt.target+":", "@dev_effort"), tt.model+" "+tt.effort)

			if tt.kind == "claude" {
				// Over its cap of USD 1.00: told once to stop
				waitFor(t, "told to stop", func() bool {
					r.tick(t)
					return strings.Contains(strings.Join(r.given(t), "\n"), "passed its cost cap of USD 1.00")
				})
				t.Logf("its note came with a blocked Stop: %t", strings.Contains(strings.Join(r.given(t), "\n"), `"decision":"block"`))
			}
			// Two minutes of rest later
			pane := ""
			for _, l := range strings.Split(r.T("list-panes", "-t", "="+tt.target+":1", "-F", "#{pane_id} #{@dev_boss_pane}"), "\n") {
				if id, ok := strings.CutSuffix(l, " coordinator"); ok {
					pane = id
				}
			}
			r.deliveredAgo(t, 3*time.Minute)
			waitFor(t, "the run finished", func() bool {
				if r.T("show-option", "-pqv", "-t", pane, "@agent_state") == "idle" {
					r.T("set-option", "-p", "-t", pane, "@agent_since", strconv.FormatInt(time.Now().Add(-2*time.Minute).Unix(), 10))
				}
				r.tick(t)
				return r.last(t).Finished != nil
			})
			run := r.last(t)
			check(t, "recorded", run.Outcome()+" "+run.Agent+" "+run.Model+" "+run.Cost(), "finished "+tt.kind+" "+tt.model+" "+tt.cost)
			check(t, "over its cap of USD 1.00", strconv.FormatBool(run.OverCap), strconv.FormatBool(tt.kind == "claude"))
			r.wantOnce(t, routineTask)
			told := strings.Count(strings.Join(r.given(t), "\n"), "passed its cost cap of USD 1.00")
			check(t, "told to stop once", strconv.FormatBool(told == 1), strconv.FormatBool(tt.kind == "claude"))
			out, _, _ := runDev(r.env, "", "routines", "history")
			if !strings.Contains(out, "finished") || !strings.Contains(out, tt.cost) {
				t.Errorf("❌ history: %s", out)
			}
		})
	}
}

// An open boss gets the task on the model it already runs, which the run records.
func TestRoutineOpenTarget(t *testing.T) {
	r := newRoutineRig(t)
	if _, errOut, status := runDev(r.env, "", "boss", "p", "--background", "--model", "sonnet", "--effort", "low", "--no-serve", "--timeout", "30s"); status != "0" {
		t.Fatal(errOut)
	}
	r.define(t, "boss-p", "claude", "opus", "high", "daily "+time.Now().Format("15:04"), routineTask)
	r.approve(t)
	r.tick(t)
	waitFor(t, "the agent got it", func() bool { return strings.Contains(strings.Join(r.given(t), "\n"), "zażółć") })
	r.wantOnce(t, routineTask)
	run := r.last(t)
	check(t, "what it ran on", run.Agent+" "+run.Model+" "+run.Effort, "claude sonnet low")
}

// Nothing starts by itself without a definition, without an approval, or after a change.
func TestRoutineNothingUnapproved(t *testing.T) {
	r := newRoutineRig(t)
	r.poll(t)
	if _, err := os.Stat(r.store.StateDir); err == nil {
		t.Fatal("❌ a tick ran with no routine configured")
	}
	now := "daily " + time.Now().Format("15:04")
	r.define(t, "boss-p", "claude", "opus", "high", now, routineTask)
	r.poll(t)
	r.tick(t)
	if _, err := os.Stat(r.store.StateDir); err == nil {
		t.Fatal("❌ a state folder with no routine approved")
	}
	r.approve(t)
	r.define(t, "boss-p", "claude", "opus", "high", now, routineTask+" changed")
	r.tick(t)
	r.tick(t)
	if _, err := r.Try("has-session", "-t", "=boss-p:"); err == nil || r.last(t).Routine != "" {
		t.Fatal("❌ an unapproved definition ran")
	}
	check(t, "stubs got nothing", strconv.Itoa(len(r.given(t))), "0")
}

// A routine whose boss hangs at its start, or whose files are damaged, leaves the mail check alone; a broken mail check
// leaves the routines running.
func TestRoutineAndMailApart(t *testing.T) {
	r := newRoutineRig(t)
	r.define(t, "boss-p", "claude", "opus", "high", "daily "+time.Now().Format("15:04"), routineTask)
	r.approve(t)
	writeFile(t, filepath.Join(r.store.StateDir, "runs.json"), "{damaged")
	r.poll(t)
	waitFor(t, "the damaged runs file told", func() bool { return strings.Contains(r.log(), "routine runs unavailable") })
	if err := os.Remove(filepath.Join(r.store.StateDir, "runs.json")); err != nil {
		t.Fatal(err)
	}

	r.T("set-environment", "-g", "DEV_STUB_HANG", "1")
	r.poll(t)
	waitFor(t, "the start under way", func() bool { return r.last(t).Tries == 1 })
	began := time.Now()
	r.poll(t)
	if took := time.Since(began); took > 10*time.Second || r.last(t).Deliver != nil {
		t.Fatalf("❌ the mail check took %s beside a hanging start", took)
	}
	r.T("set-environment", "-gu", "DEV_STUB_HANG")
	r.T("kill-session", "-t", "=boss-p:")
	waitFor(t, "the hanging start over", func() bool { return r.last(t).RetryAt != nil })

	if err := os.RemoveAll(r.store.StateDir); err != nil {
		t.Fatal(err)
	}
	r.approve(t)
	writeFile(t, filepath.Join(filepath.Dir(r.store.StateDir), "channels", "approvals.jsonl"), "broken")
	writeFile(t, filepath.Join(filepath.Dir(r.store.StateDir), "channels", "state.json"), "broken")
	_, errOut, status := runDev(r.env, "", "channels", "poll")
	t.Logf("broken mail check: %s %s", status, errOut)
	waitFor(t, "the task delivered", func() bool { return r.last(t).Deliver != nil })
}
