package inbox

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/openbot"
	"github.com/ppf/dev/internal/todo"
)

type relayTest struct {
	t    *testing.T
	list todo.Store
	boss Boss
	now  time.Time
}

func newRelayTest(t *testing.T) relayTest {
	_, list, boss, now := botMessageFixture(t)
	return relayTest{t, list, boss, now}
}

func (r relayTest) setBot(on bool) {
	r.t.Helper()
	path, err := config.DefaultPath()
	mustBotTest(r.t, err)
	data, err := os.ReadFile(path)
	mustBotTest(r.t, err)
	from, to := "bot_all = true", "bot_all = false"
	if on {
		from, to = to, from
	}
	mustBotTest(r.t, os.WriteFile(path, []byte(strings.ReplaceAll(string(data), from, to)), 0o600))
}

func (r relayTest) ask(list todo.Store, text string) todo.Relay {
	r.t.Helper()
	_, err := list.Add(todo.Item{Text: text, Options: []string{"Run | all checks (Recommended)", "Wait"}}, r.now)
	mustBotTest(r.t, err)
	e := r.last(list)
	return todo.Relay{Key: e.AskKey, Rev: e.Rev, Pick: "Run", Quote: "Yes,\nrun it"}
}

func (r relayTest) last(list todo.Store) openbot.Event {
	r.t.Helper()
	page, err := list.BotRead(0, 500, r.now)
	mustBotTest(r.t, err)
	return page.Events[len(page.Events)-1]
}

func (r relayTest) relay(list todo.Store, in todo.Relay) (todo.RelayReceipt, *bool, error) {
	return list.RelayBot(in, func(it todo.Item) bool {
		return IsHandOn(it.Text, it.Options)
	}, func() error { return nil }, r.now)
}

func (r relayTest) notes(b Boss) (texts []string) {
	r.t.Helper()
	s, err := b.Box.read()
	mustBotTest(r.t, err)
	for _, n := range s.Notes {
		texts = append(texts, n.String())
	}
	return texts
}

func TestOpenBotRelay(t *testing.T) {
	r := newRelayTest(t)
	in := r.ask(r.list, "Run checks?")
	in.Why = "They are cheap"
	first, committed, err := r.relay(r.list, in)
	mustBotTest(t, err)
	if committed == nil || !*committed || first.Seq != 2 || !first.Known || !first.Waits {
		t.Fatalf("receipt %+v, %v", first, committed)
	}
	row := r.last(r.list)
	var data map[string]any
	mustBotTest(t, json.Unmarshal(row.Data, &data))
	if row.Type != "answer" || row.Seq != 2 || row.Actor != OpenBotPeer || row.Via != "bot" || row.AskKey != in.Key || row.Rev != in.Rev ||
		len(data) != 7 || data["pick"] != "Run" || data["quote"] != in.Quote || data["reason"] != in.Why || data["on_behalf_of"] != "user" ||
		data["snapshot"] == nil || data["item_added"] == nil || data["item_done"] == nil {
		t.Fatalf("answer row %+v: %s", row, row.Data)
	}
	for range 2 {
		mustBotTest(t, r.boss.DeliverRelays(r.list, r.now))
	}
	want := `you answered #1 "Run checks?" via OpenBot ("Yes,\nrun it"): "Run"`
	if got := r.notes(r.boss); len(got) != 1 || got[0] != want {
		t.Fatalf("notes %q, want %q", got, want)
	}
	// The full option text is the same pick
	for _, pick := range []string{"Run", "run | all checks", "1"} {
		again := in
		again.Pick = pick
		got, _, err := r.relay(r.list, again)
		mustBotTest(t, err)
		if got.Seq != first.Seq || !got.Known || got.Waits {
			t.Fatalf("replay %q: %+v", pick, got)
		}
	}
	for name, change := range map[string]func(*todo.Relay){
		"pick": func(x *todo.Relay) { x.Pick = "Wait" }, "quote": func(x *todo.Relay) { x.Quote = "Yes, run it" },
		"why": func(x *todo.Relay) { x.Why = "" }, "revision": func(x *todo.Relay) { x.Rev++ }, "key": func(x *todo.Relay) { x.Key = "other" },
	} {
		changed := in
		change(&changed)
		if _, committed, err := r.relay(r.list, changed); !errors.As(err, new(todo.Refused)) || committed == nil || *committed {
			t.Fatalf("changed %s: %v, %v", name, committed, err)
		}
	}
	_, err = r.list.AnswerPick(1, "Run checks?", "Wait", "", "", 0, r.now)
	var already todo.Answered
	if !errors.As(err, &already) || !strings.Contains(err.Error(), "via OpenBot") {
		t.Fatalf("a board's late answer: %v", err)
	}
	if page, err := r.list.BotRead(0, 100, r.now); err != nil || page.Tail != 2 {
		t.Fatalf("journal after replays: %+v, %v", page, err)
	}
}

