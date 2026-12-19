package inbox

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

func TestManagerDayRejectedContext(t *testing.T) {
	for _, kind := range []string{agent.Agy, agent.Claude, agent.Codex} {
		t.Run(kind, func(t *testing.T) {
			f := dayFixtureFor(t, kind)
			dir := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "dev", "manager")
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "fixture")
			for file, text := range map[string]string{path: "RULES_KEEP", filepath.Join(dir, "CLAUDE.md"): "CARDS_KEEP"} {
				if err := os.WriteFile(file, []byte(text), 0600); err != nil {
					t.Fatal(err)
				}
			}
			c := tmux.NewFake(func(a []string) (string, error) {
				if a[0] == "display-message" && strings.Contains(a[len(a)-1], OptAgyInit) {
					return "successor\t" + path + "\n", nil
				}
				if a[0] == "set-option" && strings.Contains(strings.Join(a, " "), OptAgyInit) {
					t.Error("changed successor init marker")
				}
				return f.client.Run(a...)
			})
			now := time.Now()
			b := f.boss.Box
			if ok, err := b.Add(Note{Kind: Message, Text: "OTHER_NOTE"}, now); err != nil || !ok {
				t.Fatal(err)
			}
			store, err := todo.ForPane(c, "%1")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := store.Add(todo.Item{Text: "LIST_KEEP"}, now); err != nil {
				t.Fatal(err)
			}
			p := dayPrefix + "2099-01-01 fake"
			var out string
			if kind == agent.Agy {
				out, _, err = AgyBossHook(c, "%1", []byte(`{"hookEventName":"PreInvocation","conversationId":"fake","invocationNum":0,"lastUserInput":"`+p+`"}`), nil)
				if !strings.Contains(out, "RULES_KEEP") || !strings.Contains(out, "CARDS_KEEP") {
					t.Errorf("rules missing: %q", out)
				}
			} else {
				out, _, err = BossHookFor(c, "%1", kind, []byte(`{"hook_event_name":"UserPromptSubmit","session_id":"fake","prompt":"`+p+`"}`), noHint)
				if !strings.Contains(out, "LIST_KEEP") {
					t.Errorf("list missing: %q", out)
				}
			}
			if !errors.Is(err, errDayOwner) || strings.Contains(out, "OTHER_NOTE") {
				t.Fatal("failed receipt", err)
			}
			s, err := b.locked()
			if err != nil || len(s.Notes) != 1 || s.Held != nil || s.Prompt != nil {
				t.Fatal("touched unrelated state", err)
			}
		})
	}
}

func TestManagerDayCertainNonSend(t *testing.T) {
	for _, fail := range []string{"state", "buffer", "field", "guard"} {
		t.Run(fail, func(t *testing.T) {
			f := newDayFixture(t)
			now := time.Now()
			clk := control.Clock{Now: func() time.Time { return now }, Sleep: func(time.Duration) {}}
			b := f.boss.Box
			if fail == "state" {
				if err := os.MkdirAll(b.path+".tmp", 0700); err != nil {
					t.Fatal(err)
				}
			}
			if fail == "field" {
				f.current = "invalid,field"
				f.conversation = f.current
			}
			c := tmux.NewFake(func(a []string) (string, error) {
				if fail == "buffer" && a[0] == "set-buffer" {
					return "", errors.New("set-buffer failed")
				}
				if fail == "guard" && a[0] == "if-shell" {
					return "refused\n", nil
				}
				return f.client.Run(a...)
			})
			sent, err := f.deliver(c, clk)
			if sent || err == nil || errors.Is(err, errDayUnconfirmed) || f.pastes != 0 {
				t.Errorf("misclassified refusal: %v %v", sent, err)
			}
			if fail == "state" {
				if err := os.Rename(b.path+".tmp", b.path+".blocked"); err != nil {
					t.Fatal(err)
				}
			}
			f.current = "fake"
			f.conversation = "fake"
			if sent, err := f.deliver(f.client, clk); err != nil || !sent || f.pastes != 1 || f.enters != 1 {
				t.Errorf("retry after proven non-send: %v %v", sent, err)
			}
		})
	}
}

