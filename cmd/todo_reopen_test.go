package cmd

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/serve"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

// Reopen refuses a Claude Code session, no --question, --boss and a bad number before reaching
// tmux.
func TestTodoReopenRefused(t *testing.T) {
	todoEnv(t)
	t.Setenv("TMUX_PANE", "")
	for _, tt := range []struct {
		claude string
		args   []string
		want   string
	}{
		{"1", []string{"todo", "reopen", "boss-dev", "1", "--question", "a"}, "refused in an agent's session"},
		{"", []string{"todo", "reopen", "boss-dev", "1"}, "--question <the item's text> is needed"},
		{"", []string{"todo", "reopen", "boss-dev", "1", "--question", "a", "--boss", "boss-x"}, "leave out --boss"},
		{"", []string{"todo", "reopen", "boss-dev", "x", "--question", "a"}, `item number "x"`},
	} {
		t.Setenv("CLAUDECODE", tt.claude)
		if _, _, err := execute(t, "", tt.args...); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("dev %s: %v, want %q", strings.Join(tt.args, " "), err, tt.want)
		}
	}
}

// The user reopens their ticked item with its number, or the next one once its number is taken; the page's reopen of
// a ticked item not theirs is a 409.
func TestTodoReopen(t *testing.T) {
	todoEnv(t)
	t.Setenv("TMUX_PANE", "")
	t.Setenv("TMUX_TMPDIR", t.TempDir())
	t.Setenv("TMUX", "")
	t.Setenv("CLAUDE_CODE_HOST_SESSION_ID", "local_boss")
	t.Setenv("CLAUDECODE", "1")
	run(t, "", "todo", "add", "--no-details", "mine")
	run(t, "", "todo", "add", "theirs", "--waiting-for", "Carl")
	run(t, "", "todo", "done", "1", "2")
	t.Setenv("CLAUDECODE", "")
	if out := run(t, "", "todo", "reopen", "local_boss", "1", "--question", "mine"); out != "#1 reopened\n" {
		t.Errorf("reopen = %q", out)
	}
	if out := run(t, "", "todo", "--json"); !strings.Contains(out, `"text": "mine"`) || !strings.Contains(out, `"column": "todo"`) ||
		!strings.Contains(out, `"no_details": true`) {
		t.Errorf("--json after reopen:\n%s", out)
	}
	var ref serve.Refused
	if err := pageReopen(io.Discard)("local_boss", 2, "theirs", nil); !errors.As(err, &ref) || ref.Code != http.StatusConflict || !strings.Contains(err.Error(), "not the user's to reopen") {
		t.Errorf("not the user's: %v, want 409", err)
	}
	// #1 ticked again, the list emptied and a new #1 added: the old one comes back as #2
	t.Setenv("CLAUDECODE", "1")
	run(t, "", "todo", "done", "1")
	run(t, "", "todo", "clear")
	run(t, "", "todo", "add", "--no-details", "new")
	t.Setenv("CLAUDECODE", "")
	if out := run(t, "", "todo", "reopen", "local_boss", "1", "--question", "mine"); out != "#1 reopened as #2: #1 is another item now\n" {
		t.Errorf("reopen over a taken number = %q", out)
	}
}

// Overrule refuses an agent's session, no --question, --boss and a bad number before reaching
// tmux.
func TestTodoOverruleRefused(t *testing.T) {
	todoEnv(t)
	t.Setenv("TMUX_PANE", "")
	for _, tt := range []struct {
		claude string
		args   []string
		want   string
	}{
		{"1", []string{"todo", "overrule", "boss-dev", "1", "B", "--question", "a"}, "refused in an agent's session"},
		{"", []string{"todo", "overrule", "boss-dev", "1", "B"}, "--question <the item's text> is needed"},
		{"", []string{"todo", "overrule", "boss-dev", "1", "B", "--question", "a", "--boss", "boss-x"}, "leave out --boss"},
		{"", []string{"todo", "overrule", "boss-dev", "x", "B", "--question", "a"}, `item number "x"`},
	} {
		t.Setenv("CLAUDECODE", tt.claude)
		if _, _, err := execute(t, "", tt.args...); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("dev %s: %v, want %q", strings.Join(tt.args, " "), err, tt.want)
		}
	}
}