func TestOpenBotRelayJournalKeepsLineSeparators(t *testing.T) {
	r := newRelayTest(t)
	in := r.ask(r.list, "Separators?")
	in.Quote = "Yes\u2028run\u2029it"
	_, _, err := r.relay(r.list, in)
	mustBotTest(t, err)
	var data struct{ Quote string }
	mustBotTest(t, json.Unmarshal(r.last(r.list).Data, &data))
	if data.Quote != in.Quote {
		t.Fatalf("journal quote %q, want %q", data.Quote, in.Quote)
	}
}

// The user's words and the answer never run into each other in the boss's note.
func TestOpenBotRelayNoteFields(t *testing.T) {
	note := func(quote, answer string) string { return AnswerBot(1, "Which?", answer, quote).String() }
	if got, want := note("Zażółć, \"tak\"\nteraz", "Run"), `you answered #1 "Which?" via OpenBot ("Zażółć, \"tak\"\nteraz"): "Run"`; got != want {
		t.Fatalf("note %s, want %s", got, want)
	}
	if got, want := note("a\tb\n👩\u200d💻", "\\d+\u00a0x"), `("a\tb\n`+"👩\u200d💻"+`"): "\\d+`+"\u00a0x"+`"`; !strings.HasSuffix(got, want) {
		t.Fatalf("note %s, want it to end %s", got, want)
	}
	if got, want := note("a\u2028b\u2029c", "d\u2028e"), `("a\nb\nc"): "d\ne"`; !strings.HasSuffix(got, want) {
		t.Fatalf("note %s, want it to end %s", got, want)
	}
	seen := map[string][2]string{}
	parts := []string{"Alpha", "Beta", `"`, `"): "`, `"): `, "): ", "(", `\`, `\n`, "\n"}
	var texts []string
	for _, a := range parts {
		for _, b := range parts {
			texts = append(texts, a, a+b, a+b+"Gamma")
		}
	}
	for _, quote := range texts {
		for _, answer := range texts {
			got, is := note(quote, answer), [2]string{quote, answer}
			if was, ok := seen[got]; ok && was != is {
				t.Fatalf("%q and %q both read %s", was, is, got)
			}
			if strings.Contains(got, "\n") {
				t.Fatalf("a note of more than one line: %s", got)
			}
			seen[got] = is
		}
	}
}

func TestOpenBotRelayRefusals(t *testing.T) {
	r := newRelayTest(t)
	stale := func(in todo.Relay, what string) {
		t.Helper()
		if _, committed, err := r.relay(r.list, in); !errors.Is(err, todo.ErrStaleAsk) || err.Error() != "stale ask" || committed == nil || *committed {
			t.Fatalf("%s: %v, %v", what, committed, err)
		}
	}
	in := r.ask(r.list, "Changed?")
	_, err := r.list.ReplaceAsk(1, todo.Item{Details: "More"}, r.now)
	mustBotTest(t, err)
	stale(in, "changed ask")
	in.Rev++
	_, err = r.list.AnswerPick(1, "Changed?", "Wait", "", todo.ViaPage, 0, r.now)
	mustBotTest(t, err)
	stale(in, "answered on the page")
	_, err = r.list.Reopen(1, "Changed?", r.now)
	mustBotTest(t, err)
	stale(in, "reopened")

	in = r.ask(r.list, "Closed?")
	mustBotTest(t, r.list.Done([]int{2}, r.now))
	stale(in, "closed ask")
	in = r.ask(r.list, "Quiet?")
	_, err = r.list.ReplaceAsk(3, todo.Item{Quiet: true}, r.now)
	mustBotTest(t, err)
	stale(in, "test item")

	for _, it := range []todo.Item{
		{Text: "Hand it over?", Options: []string{"Yes", "No"}, HandOn: &todo.HandOnSpec{TargetBoss: "boss-other", Brief: "b", BriefSHA256: "s", Revision: 1}},
		{Text: "Hand on to boss-other: a brief", Options: []string{HandItOn, DropIt}},
		{Text: "Clear the manager?", Options: []string{"Clear", "Not now"}, ClearOffer: true},
	} {
		_, err := r.list.Add(it, r.now)
		mustBotTest(t, err)
		e := r.last(r.list)
		_, committed, err := r.relay(r.list, todo.Relay{Key: e.AskKey, Rev: e.Rev, Pick: "Yes", Quote: "Yes"})
		if !errors.As(err, new(todo.Refused)) || errors.Is(err, todo.ErrStaleAsk) || *committed {
			t.Fatalf("%s: %v", it.Text, err)
		}
	}

	in = r.ask(r.list, "Switched?")
	r.setBot(false)
	if _, _, err := r.relay(r.list, in); !errors.Is(err, todo.ErrBotDisabled) {
		t.Fatalf("bot off: %v", err)
	}
	r.setBot(true)
	stale(in, "revision from before the switch-off")
	page, err := r.list.BotRead(0, 500, r.now)
	mustBotTest(t, err)
	for _, e := range page.Events {
		if e.AskKey == in.Key {
			in.Rev = e.Rev
		}
	}
	if _, _, err := r.relay(r.list, in); err != nil {
		t.Fatalf("new revision: %v", err)
	}
	notReady := errors.New("inbox off")
	in = r.ask(r.list, "No inbox?")
	_, committed, err := r.list.RelayBot(in, func(todo.Item) bool { return false }, func() error { return notReady }, r.now)
	if !errors.Is(err, notReady) || *committed || r.last(r.list).Type != "ask" {
		t.Fatalf("unreachable boss: %v, %v", committed, err)
	}
}

func TestOpenBotRelayRacesBoard(t *testing.T) {
	r := newRelayTest(t)
	for i := range 10 {
		in := r.ask(r.list, "Race?")
		var relayErr, boardErr error
		var wg sync.WaitGroup
		wg.Go(func() { _, _, relayErr = r.relay(r.list, in) })
		wg.Go(func() { _, boardErr = r.list.AnswerPick(i+1, "Race?", "Wait", "", todo.ViaPage, 0, r.now) })
		wg.Wait()
		if (relayErr == nil) == (boardErr == nil) {
			t.Fatalf("round %d: relay %v, board %v", i, relayErr, boardErr)
		}
	}
	page, err := r.list.BotRead(0, 500, r.now)
	mustBotTest(t, err)
	if page.Tail != 20 {
		t.Fatalf("%d rows for 10 asks and 10 answers", page.Tail)
	}
}

func TestOpenBotRelayDeliveryFaults(t *testing.T) {
	for _, phase := range []string{"list", "append", "ack", "inbox", "delivered"} {
		t.Run(phase, func(t *testing.T) {
			r := newRelayTest(t)
			in := r.ask(r.list, "Durable?")
			fault := errors.New("injected fault")
			faulty := r.list.WithFault(func(at string) error {
				if at == phase {
					return fault
				}
				return nil
			})
			got, committed, err := r.relay(faulty, in)
			switch phase {
			case "list":
				if !errors.Is(err, fault) || *committed || r.last(r.list).Type != "ask" {
					t.Fatalf("list fault: %v, %v", committed, err)
				}
			case "append", "ack":
				if !errors.Is(err, fault) || !*committed || got.Seq != 2 {
					t.Fatalf("journal fault: %+v, %v, %v", got, committed, err)
				}
			default:
				mustBotTest(t, err)
				if err := r.boss.DeliverRelays(faulty, r.now); !errors.Is(err, fault) {
					t.Fatalf("delivery fault: %v", err)
				}
			}
			// The boss closed and opened again: an earlier enqueue still counts
			reopened := Boss{Name: r.boss.Name, Box: Box{path: filepath.Join(filepath.Dir(r.boss.Box.path), "reopened.json")}}
			got, _, err = r.relay(r.list, in)
			mustBotTest(t, err)
			if got.Seq != 2 || !got.Known || !got.Waits {
				t.Fatalf("retry: %+v", got)
			}
			mustBotTest(t, reopened.DeliverRelays(r.list, r.now))
			mustBotTest(t, r.boss.DeliverRelays(r.list, r.now))
			if n := len(r.notes(r.boss)) + len(r.notes(reopened)); n != 1 {
				t.Fatalf("%d notes", n)
			}
		})
	}
}

// A list whose rename showed but whose directory sync failed may hold the answer.
func TestOpenBotRelayUncertainCommit(t *testing.T) {
	r := newRelayTest(t)
	in := r.ask(r.list, "Synced?")
	_, committed, err := r.relay(r.list.WithFault(func(at string) error {
		if at == "list" {
			return openbot.Renamed{}
		}
		return nil
	}), in)
	if committed != nil || !errors.As(err, new(openbot.Renamed)) {
		t.Fatalf("uncertain commit: %v, %v", committed, err)
	}
}

// The inbox is synced while it holds a relayed answer, and not for good after.
func TestOpenBotRelaySyncsItsInbox(t *testing.T) {
	r := newRelayTest(t)
	_, _, err := r.relay(r.list, r.ask(r.list, "Synced inbox?"))
	mustBotTest(t, err)
	mustBotTest(t, r.boss.DeliverRelays(r.list, r.now))
	s, err := r.boss.Box.read()
	mustBotTest(t, err)
	if !s.holdsNote(isRelay) {
		t.Fatalf("the relayed note doesn't count: %+v", s.Notes)
	}
	s.Notes, s.InFlight = nil, &flight{Notes: s.Notes}
	if !s.holdsNote(isRelay) {
		t.Fatal("the relayed note in flight doesn't count")
	}
	s.InFlight = nil
	if s.holdsNote(isRelay) || len(s.Relayed) != 1 {
		t.Fatal("a delivered relay still counts, or is forgotten")
	}
}

func TestOpenBotRelayAgainAfterReopen(t *testing.T) {
	r := newRelayTest(t)
	in := r.ask(r.list, "Twice?")
	_, _, err := r.relay(r.list, in)
	mustBotTest(t, err)
	mustBotTest(t, r.boss.DeliverRelays(r.list, r.now))
	_, err = r.list.Reopen(1, "Twice?", r.now)
	mustBotTest(t, err)
	in.Rev, in.Pick, in.Quote = r.last(r.list).Rev, "Only the fast ones | today", "The fast ones"
	for range 2 {
		_, _, err = r.relay(r.list, in)
		mustBotTest(t, err)
		mustBotTest(t, r.boss.DeliverRelays(r.list, r.now))
	}
	if got := r.notes(r.boss); len(got) != 2 || !strings.HasSuffix(got[1], `via OpenBot ("The fast ones"): "Only the fast ones | today"`) {
		t.Fatalf("notes of both answers: %q", got)
	}
}

func TestOpenBotRelayRefusesDroppedOption(t *testing.T) {
	r := newRelayTest(t)
	in := r.ask(r.list, "Which?")
	_, err := r.list.ReplaceAsk(1, todo.Item{Options: []string{"Wait", "Stop"}}, r.now)
	mustBotTest(t, err)
	in.Rev = r.last(r.list).Rev
	if _, committed, err := r.relay(r.list, in); !errors.As(err, new(todo.Refused)) || !strings.Contains(err.Error(), "changed or removed") || *committed {
		t.Fatalf("a removed option: %v, %v", committed, err)
	}
}

// The bot asking again for a lost receipt gets it, also when another boss took the list over meanwhile.
func TestOpenBotRelayReceiptAfterTakeOver(t *testing.T) {
	r := newRelayTest(t)
	in, open := r.ask(r.list, "Moved?"), r.ask(r.list, "Still open?")
	_, _, err := r.relay(r.list, in)
	mustBotTest(t, err)
	r.setBot(false)
	taker, err := todo.BotStore("off", botTestSocket)
	mustBotTest(t, err)
	_, err = taker.TakeOver(r.list, r.now.Add(time.Second))
	mustBotTest(t, err)
	r.setBot(true)
	got, committed, err := r.relay(r.list, in)
	mustBotTest(t, err)
	if committed == nil || !*committed || got.Seq != 3 {
		t.Fatalf("receipt after the take-over: %+v, %v", got, committed)
	}
	if _, committed, err := r.relay(r.list, open); !errors.As(err, new(todo.Refused)) || *committed {
		t.Fatalf("a new relay to a moved list: %v, %v", committed, err)
	}
}

func TestOpenBotRelayNeedsItsJournal(t *testing.T) {
	r := newRelayTest(t)
	in := r.ask(r.list, "Journal?")
	state, err := config.StateDir()
	mustBotTest(t, err)
	path := filepath.Join(state, "openbot", "trial", "events.jsonl")
	good, err := os.ReadFile(path)
	mustBotTest(t, err)
	mustBotTest(t, os.WriteFile(path, []byte("corrupt\n"), 0o600))
	if _, _, err := r.relay(r.list, in); err == nil || errors.As(err, new(todo.Refused)) {
		t.Fatalf("broken journal: %v", err)
	}
	mustBotTest(t, os.WriteFile(path, good, 0o600))
	if got, _, err := r.relay(r.list, in); err != nil || got.Seq != 2 {
		t.Fatalf("after the repair: %+v, %v", got, err)
	}
}

func TestOpenBotRelayDeliveredAfterSwitchOff(t *testing.T) {
	r := newRelayTest(t)
	in := r.ask(r.list, "Committed?")
	_, _, err := r.relay(r.list, in)
	mustBotTest(t, err)
	// dev died before the inbox write; a list write with the bot off keeps the delivery
	r.setBot(false)
	_, err = r.list.Add(todo.Item{Text: "Other work"}, r.now)
	mustBotTest(t, err)
	for range 2 {
		mustBotTest(t, r.boss.recoverRelays(botTestSocket, r.now))
	}
	if got := r.notes(r.boss); len(got) != 1 || !strings.Contains(got[0], `"Committed?" via OpenBot`) {
		t.Fatalf("notes after the switch-off: %q", got)
	}
	if _, _, err := r.relay(r.list, in); !errors.Is(err, todo.ErrBotDisabled) {
		t.Fatalf("relay with the bot off: %v", err)
	}
}

func TestOpenBotReopenDropsUndeliveredRelay(t *testing.T) {
	for _, on := range []bool{true, false} {
		r := newRelayTest(t)
		_, _, err := r.relay(r.list, r.ask(r.list, "Taken back?"))
		mustBotTest(t, err)
		r.setBot(on)
		_, err = r.list.Reopen(1, "Taken back?", r.now)
		mustBotTest(t, err)
		mustBotTest(t, r.boss.DeliverRelays(r.list, r.now))
		if got := r.notes(r.boss); len(got) != 0 {
			t.Fatalf("bot %t: notes of an answer taken back: %q", on, got)
		}
	}
}

// legacyWrite drops what v0.123.0 drops from the trial's list.
func (r relayTest) legacyWrite() {
	r.t.Helper()
	state, err := config.StateDir()
	mustBotTest(r.t, err)
	lists, err := filepath.Glob(filepath.Join(state, "todo", "*boss-trial.json"))
	if err != nil || len(lists) != 1 {
		r.t.Fatalf("lists %v, %v", lists, err)
	}
	data, err := os.ReadFile(lists[0])
	mustBotTest(r.t, err)
	var list map[string]json.RawMessage
	mustBotTest(r.t, json.Unmarshal(data, &list))
	delete(list, "openbot")
	mustBotTest(r.t, writeJSON(lists[0], list))
}

func TestOpenBotRelayAfterLegacyListWrite(t *testing.T) {
	r := newRelayTest(t)
	in := r.ask(r.list, "Old dev?")
	_, _, err := r.relay(r.list, in)
	mustBotTest(t, err)
	mustBotTest(t, r.boss.DeliverRelays(r.list, r.now))
	r.legacyWrite()
	got, committed, err := r.relay(r.list, in)
	mustBotTest(t, err)
	if !*committed || got.Seq != 2 || got.Known {
		t.Fatalf("rebuilt receipt: %+v", got)
	}
	mustBotTest(t, r.boss.DeliverRelays(r.list, r.now))
	if got := r.notes(r.boss); len(got) != 1 {
		t.Fatalf("want the one note from before the old write: %q", got)
	}
	in.Quote = "Other words"
	if _, _, err := r.relay(r.list, in); !errors.As(err, new(todo.Refused)) {
		t.Fatalf("changed input after the rebuild: %v", err)
	}
}

// Known limit: an old dev's list write between the commit and its journal row loses both; the retry never claims it queued.
func TestOpenBotRelayLostToLegacyListWrite(t *testing.T) {
	r := newRelayTest(t)
	in := r.ask(r.list, "Lost?")
	fault := errors.New("injected fault")
	_, committed, err := r.relay(r.list.WithFault(func(at string) error {
		if at == "append" {
			return fault
		}
		return nil
	}), in)
	if !errors.Is(err, fault) || !*committed {
		t.Fatalf("relay before its row: %v, %v", committed, err)
	}
	r.legacyWrite()
	got, committed, err := r.relay(r.list, in)
	if !errors.Is(err, todo.ErrStaleAsk) || committed == nil || *committed || got.Seq != 0 {
		t.Fatalf("retry: %+v, %v, %v", got, committed, err)
	}
	mustBotTest(t, r.boss.DeliverRelays(r.list, r.now))
	if got := r.notes(r.boss); len(got) != 0 {
		t.Fatalf("notes %q", got)
	}
}

func TestOpenBotRelayTwoProjects(t *testing.T) {
	r := newRelayTest(t)
	other, err := todo.BotStore("other", botTestSocket)
	mustBotTest(t, err)
	otherBox, err := Open(botTestSocket, "$1-1")
	mustBotTest(t, err)
	otherBoss := Boss{Name: other.Boss(), Box: otherBox}
	one, two := r.ask(r.list, "Same?"), r.ask(other, "Same?")
	if _, _, err := r.relay(other, one); !errors.Is(err, todo.ErrStaleAsk) {
		t.Fatalf("another project's key: %v", err)
	}
	two.Quote = "Second project"
	for _, x := range []struct {
		list todo.Store
		in   todo.Relay
	}{{r.list, one}, {other, two}, {r.list, one}, {other, two}} {
		if got, _, err := r.relay(x.list, x.in); err != nil || got.Seq != 2 {
			t.Fatalf("%s: %+v, %v", x.list.Boss(), got, err)
		}
	}
	mustBotTest(t, r.boss.recoverRelays(botTestSocket, r.now))
	mustBotTest(t, otherBoss.recoverRelays(botTestSocket, r.now))
	if a, b := r.notes(r.boss), r.notes(otherBoss); len(a) != 1 || len(b) != 1 || !strings.Contains(a[0], "run it") || !strings.Contains(b[0], "Second project") {
		t.Fatalf("notes %q and %q", a, b)
	}
}
