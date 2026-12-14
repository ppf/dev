package todo

import (
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/sidebar"
)

func TestBotCardUIDs(t *testing.T) {
	s := store(t)
	now := time.Now()
	valid := regexp.MustCompile("^c-[a-z0-9]{8}$")
	seen := map[string]bool{}
	for i := range 1000 {
		if i%20 == 0 {
			if err := s.Clear(now); err != nil {
				t.Fatal(err)
			}
		}
		it, err := s.AddBot(Item{Text: fmt.Sprintf("private card %d", i), Details: "details", Origin: &Origin{Kind: "bot", Name: "writer"}}, now)
		if err != nil {
			t.Fatal(err)
		}
		if !valid.MatchString(it.UID) || seen[it.UID] {
			t.Fatalf("invalid or duplicate uid %q", it.UID)
		}
		seen[it.UID] = true
	}
	events, err := ReadEvents()
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range events {
		if e.Kind == TallyBotAdded {
			if !seen[e.UID] {
				t.Fatalf("unexpected add %+v", e)
			}
			delete(seen, e.UID)
		}
	}
	if len(seen) != 0 {
		t.Fatalf("%d adds missing", len(seen))
	}
	path, err := tallyPath()
	if err != nil {
		t.Fatal(err)
	}
	if st, err := os.Stat(path); err != nil || st.Mode().Perm() != 0600 {
		t.Fatalf("tally mode: %v %v", st, err)
	}
	if log, err := os.ReadFile(path); err != nil || strings.Contains(string(log), "private card") {
		t.Fatalf("tally contains title or failed to read: %v", err)
	}
}

func TestBotCardTicks(t *testing.T) {
	start := time.Unix(1_800_000_000, 0)
	now := start.Add(time.Minute)
	for _, tc := range []struct{ name, by, result string }{
		{"Done", Boss, "built"}, {"DoneText", DoneByYou, "checked"}, {"Withdraw", DoneByDev, "superseded"},
		{"DoneBot", "bot:closer", "obsolete"}, {"Until", DoneByUntil, ""}, {"Lookup", DoneByPR, ""},
		{"UntilMove", DoneByUntil, ""}, {"UntilMerge", DoneByUntil, ""},
		{"Expire", DoneByDev, "closed by dev: restarted on v1.0.0"},
		{"Answer", DoneByYou, ""}, {"AnswerChat", DoneByYou, ""}, {"AnswerChatDeferred", DoneByYou, ""},
		{"RelayBot", DoneByYou, ""}, {"Settle", DecidedManager, ""}, {"Decide", Boss, ""}, {"Overrule", DoneByYou, ""},
		{"Set", "actor", ""}, {"Clear", "actor", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := store(t)
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			it := Item{Text: "Original", Details: "details", Origin: &Origin{Kind: "bot", Name: "writer"}}
			switch tc.name {
			case "Until", "UntilMove", "UntilMerge":
				it.On, it.Until = "worker", now.Unix()
			case "Lookup":
				it.Link, it.DoneOn = prURL, "merged"
			case "Expire":
				it.Ends = "restart:v1.0.0"
			case "Set", "Clear":
				it.Quiet = true
			case "Settle", "Decide", "Overrule", "Answer", "AnswerChat", "AnswerChatDeferred", "RelayBot":
				it.Options, it.Type = obviousOptions, "work_order"
				if tc.name == "RelayBot" {
					bot, enable := botProjectFixture(t, "alpha")
					enable(true)
					s = bot
				}
			}
			var id int
			var err error
			if tc.name == "Decide" || tc.name == "Overrule" {
				id, err = s.Decide(it, testReason("known flake"), start)
			} else {
				id, err = s.Add(it, start)
			}
			must(err)
			kind, of := TallyBotDone, ""
			switch tc.name {
			case "Done":
				err = s.WithResult("built").Done([]int{id}, now)
			case "DoneText":
				err = s.WithResult("checked").DoneText(id, it.Text, now)
			case "Withdraw":
				err = s.Withdraw(id, it.Text, "superseded", now)
			case "DoneBot":
				err = s.DoneBot(shownOf(t, s, id, start), BotClose{Text: it.Text, By: Origin{Kind: "bot", Name: "closer"}, Reason: "obsolete"}, now)
			case "Until":
				_, err = s.Add(Item{Text: "prune"}, now)
			case "UntilMove", "UntilMerge":
				other := deskStore(t, "local_other")
				_, err = other.Add(Item{Text: "stays open"}, start)
				must(err)
				if tc.name == "UntilMerge" {
					_, err = s.Add(Item{Text: "also open"}, start)
					must(err)
					_, err = other.TakeOver(s, now)
				} else {
					_, err = s.TakeOver(other, now)
				}
			case "Lookup":
				err = s.Lookup(now, LookupTTL, 0, func(string) (sidebar.PRView, error) { return sidebar.PRView{State: "MERGED"}, nil })
			case "Expire":
				expired(t, s, now, Start{Version: "v1.0.0", At: now.Unix()})
			case "Answer":
				_, err = s.Answer(id, it.Text, "1", 0, now)
			case "AnswerChat", "AnswerChatDeferred":
				in := ChatAnswer{Question: it.Text, Answer: "Re-run the job", Quote: "yes", Channel: "typed", Before: now.Unix(), ExpectAdded: start.Unix(), ExpectOpts: it.Options}
				if tc.name == "AnswerChatDeferred" {
					in.AfterCommit = func() error { return nil }
				}
				_, err = s.AnswerChat(id, in, now)
			case "RelayBot":
				row := readBotRows(t, s, start, "ask")[0]
				_, _, err = s.RelayBot(Relay{Key: row.AskKey, Rev: row.Rev, Pick: "1", Quote: "yes"}, noHandOn, func() error { return nil }, now)
			case "Settle":
				_, err = s.Settle(id, it.Text, "1", testReason("known flake"), noHandOn, now)
			case "Overrule":
				_, _, err = s.Overrule(id, it.Text, "2", "", now)
			case "Set", "Clear":
				kind, of = TallyBotRemoved, strings.ToLower(tc.name)
				_, err = s.Add(Item{Text: "ordinary"}, now)
				must(err)
				ticked, err := s.Add(Item{Text: "ticked", Origin: it.Origin}, now)
				must(err)
				must(s.Done([]int{ticked}, now))
				s = s.WithJournalActor("actor", "cli")
				if tc.name == "Set" {
					must(s.Set([]string{"new"}, now))
				} else {
					must(s.Clear(now))
				}
			}
			must(err)
			events, err := ReadEvents()
			must(err)
			var found, closed int
			for _, e := range events {
				if e.Kind == TallyBotClosed {
					closed++
				} else if e.Kind != kind || tc.name == "Overrule" && e.At == start.Unix() {
					continue
				} else {
					found++
				}
				if e.Boss != s.Name() || e.ID != id || e.DoneBy != tc.by || e.Result != tc.result || e.Of != of || e.Hash != TextHash(it.Text) {
					t.Errorf("unexpected event %+v", e)
				}
			}
			if found != 1 || (tc.name == "DoneBot") != (closed == 1) {
				t.Fatalf("events %+v", events)
			}
		})
	}
}