func fakeBossTmux(dir, sock, bossName, sessID, created, pane, off string, alive bool) *tmux.Client {
	return tmux.NewFake(func(args []string) (string, error) {
		joined := strings.Join(args, " ")
		switch {
		case args[0] == "has-session":
			if !alive {
				return "", errors.New("can't find session: " + bossName)
			}
			return "", nil
		case args[0] == "display-message" && strings.Contains(joined, "#{pane_id}\t#{@dev_herd}"):
			if !alive {
				return "", errors.New("can't find session: " + bossName)
			}
			return pane + "\t1\n", nil
		case args[0] == "display-message" && strings.Contains(joined, "#{socket_path}") && !strings.Contains(joined, "#{@dev_herd}") && !strings.Contains(joined, "#{session_name}"):
			return sock + "\n", nil
		case args[0] == "display-message" && strings.Contains(joined, "@dev_boss_inbox"):
			if !alive {
				return "", errors.New("can't find session: " + bossName)
			}
			return tmux.FormatRow(sessID, created, bossName, "1", off, sock), nil
		case args[0] == "display-message" && strings.Contains(joined, "@dev_boss_pane"):
			return "coordinator\n", nil
		case args[0] == "display-message" && strings.Contains(joined, "session_id"):
			if !alive {
				if strings.Contains(joined, "=other:") {
					return tmux.FormatRow(sock, "other", "", "$9", "99"), nil
				}
				return "", errors.New("can't find session: " + bossName)
			}
			return tmux.FormatRow(sock, bossName, "1", sessID, created), nil
		case args[0] == "display-message" && strings.Contains(joined, "@dev_clear_id"):
			return "\t\n", nil
		case args[0] == "display-message" && strings.Contains(joined, "@dev_resume_at"):
			return tmux.FormatRow("", "0", "", "", "", "", "", "", "", "1"), nil
		case args[0] == "display-message" && strings.Contains(joined, "@agent_socket"):
			return tmux.FormatRow("", ""), nil
		case args[0] == "display-message" && strings.Contains(joined, "@agent_state"):
			return tmux.FormatRow("working", "1", "claude", "", "", "", "1700000000", ""), nil
		case args[0] == "list-sessions":
			if !alive {
				return tmux.FormatRow("other", ""), nil
			}
			return tmux.FormatRow(bossName, "1"), nil
		case args[0] == "list-panes":
			if !alive {
				return "", nil
			}
			return tmux.FormatRow(bossName, "1", pane, dir, "t", "claude", "working", "claude", "", "", "", sessID, "", "1", "", "", "", "", "", "", "", "", "", "", "", "", ""), nil
		}
		return "", nil
	})
}