func TestManagerDayStalledDraft(t *testing.T) {
	for _, failure := range []string{"conversation", "edited", "paste-error", "unknown-output", "enter-error", "gray", "suggestion"} {
		t.Run(failure, func(t *testing.T) {
			f := newDayFixture(t)
			now := time.Now()
			warned := false
			clk := control.Clock{Now: func() time.Time { return now }, Sleep: func(time.Duration) {
				switch failure {
				case "conversation":
					f.current = "second"
				case "edited":
					f.draft += " user's text"
				case "gray":
					f.draft = "\033[90m" + f.draft + "\033[0m"
				case "suggestion":
					f.draft = "\033[2m" + f.draft + "\033[0m"
				}
			}}
			c := tmux.NewFake(func(a []string) (string, error) {
				line := strings.Join(a, " ")
				if strings.Contains(line, "C-u") || strings.Contains(line, "C-c") {
					t.Fatal("cleared input")
				}
				if a[0] == "display-message" && strings.Contains(line, "draft") {
					warned = true
				}
				if a[0] == "if-shell" {
					if strings.Contains(line, "paste-buffer") {
						if failure == "paste-error" {
							return "", errors.New("connection lost")
						}
						if failure == "unknown-output" {
							return "", nil
						}
					} else if failure == "enter-error" {
						return "", errors.New("submit lost")
					}
				}
				return f.client.Run(a...)
			})
			sent, err := f.deliver(c, clk)
			if sent || !errors.Is(err, errDayUnconfirmed) || !warned || f.enters != 0 || !strings.Contains(err.Error(), "draft") {
				t.Errorf("unsafe or invisible result: sent %v, warning %v, enters %d, err %v", sent, warned, f.enters, err)
			}
			if p, err := f.boss.Box.claimManagerDay("%1", "fake", now); p != "" || !errors.Is(err, errDayUnconfirmed) {
				t.Fatal("replayed uncertain attempt", err)
			}
		})
	}
}

func TestManagerDayInitialSuggestion(t *testing.T) {
	for _, kind := range []string{agent.Claude, agent.Agy} {
		t.Run(kind, func(t *testing.T) {
			f := dayFixtureFor(t, kind)
			if sent, err := f.deliver(f.client, control.RealClock); !sent || err != nil || f.enters != 1 {
				t.Fatal("empty box", sent, err)
			}
			f = dayFixtureFor(t, kind)
			f.draft = "\033[2mtry this\033[0m"
			if sent, err := f.deliver(f.client, control.RealClock); sent || !errors.Is(err, errDayBusy) || f.pastes != 0 {
				t.Fatal("overwrote suggestion", sent, err)
			}
		})
	}
}

func TestManagerDayBusyDispatch(t *testing.T) {
	f := newDayFixture(t)
	lock, err := f.boss.Box.lockDispatch()
	if err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() { _, err := f.deliver(f.client, control.RealClock); result <- err }()
	select {
	case err := <-result:
		_ = lock.Close()
		if !errors.Is(err, errDayBusy) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		_ = lock.Close()
		<-result
		t.Fatal("waited behind ordinary send")
	}
}

func TestManagerDayPendingCompletion(t *testing.T) {
	f := newDayFixture(t)
	b := f.boss.Box
	now := time.Now()
	p, err := b.claimManagerDay("%1", "fake", now)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.receiveDay("%1", "fake", p); err != nil {
		t.Fatal(err)
	}
	if p, err := b.claimManagerDay("%1", "fake", now); p != "" || err == nil || !strings.Contains(err.Error(), "pending") {
		t.Fatal("receipt looks complete", err)
	}
	if _, err := f.prepareMorning(f.client, p, now); err != nil {
		t.Fatal(err)
	}
	if p, err := b.claimManagerDay("%1", "fake", now); p != "" || err != nil {
		t.Fatal("completed effect", err)
	}
}

func TestManagerDayShortTakeLock(t *testing.T) {
	f := newDayFixture(t)
	b := f.boss.Box
	if ok, err := b.Add(Note{Kind: Message, Text: "keep"}, time.Now()); err != nil || !ok {
		t.Fatal(err)
	}
	probe, err := os.Open(b.path + ".lock")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = probe.Close() }()
	calls := 0
	c := tmux.NewFake(func(a []string) (string, error) {
		if err := syscall.Flock(int(probe.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); errors.Is(err, syscall.EWOULDBLOCK) {
			calls++
		} else if err != nil {
			t.Fatal(err)
		} else if err := syscall.Flock(int(probe.Fd()), syscall.LOCK_UN); err != nil {
			t.Fatal(err)
		}
		return f.client.Run(a...)
	})
	if bt, err := f.takeWithDay(c, b); err != nil || len(bt.Notes) != 1 || calls != 1 {
		t.Fatal("tmux calls under lock", calls, err)
	}
}

func TestManagerDayDraftDuringSetup(t *testing.T) {
	f := newDayFixture(t)
	c := tmux.NewFake(func(a []string) (string, error) {
		if a[0] == "set-buffer" {
			f.draft = "user draft"
		}
		return f.client.Run(a...)
	})
	if sent, err := f.deliver(c, control.RealClock); sent || !errors.Is(err, errDayBusy) || f.draft != "user draft" || f.pastes != 0 {
		t.Fatal(sent, err, f.draft)
	}
}