func TestBotCardTakeOver(t *testing.T) {
	from := store(t)
	to := deskStore(t, "local_target")
	now := time.Now()
	it, err := from.AddBot(Item{Text: "task", Details: "details", Origin: &Origin{Kind: "bot", Name: "writer"}}, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := to.Set([]string{"first"}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := to.TakeOver(from, now); err != nil {
		t.Fatal(err)
	}
	if got := shownOf(t, to, 2, now); got.UID != it.UID {
		t.Fatalf("uid after move %q, want %q", got.UID, it.UID)
	}
}

func TestBotCardRemovalJournalCaller(t *testing.T) {
	s, enable := botProjectFixture(t, "alpha")
	enable(true)
	now := time.Now()
	it, err := s.AddBot(Item{Text: "card", Details: "details", Origin: &Origin{Kind: "bot", Name: "writer"}}, now)
	if err != nil {
		t.Fatal(err)
	}
	s = s.WithJournalCaller(func() (string, error) { return "boss:boss-alpha", nil })
	if err := s.Clear(now); err != nil {
		t.Fatal(err)
	}
	events, err := ReadEvents()
	if err != nil || len(events) != 2 || events[1].UID != it.UID || events[1].DoneBy != "boss:boss-alpha" {
		t.Fatalf("removal: %+v, %v", events, err)
	}
}

func TestBotCardsConcurrentMove(t *testing.T) {
	for _, action := range []string{"reopen", "tick"} {
		t.Run(action, func(t *testing.T) {
			s := store(t)
			now := time.Now()
			it, err := s.AddBot(Item{Text: "card", Details: "details", Origin: &Origin{Kind: "bot", Name: "writer"}}, now)
			if err != nil {
				t.Fatal(err)
			}
			if err := s.Replace(it.ID, Item{Text: it.Text, On: Me}, now); err != nil {
				t.Fatal(err)
			}
			tick := func() error {
				if err := s.WithResult("built").Done([]int{it.ID}, now); err != nil {
					return err
				}
				return s.Clear(now)
			}
			if action == "reopen" {
				if err := tick(); err != nil {
					t.Fatal(err)
				}
			}
			moved := false
			reader := s.WithFault(func(phase string) error {
				if phase != "before-read-done" || moved {
					return nil
				}
				moved = true
				if action == "tick" {
					return tick()
				}
				_, err := s.Reopen(it.ID, it.Text, now.Add(time.Minute))
				return err
			})
			reader.diskOnly = true
			l, err := reader.readCardList(now.Add(2 * time.Minute))
			if err != nil || !moved {
				t.Fatalf("move %t, read: %v", moved, err)
			}
			if action == "reopen" {
				if len(l.Items) != 1 || l.Items[0].UID != it.UID || l.Items[0].Done || len(l.Finished) != 0 {
					t.Fatalf("want reopened card, got %+v", l)
				}
			} else if len(l.Items) != 0 || len(l.Finished) != 1 || l.Finished[0].UID != it.UID || l.Finished[0].Result != "built" {
				t.Fatalf("want ticked card, got %+v", l)
			}
		})
	}
}
