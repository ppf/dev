//go:build integration

package inbox

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
)

func TestCodexManagerRestore(t *testing.T) {
	for _, source := range []string{"compact", "resume", "clear"} {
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
			if busy || s.InFlight != nil || len(s.Notes) != 0 || (len(s.Asking) > 0) != (source == "compact") || (s.Prompt == nil) != (source == "clear") || (s.Pick == nil) != (source == "clear") {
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
	ctx, err := b.Box.restoreDialog("compact", now)
	r.check(err)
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
		ctx := extractStartContext(out)
		if err == nil || !strings.Contains(ctx, "fixture rules") || !strings.Contains(ctx, "before acting") || strings.Contains(ctx, "private-example") {
			t.Errorf("context %q, err %v", ctx, err)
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
