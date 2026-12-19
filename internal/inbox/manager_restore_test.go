//go:build integration

package inbox

import (
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

func TestCodexManagerRestore(t *testing.T) {
	for _, source := range []string{"startup", "compact", "resume", "clear"} {
		t.Run(source, func(t *testing.T) {
			r := newSwitchRig(t)
			b := r.start(agent.Codex)
			now := time.Now()
			old := r.post("closed-example")
			r.check(b.pull(now))
			batch := r.queue(b)
			if block, err := r.submit(batch, "fixture"); err != nil || block != "" {
				t.Fatal(block, err)
			}
			m, err := OpenMessages(r.sock)
			r.check(err)
			_, err = m.Reply(Manager, old.ID, "closed-answer", true, now, nil)
			r.check(err)
			msg, err := m.Post("boss-example", Manager, "ordinary-question\nsecond-line", false, now.Add(-26*time.Hour))
			r.check(err)
			_, err = m.Reply("boss-example", msg.ID, "later-detail", false, now, nil)
			r.check(err)
			_, err = m.Reply("boss-example", msg.ID, "last-detail", false, now, nil)
			r.check(err)
			r.check(b.Box.Picked([]agent.Pick{{Question: "example #7: color?", Answer: "indigo"}, {Question: "example #8: spent-example?", Answer: "orange"}}, now))
			p, err := b.Box.LatestPick()
			r.check(err)
			r.check(b.Box.ClaimPick(*p, 1))
			r.check(b.Box.Arrived("correction-example", now))
			r.check(b.Box.SetAsking([]Asking{{Boss: "boss-example", ID: 9, Text: "ordinary-ask", At: now.Unix()}, {Boss: "boss-example", ID: 10, Text: "expired-example", At: now.Add(-time.Hour).Unix()}}))
			input := []byte(`{"hook_event_name":"SessionStart","source":"` + source + `","session_id":"fixture"}`)
			out, busy, err := BossHookFor(r.client(agent.Codex), r.pane, agent.Codex, input, noHint)
			r.check(err)
			ctx := extractStartContext(out)
			for _, part := range []string{"ordinary-question", "second-line", "later-detail", "last-detail", "example #7: color?", "indigo", "ordinary-ask", "correction-example"} {
				if strings.Count(ctx, part) != 1 {
					t.Errorf("want %q once in %.600q", part, ctx)
				}
			}
			for _, part := range []string{Header, "closed-example", "closed-answer", "spent-example", "orange", "expired-example", "relay it with"} {
				if strings.Contains(ctx, part) {
					t.Errorf("unexpected %q", part)
				}
			}
			s, err := b.Box.locked()
			r.check(err)
			if busy || s.InFlight != nil || len(s.Notes) != 0 || (len(s.Asking) > 0) != (source == "compact") || (s.Prompt == nil) != (source == "clear" || source == "startup") || (s.Pick == nil) != (source == "clear" || source == "startup") {
				t.Fatalf("unexpected state after %s", source)
			}
			if block, err := r.submit(batch, "fixture"); err != nil || block == "" {
				t.Fatal("replayed batch", err)
			}
		})
	}
}

func TestCodexManagerRestoreQuestion(t *testing.T) {
	r := newSwitchRig(t)
	b := r.start(agent.Codex)
	now := time.Now()
	r.check(b.Box.SetAsking([]Asking{{Boss: "boss-example", ID: 5, Text: "which format?", At: now.Unix()}}))
	r.check(b.Box.Arrived("include tables too", now))
	input := []byte(`{"hook_event_name":"SessionStart","source":"resume","session_id":"fixture"}`)
	run := func() string {
		out, _, err := BossHookWithRules(r.client(agent.Codex), r.pane, agent.Codex, "fixture rules", input, noHint)
		r.check(err)
		return extractStartContext(out)
	}
	r.run("set", "-p", "-t", r.pane, "@dev_boss_pane", "previews")
	if got := run(); got != "" {
		t.Fatal(got)
	}
	r.run("set", "-p", "-t", r.pane, "@dev_boss_pane", "coordinator")
	if got := run(); !strings.Contains(got, "which format?") || !strings.Contains(got, "include tables too") {
		t.Fatal(got)
	}
	if got := run(); strings.Contains(got, "which format?") || strings.Contains(got, "include tables too") {
		t.Fatal(got)
	}
}

func TestCodexManagerRestoreUncertainOrder(t *testing.T) {
	r := newSwitchRig(t)
	b := r.start(agent.Codex)
	now := time.Now()
	r.check(b.Box.Arrived("original prompt", now))
	r.check(b.Box.SetAsking([]Asking{{Boss: "boss-example", ID: 5, Text: "which format?", At: now.Unix()}}))
	prior, err := b.Box.locked()
	r.check(err)
	ctx := dialogContext(prior, b.socket, now)
	if !strings.Contains(ctx, "original prompt") || strings.Contains(ctx, "later wrote") {
		t.Fatal(ctx)
	}
}

func TestCodexManagerRestoreMissingOwner(t *testing.T) {
	r := newSwitchRig(t)
	r.start(agent.Codex)
	r.post("private-example")
	input := []byte(`{"hook_event_name":"SessionStart","source":"clear","session_id":"fixture"}`)
	check := func() {
		t.Helper()
		out, _, err := BossHookWithRules(r.client(agent.Codex), r.pane, agent.Codex, "fixture rules", input, noHint)
		if err == nil || !strings.Contains(out, `"continue":false`) || !strings.Contains(out, "before acting") || strings.Contains(out, "private-example") {
			t.Errorf("context %q, err %v", out, err)
		}
		if block, _ := r.submit("retry", "fixture"); block == "" {
			t.Error("allowed retry without manager owner")
		}
	}
	r.run("set", "-u", "-t", r.pane, "@dev_herd")
	check()
	r.run("set", "-t", r.pane, "@dev_herd", "1")
	path, err := managerSessionPath(r.sock)
	r.check(err)
	r.check(os.Rename(path, path+".saved"))
	r.check(os.Mkdir(path, 0700))
	check()
}

func TestCodexManagerContextLimit(t *testing.T) {
	for _, source := range []string{"startup", "compact", "resume", "clear"} {
		t.Run(source, func(t *testing.T) {
			r := newSwitchRig(t)
			b := r.start(agent.Codex)
			now := time.Now()
			r.check(b.Box.SetAsking([]Asking{{Boss: "boss-example", ID: 5, Text: "pending-question", At: now.Unix()}}))
			dir := os.Getenv("XDG_CONFIG_HOME") + "/dev/manager"
			r.check(os.MkdirAll(dir, 0700))
			r.check(os.WriteFile(dir+"/CLAUDE.md", []byte(strings.Repeat("ą", 32000)), 0600))
			input := []byte(`{"hook_event_name":"SessionStart","source":"` + source + `","session_id":"fixture"}`)
			run := func() (string, error) {
				out, _, err := BossHookWithRules(r.client(agent.Codex), r.pane, agent.Codex, "fixture rules", input, noHint)
				return out, err
			}
			out, err := run()
			if !strings.Contains(out, `"continue":false`) || !strings.Contains(out, "stopReason") || !strings.Contains(out, "64000") || len(out) > 1000 {
				t.Errorf("want short refusal, got %.120s, %v", out, err)
			}
			marks, err := b.Box.Asking(now)
			r.check(err)
			if len(marks) != 1 {
				t.Error("question lost on refusal")
			}
			if block, err := r.submit("retry", "fixture"); err != nil || block == "" {
				t.Fatal("unprotected retry", err)
			}
			r.check(os.WriteFile(dir+"/CLAUDE.md", []byte("updated rule"), 0600))
			out, err = run()
			r.check(err)
			if !strings.Contains(out, "updated rule") || !strings.Contains(out, "pending-question") {
				t.Errorf("missing restored data %.200s", out)
			}
			if block, err := r.submit("retry", "fixture"); err != nil || block != "" {
				t.Fatal("still blocked", block, err)
			}
		})
	}
}

func TestCodexManagerRestoreRefusalRetry(t *testing.T) {
	for _, fault := range []string{"unset", "kind", "ticks"} {
		t.Run(fault, func(t *testing.T) {
			r := newSwitchRig(t)
			b := r.start(agent.Codex)
			now := time.Now()
			r.check(b.Box.Picked([]agent.Pick{{Question: "example #7: color?", Answer: "indigo"}}, now))
			r.check(b.Box.Arrived("correction", now))
			r.check(b.Box.SetAsking([]Asking{{Boss: "boss-example", ID: 5, Text: "pending-question", At: now.Unix()}}))
			real := r.client(agent.Codex)
			s, err := todo.ForPane(real, r.pane)
			r.check(err)
			_, err = s.Add(todo.Item{Text: "tick-example", On: todo.Boss, Until: now.Add(-time.Hour).Unix()}, now.Add(-2*time.Hour))
			r.check(err)
			broken := tmux.NewFake(func(args []string) (string, error) {
				if fault == "ticks" && args[0] == "set-option" && args[1] == "-pu" && args[len(args)-1] == contextBlocked {
					path := os.Getenv("XDG_STATE_HOME") + "/dev/todo"
					r.check(os.Rename(path, path+".saved"))
					r.check(os.WriteFile(path, nil, 0600))
				}
				if fault == "unset" && args[0] == "set-option" && args[1] == "-pu" && args[len(args)-1] == contextBlocked {
					return "", errors.New("fixture failure")
				}
				if fault == "kind" && args[len(args)-1] == "#{@dev_boss_agent}" {
					return "", nil
				}
				return real.Run(args...)
			})
			run := func(c *tmux.Client) (string, error) {
				out, _, err := BossHookWithRules(c, r.pane, agent.Codex, "fixture rules", []byte(`{"hook_event_name":"SessionStart","source":"clear","session_id":"fixture"}`), noHint)
				return out, err
			}
			out, err := run(broken)
			if fault == "ticks" {
				if err == nil || !strings.Contains(out, "tick-example") || !strings.Contains(out, "pending-question") || !strings.Contains(out, "correction") || !strings.Contains(out, "indigo") {
					t.Fatalf("missing snapshot on tick error: %s %v", out, err)
				}
				return
			}
			if err == nil || !strings.Contains(out, `"continue":false`) {
				t.Errorf("want refusal, got %q %v", out, err)
			}
			if block, err := r.submit("retry", "fixture"); err != nil || block == "" {
				t.Errorf("unprotected retry %v", err)
			}
			out, err = run(real)
			r.check(err)
			for _, part := range []string{"pending-question", "indigo", "correction", "tick-example"} {
				if strings.Count(out, part) != 1 {
					t.Errorf("lost %q on retry", part)
				}
			}
			out, err = run(real)
			r.check(err)
			if strings.Contains(out, "tick-example") {
				t.Error("repeated tick")
			}
		})
	}
}

func TestCodexManagerUnknownPane(t *testing.T) {
	c := tmux.NewFake(func([]string) (string, error) { return "", errors.New("no tmux") })
	block, err := RepeatBlock(c, "%1", []byte(`{"hook_event_name":"UserPromptSubmit","prompt":"ordinary"}`))
	if err == nil || block != "" {
		t.Fatalf("manager block on unidentified pane: %q %v", block, err)
	}
}

func TestCodexManagerStartupKeepsReceipt(t *testing.T) {
	r := newSwitchRig(t)
	b := r.start(agent.Codex)
	msg := r.post("pending original")
	r.check(b.pull(time.Now()))
	text := r.queue(b)
	m, err := OpenMessages(r.sock)
	r.check(err)
	_, err = m.Reply("boss-example", msg.ID, "pending detail", false, time.Now(), nil)
	r.check(err)
	r.check(BlockManagerContext(r.client(agent.Codex), r.pane))
	if block, err := r.submit(text, "fixture"); err != nil || !strings.Contains(block, "Reconnecting may skip SessionStart") {
		t.Fatal("missing restore block", block, err)
	}
	out, _, err := BossHookFor(r.client(agent.Codex), r.pane, agent.Codex, []byte(`{"hook_event_name":"SessionStart","source":"startup","session_id":"fixture"}`), noHint)
	r.check(err)
	if strings.Count(out, "pending original") != 1 || strings.Count(out, "pending detail") != 1 || strings.Contains(out, Header) {
		t.Fatalf("bad startup snapshot %.500s", out)
	}
	if block, err := r.submit(text, "fixture"); err != nil || block != "" {
		t.Fatal("receipt lost", block, err)
	}
	if block, err := r.submit(text, "fixture"); err != nil || block == "" {
		t.Fatal("replay", err)
	}
}

func TestCodexManagerBrokenOutput(t *testing.T) {
	r := newSwitchRig(t)
	b := r.start(agent.Codex)
	now := time.Now()
	r.check(b.Box.SetAsking([]Asking{{Boss: "boss-example", ID: 5, Text: "pending-question", At: now.Unix()}}))
	r.check(b.Box.Arrived("later correction", now))
	c := r.client(agent.Codex)
	s, err := todo.ForPane(c, r.pane)
	r.check(err)
	_, err = s.Add(todo.Item{Text: "tick-example", On: todo.Boss, Until: now.Add(-time.Hour).Unix()}, now.Add(-2*time.Hour))
	r.check(err)
	reader, writer := io.Pipe()
	r.check(reader.Close())
	defer writer.Close()
	if sent, err := WriteCodexManagerStart(writer, c, r.pane, "startup", "fixture", "rules", noHint); sent || !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("broken output %t %v", sent, err)
	}
	for _, src := range []string{"resume", "compact", "clear", "startup"} {
		var out strings.Builder
		sent, err := WriteCodexManagerStart(&out, c, r.pane, src, "fixture", "SENTINEL-RULES-1065", noHint)
		r.check(err)
		if strings.Contains(out.String(), "SENTINEL-RULES-1065") {
			t.Errorf("%s snapshot should omit rules already kept in developer_instructions (item #1065)", src)
		}
		if src == "resume" {
			for _, part := range []string{"pending-question", "later correction", "tick-example"} {
				if !sent || strings.Count(out.String(), part) != 1 {
					t.Errorf("missing %s after output failure: %s", part, out.String())
				}
			}
		}
	}
}