// Finding #3: A board answer or manager settlement paused between the list write and queueing must not deliver
// an obsolete answer after a concurrent reopen or overrule has already completed.
func TestPausedBoardAnswerAndSettlementBlockedByReopenOrOverrule(t *testing.T) {
	t.Run("running boss board answer paused before send, reopened meanwhile", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
		t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
		sock := filepath.Join(dir, "sock")
		c := fakeBossTmux(dir, sock, "boss-app", "$1", "100", "%1", "", true)
		now := time.Now()

		store, err := todo.ForPane(c, "%1")
		if err != nil {
			t.Fatal(err)
		}
		id, err := store.Add(todo.Item{Text: "Ship?", Options: []string{"Yes (Recommended)", "No"}, Type: "work_order"}, now)
		if err != nil {
			t.Fatal(err)
		}

		// Process 1: ticks the ask on the list, then pauses before calling a.send.
		a, err := answerTick(c, "boss-app", id, "Ship?", "Yes", "", todo.ViaPage, 0, nil, nil, nil)
		if err != nil {
			t.Fatalf("answerTick: %v", err)
		}

		// Process 2: reopens the ask and runs withdrawal while nothing is queued yet.
		if _, err := store.ReopenWith(id, "Ship?", now.Add(time.Second), nil); err != nil {
			t.Fatalf("ReopenWith: %v", err)
		}
		withdrawAnswer(c, io.Discard, "boss-app", id, "Ship?")

		// Process 1 resumes and tries to queue the obsolete board answer: must be refused!
		note := inbox.AnswerPage(a.item.ID, a.item.Text, a.item.Answer)
		fate, err := a.send(c, note)
		if fate.Queued || !errors.Is(err, inbox.ErrSuperseded) {
			t.Fatalf("resumed a.send after reopen = (%+v, %v), want Queued=false ErrSuperseded", fate, err)
		}
		// Boss inbox and pending file must hold NOTHING.
		box, ok, err := inbox.BossBox(c, "boss-app")
		if err != nil || !ok {
			t.Fatalf("BossBox: ok=%v err=%v", ok, err)
		}
		if bt, err := box.Take(); err != nil || len(bt.Notes) != 0 {
			t.Fatalf("obsolete answer leaked into boss inbox: %+v (%v)", bt.Notes, err)
		}
		if p, err := inbox.PendingPath(sock, "boss-app"); err != nil {
			t.Fatal(err)
		} else if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("obsolete answer leaked into pending file %s: err=%v", p, err)
		}
	})

	t.Run("closed boss board answer paused before send, reopened meanwhile", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
		t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
		sock := filepath.Join(dir, "sock")
		liveC := fakeBossTmux(dir, sock, "boss-app", "$1", "100", "%1", "", true)
		closedC := fakeBossTmux(dir, sock, "boss-app", "$1", "100", "%1", "", false)
		now := time.Now()

		store, err := todo.ForPane(liveC, "%1")
		if err != nil {
			t.Fatal(err)
		}
		id, err := store.Add(todo.Item{Text: "Ship?", Options: []string{"Yes (Recommended)", "No"}, Type: "work_order"}, now)
		if err != nil {
			t.Fatal(err)
		}

		// Process 1 ticks while closed and pauses before a.send.
		a, err := answerTick(closedC, "boss-app", id, "Ship?", "Yes", "", todo.ViaPage, 0, nil, nil, nil)
		if err != nil {
			t.Fatalf("answerTick(closed): %v", err)
		}

		// Process 2 reopens the ask and finishes withdrawal.
		if _, err := store.ReopenWith(id, "Ship?", now.Add(time.Second), nil); err != nil {
			t.Fatalf("ReopenWith: %v", err)
		}
		withdrawAnswer(closedC, io.Discard, "boss-app", id, "Ship?")

		// Process 1 resumes: must be refused with ErrSuperseded and leave pending empty and item open.
		note := inbox.AnswerPage(a.item.ID, a.item.Text, a.item.Answer)
		fate, err := a.send(closedC, note)
		if fate.Queued || !errors.Is(err, inbox.ErrSuperseded) {
			t.Fatalf("resumed closed a.send = (%+v, %v), want Queued=false ErrSuperseded", fate, err)
		}
		if p, err := inbox.PendingPath(sock, "boss-app"); err != nil {
			t.Fatal(err)
		} else if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("obsolete closed-boss answer leaked into pending file %s", p)
		}
		if _, open, err := store.OpenItem(id, now.Add(2*time.Second)); err != nil || !open {
			t.Fatalf("reopened item did not stay open: open=%v err=%v", open, err)
		}
	})

	t.Run("manager settlement paused before queue, overruled meanwhile", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
		t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
		sock := filepath.Join(dir, "sock")
		c := fakeBossTmux(dir, sock, "boss-app", "$1", "100", "%1", "", true)
		now := time.Now()

		store, err := todo.ForPane(c, "%1")
		if err != nil {
			t.Fatal(err)
		}
		id, err := store.Add(todo.Item{Text: "Ship?", Options: []string{"Yes (Recommended)", "No"}, Type: "work_order", Obvious: "safe"}, now)
		if err != nil {
			t.Fatal(err)
		}

		// Manager settles on list, then pauses before queuing AnswerSettled.
		settled, err := store.SettleWithRule(id, "Ship?", "Yes", "", 0, handOnAsk, now)
		if err != nil {
			t.Fatalf("SettleWithRule: %v", err)
		}
		boss, err := inbox.Recipient(c, "boss-app")
		if err != nil {
			t.Fatal(err)
		}

		// User overrules while manager is paused: SendOverruledIf queues the overrule.
		var warn bytes.Buffer
		if _, err := overruleItem(c, &warn, "boss-app", id, "Ship?", "No", "", todo.ViaPage, nil); err != nil {
			t.Fatalf("overruleItem: %v", err)
		}

		// Manager resumes and calls PlaceIf with AnswerCurrent check: must be refused!
		check := func() (bool, error) { return store.AnswerCurrent(settled, time.Now()) }
		fate, err := boss.PlaceIf(c, control.RealClock, inbox.AnswerSettled(settled.ID, settled.Text, settled.Answer), check)
		if fate.Queued || !errors.Is(err, inbox.ErrSuperseded) {
			t.Fatalf("resumed manager PlaceIf after overrule = (%+v, %v), want Queued=false ErrSuperseded", fate, err)
		}

		// Boss inbox holds ONLY the user's overrule, never the obsolete manager settlement.
		bt, err := boss.Box.Take()
		if err != nil || len(bt.Notes) != 1 {
			t.Fatalf("boss inbox notes = %+v (%v), want 1 overrule note", bt.Notes, err)
		}
		if !strings.Contains(bt.Notes[0].Text, "overruled by the user") || strings.Contains(bt.Notes[0].Text, "settled by the manager") {
			t.Fatalf("unexpected note in boss inbox: %q", bt.Notes[0].Text)
		}
	})
}

