//go:build integration

package integration

import (
	"encoding/json"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/todo"
)

// A pick passed on with --via manager can be rated and names the model from the manager's transcript (the session was started without one); so does a settled ask.
func TestRelayedAnswerRated(t *testing.T) {
	tmp := t.TempDir()
	state := filepath.Join(tmp, "state")
	s := newServer(t, "set -g base-index 1\nset -g @dev_notify off\nset -g @resurrect-dir "+shellQuote(filepath.Join(tmp, "resurrect"))+"\n",
		"DEV_PROOF=1", "XDG_STATE_HOME="+state, "XDG_CONFIG_HOME="+filepath.Join(tmp, "config"))
	script := filepath.Join(tmp, "boss.sh")
	writeFile(t, script, stubBoss)
	transcript := filepath.Join(tmp, "manager.jsonl")
	writeFile(t, transcript, `{"type":"assistant","message":{"role":"assistant","model":"claude-opus-5-5","content":[]}}`+"\n")
	pane := map[string]string{"": ""}
	dev := func(who, stdin string, argv ...string) string {
		t.Helper()
		claude := ""
		if who != "" && argv[0] != "state" {
			claude = "1"
		}
		cmd := exec.Command(devBin, argv...)
		cmd.Env = s.scriptEnv("TMUX_PANE="+pane[who], "CLAUDECODE="+claude, "DEV_AGENT=")
		cmd.Stdin = strings.NewReader(stdin)
		var stderr strings.Builder
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("dev %v: %v %s", argv, err, stderr.String())
		}
		return string(out)
	}
	for _, name := range []string{"boss-a", "manager"} {
		s.T("new-session", "-d", "-s", name, "bash", script, "", filepath.Join(tmp, name+".log"))
		s.T("set-option", "-t", "="+name+":", "@dev_herd", "1")
		pane[name] = s.T("display", "-t", "="+name+":", "-p", "#{pane_id}")
		dev(name, `{"hook_event_name":"SessionStart"}`, "state", "idle")
	}
	s.T("set-option", "-p", "-t", pane["manager"], "@agent_transcript", transcript)

	dev("boss-a", "", "todo", "ask", "Merge #148?", "--option", "Merge (Recommended)", "--option", "Wait")
	dev("boss-a", "", "todo", "ask", "Re-run CI?", "--type", "local_check", "--option", "Re-run (Recommended)", "--option", "Skip")
	time.Sleep(1100 * time.Millisecond)
	dev("manager", `{"hook_event_name":"PostToolUse","tool_name":"AskUserQuestion","tool_input":{"questions":[{"question":"boss-a #1: Merge #148?"}],"answers":{"boss-a #1: Merge #148?":"Merge"}}}`, "state", "working")
	s.T("set-option", "-p", "-t", pane["manager"], "@agent_transcript", transcript)
	dev("manager", "", "todo", "answer", "boss-a", "1", "Merge", "--via", "manager", "--question", "Merge #148?")
	dev("manager", "", "todo", "answer", "boss-a", "2", "Re-run", "--via", "manager", "--recommended", "--question", "Re-run CI?",
		"--knew", "one timeout", "--why", "known flake", "--basis", "agreed retry", "--unless", "fails twice")

	unrated := func() []todo.DecisionRecord {
		t.Helper()
		var recs []todo.DecisionRecord
		if err := json.Unmarshal([]byte(dev("", "", "todo", "decisions", "a", "--unrated", "--json")), &recs); err != nil {
			t.Fatal(err)
		}
		return recs
	}
	recs := unrated()
	if len(recs) != 2 {
		t.Fatalf("to rate = %+v, want the passed on answer and the settled ask", recs)
	}
	for _, r := range recs {
		if r.Agent != "claude" || r.Model != "claude-opus-5-5" || r.OnBehalfOf != "user" {
			t.Errorf("%s by %s: agent %q model %q on behalf of %q", r.Kind, r.Who, r.Agent, r.Model, r.OnBehalfOf)
		}
		dev("", "", "todo", "rate", "a", strconv.FormatUint(r.Seq, 10), "agree")
	}
	if left := unrated(); len(left) != 0 {
		t.Errorf("left to rate: %+v", left)
	}
}