func TestManagerDayAbortBoundToAttempt(t *testing.T) {
	f := newDayFixture(t)
	b := f.boss.Box
	now := time.Now()
	old, err := b.claimManagerDay("%1", "fake", now)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.abortDay(now, old); err != nil {
		t.Fatal(err)
	}
	if err := b.receiveDay("%1", "fake", old); !errors.Is(err, errDayOwner) {
		t.Fatal(err)
	}
	p, err := b.claimManagerDay("%1", "fake", now)
	if err != nil || p == old {
		t.Fatal(err)
	}
	if err := f.abortDay(now, old); !errors.Is(err, errDayUnconfirmed) {
		t.Fatal(err)
	}
	if err := b.receiveDay("%1", "fake", p); err != nil {
		t.Fatal(err)
	}
	if err := f.abortDay(now, p); !errors.Is(err, errDayUnconfirmed) {
		t.Fatal(err)
	}
}

func TestManagerDayAttachAtInput(t *testing.T) {
	for _, step := range []string{"paste-buffer", "send-keys"} {
		t.Run(step, func(t *testing.T) {
			f := newDayFixture(t)
			warned := false
			c := tmux.NewFake(func(a []string) (string, error) {
				if a[0] == "display-message" && strings.Contains(a[len(a)-1], "draft") {
					warned = true
				}
				if a[0] == "if-shell" && strings.Contains(a[5], step) {
					f.draft = "new user edit"
					if strings.Contains(a[4], "#{==:#{session_attached},0}") && strings.Contains(a[4], "#{==:#{session_last_attached},}") && strings.Contains(a[4], "#{==:#{window_linked},0}") {
						return "refused", nil
					}
				}
				return f.client.Run(a...)
			})
			sent, err := f.deliver(c, control.RealClock)
			if sent || err == nil || f.enters != 0 || f.draft != "new user edit" || warned != (step == "send-keys") {
				t.Fatal(sent, err, f.draft, warned)
			}
		})
	}
}

func TestManagerDayInterruptedAfterReceipt(t *testing.T) {
	for _, kind := range []string{agent.Claude, agent.Agy, agent.Codex} {
		for _, fail := range []string{"off", "self error", "held", "clear error"} {
			t.Run(kind+"/"+fail, func(t *testing.T) {
				f := dayFixtureFor(t, kind)
				now := time.Now()
				b := f.boss.Box
				p, err := b.claimManagerDay(f.pane, f.conversation, now)
				if err != nil {
					t.Fatal(err)
				}
				if ok, err := b.Add(Note{Kind: Message, Text: "OTHER_NOTE"}, now); err != nil || !ok {
					t.Fatal(err)
				}
				switch fail {
				case "held":
					f.handoff = ClearValue(f.conversation, "fixture", now.Add(time.Hour))
				case "clear error":
					f.handoff = "malformed"
				}
				unavailable := errors.New("session lookup failed")
				accepted := false
				c := tmux.NewFake(func(args []string) (string, error) {
					format := args[len(args)-1]
					if accepted && format == tmux.Format[sessionView]() {
						switch fail {
						case "off":
							return tmux.FormatRow("$1", "100", Manager, "1", "off", b.socket), nil
						case "self error":
							return "", unavailable
						}
					}
					if format == tmux.Format[control.Status]() {
						accepted = true
					}
					return f.client.Run(args...)
				})
				var out string
				if kind == agent.Agy {
					out, _, err = AgyBossHook(c, f.pane, []byte(`{"hookEventName":"PreInvocation","conversationId":"fake","invocationNum":0,"lastUserInput":"`+p+`"}`), nil)
				} else {
					out, _, err = BossHookFor(c, f.pane, kind, []byte(`{"hook_event_name":"UserPromptSubmit","session_id":"fake","prompt":"`+p+`"}`), noHint)
				}
				switch fail {
				case "self error":
					if !errors.Is(err, unavailable) {
						t.Fatal("lost lookup error", err)
					}
				case "clear error":
					if err == nil || !strings.Contains(err.Error(), OptHandoff) {
						t.Fatal("lost clear error", err)
					}
				default:
					if err != nil {
						t.Fatal(err)
					}
				}
				date := now.Format(time.DateOnly)
				d, err := readDay(b.dayPath(date), date)
				if err != nil || !d.Received || d.Summary != "" || d.Effect != "pending" {
					t.Fatal(d, err)
				}
				state, err := b.locked()
				if err != nil || len(state.Notes) != 1 || state.Held != nil || state.Notes[0].Text != "OTHER_NOTE" {
					t.Fatal("lost unrelated note", err)
				}
				if strings.Count(out, dayReplay) != 1 || strings.Contains(out, "Morning review") || strings.Contains(out, "OTHER_NOTE") {
					t.Fatalf("missing safe interruption context: %q", out)
				}
			})
		}
	}
}