// Finding #4 (cmd layer): withdrawAnswer removes an ordinary board answer from a running boss's inbox
// even after v0.123.0 deleted the pending file, including when the boss's inbox is toggled off.
func TestWithdrawAnswerAfterLegacyDrainCmd(t *testing.T) {
	for _, inboxOff := range []string{"", "off"} {
		t.Run("inbox_off="+inboxOff, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
			sock := filepath.Join(dir, "sock")
			cOn := fakeBossTmux(dir, sock, "boss-app", "$1", "100", "%1", "", true)
			cCur := fakeBossTmux(dir, sock, "boss-app", "$1", "100", "%1", inboxOff, true)

			boss, err := inbox.Recipient(cOn, "boss-app")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := boss.Place(cOn, control.RealClock, inbox.AnswerPage(1, "Ship?", "Yes")); err != nil {
				t.Fatalf("Place: %v", err)
			}
			// Simulate v0.123.0 deleting the pending file while the answer stays queued in boss-app's inbox.
			p, err := inbox.PendingPath(sock, "boss-app")
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(p); err != nil {
				t.Fatalf("remove pending (simulate v0.123.0 drain): %v", err)
			}

			var warn bytes.Buffer
			withdrawAnswer(cCur, &warn, "boss-app", 1, "Ship?")
			if warn.Len() != 0 {
				t.Fatalf("withdrawAnswer warnings: %s", warn.String())
			}
			bt, err := boss.Box.Take()
			if err != nil || len(bt.Notes) != 0 {
				t.Fatalf("reopened board answer remained in inbox after withdrawAnswer: %+v (%v)", bt.Notes, err)
			}
		})
	}
}
