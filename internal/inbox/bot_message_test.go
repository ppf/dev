package inbox

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/openbot"
	"github.com/ppf/dev/internal/todo"
)

const botTestSocket = "/tmp/dev-openbot-test"

func botMessageFixture(t *testing.T) (Messages, todo.Store, Boss, time.Time) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	path, err := config.DefaultPath()
	if err != nil {
		t.Fatal(err)
	}
	mustBotTest(t, os.MkdirAll(filepath.Dir(path), 0o700))
	var projects strings.Builder
	projects.WriteString("bot_all = true\n")
	for _, project := range []string{"trial", "other", "off"} {
		fmt.Fprintf(&projects, "[[project]]\nname = %q\npath = %q\n", project, t.TempDir())
		if project == "off" {
			projects.WriteString("bot = false\n")
		}
	}
	mustBotTest(t, os.WriteFile(path, []byte(projects.String()), 0o600))
	m, err := OpenMessages(botTestSocket)
	mustBotTest(t, err)
	s, err := todo.BotStore("trial", botTestSocket)
	mustBotTest(t, err)
	b, err := Open(botTestSocket, "$0-1")
	mustBotTest(t, err)
	return m, s, Boss{Name: s.Boss(), Box: b}, time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)
}

func mustBotTest(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestOpenBotMessagesAndRetries(t *testing.T) {
	m, list, boss, now := botMessageFixture(t)
	reached := 0
	recipient := func() (Boss, error) {
		reached++
		return boss, nil
	}
	send := func(fromBot bool, in BotMessageInput, id, thread string, seq uint64) BotMessageReceipt {
		t.Helper()
		r, committed, err := m.SendBot(list, fromBot, in, now, recipient)
		mustBotTest(t, err)
		delivery := "journaled"
		if fromBot {
			delivery = "queued"
		}
		if committed == nil || !*committed || r != (BotMessageReceipt{id, thread, seq, delivery}) {
			t.Fatalf("receipt %+v, committed %v", r, committed)
		}
		return r
	}
	quote := "Please draft the note.\nKeep this line.\n"
	botPost := BotMessageInput{RequestID: "shared", Quote: quote}
	bossReply := BotMessageInput{RequestID: "shared", ReplyTo: "m1", Text: "Start ask is on the board"}
	bossPost := BotMessageInput{RequestID: "shared", Text: "Which draft?"}
	botReply := BotMessageInput{RequestID: "shared", ReplyTo: "m3", Text: "The weekly one"}
	send(true, botPost, "m1", "m1", 1)
	_, err := list.Add(todo.Item{Text: "Start?", Options: []string{"Start", "Decline"}}, now)
	mustBotTest(t, err)
	send(false, bossReply, "m2", "m1", 3)
	send(false, bossPost, "m3", "m3", 4)
	send(true, botReply, "m4", "m3", 5)
	for _, tc := range []struct {
		bot        bool
		input      BotMessageInput
		id, thread string
		seq        uint64
	}{
		{true, botPost, "m1", "m1", 1},
		{false, bossReply, "m2", "m1", 3},
		{false, bossPost, "m3", "m3", 4},
		{true, botReply, "m4", "m3", 5},
	} {
		send(tc.bot, tc.input, tc.id, tc.thread, tc.seq)
		tc.input.Text, tc.input.Quote = "Changed input", ""
		if _, _, err := m.SendBot(list, tc.bot, tc.input, now, recipient); !strings.Contains(fmt.Sprint(err), "already used with different input") {
			t.Fatalf("changed input: %v", err)
		}
	}
	closed := BotMessageInput{RequestID: "closed", ReplyTo: "m1", Text: "Another reply"}
	if _, _, err := m.SendBot(list, true, closed, now, recipient); !strings.Contains(fmt.Sprint(err), "was closed by a reply") {
		t.Fatalf("reply after close: %v", err)
	}
	if reached != 2 {
		t.Fatalf("replay rechecked the live boss %d times", reached-2)
	}
	for _, in := range []BotMessageInput{
		{RequestID: "shared", Text: bossPost.Text, FYI: true},
		{RequestID: "shared", Text: bossReply.Text, ReplyTo: "m1", More: true},
		{RequestID: "shared", Text: bossReply.Text, ReplyTo: "m2"},
	} {
		if _, _, err := m.SendBot(list, false, in, now, recipient); err == nil || !strings.Contains(err.Error(), "different input") {
			t.Fatalf("changed flags or reply target: %+v, %v", in, err)
		}
	}
	wrongSocket, err := todo.BotStore("trial", "/tmp/a-different-server")
	mustBotTest(t, err)
	if _, _, err := m.SendBot(wrongSocket, true, botPost, now, recipient); !errors.Is(err, openbot.ErrSource) {
		t.Fatalf("wrong server replay: %v", err)
	}
	b, err := boss.Box.Take()
	mustBotTest(t, err)
	if len(b.Notes) != 2 || !strings.Contains(b.String(), `message m1 from bot:openbot-manager: proposed work for approval; user quote: "Please draft the note.\nKeep this line.\n"`) ||
		!strings.Contains(b.String(), "even for easy work") || !strings.Contains(b.String(), "message m4 from bot:openbot-manager (thread m3, reply to m3, done:") {
		t.Fatalf("unexpected inbox: %s", b.String())
	}
	page, err := list.BotRead(0, 100, now)
	mustBotTest(t, err)
	if page.Tail != 5 || len(page.Events) != 5 || page.Events[1].Type != "ask" || page.Events[1].Item != 1 {
		t.Fatalf("unexpected journal: %+v", page)
	}
	for i, want := range map[int]struct{ actor, via, to, quote string }{
		0: {OpenBotPeer, "bot", boss.Name, quote},
		2: {"boss:" + boss.Name, "cli", OpenBotPeer, ""},
		3: {"boss:" + boss.Name, "cli", OpenBotPeer, ""},
		4: {OpenBotPeer, "bot", boss.Name, ""},
	} {
		row := page.Events[i]
		var data openbot.MessageData
		mustBotTest(t, json.Unmarshal(row.Data, &data))
		if wantReply := map[int]string{2: "m1", 4: "m3"}[i]; data.ReplyTo != wantReply || data.Done != (wantReply != "") {
			t.Fatalf("reply fields in row %d: %+v", i, data)
		}
		wire, err := json.Marshal(row)
		mustBotTest(t, err)
		if row.Type != "message" || row.Actor != want.actor || row.Via != want.via || row.Project != "trial" ||
			data.To != want.to || data.RequestID != "shared" || data.UserQuote != want.quote || strings.Contains(string(wire), `"item":`) {
			t.Fatalf("row %d: %s", i, wire)
		}
	}
}

func TestOpenBotConcurrentMessagesReuseReceipt(t *testing.T) {
	m, list, _, now := botMessageFixture(t)
	in := BotMessageInput{RequestID: "shared", Text: "One message"}
	type result struct {
		receipt BotMessageReceipt
		err     error
	}
	start := make(chan struct{})
	results := make(chan result, 2)
	for range cap(results) {
		go func() {
			<-start
			r, _, err := m.SendBot(list, false, in, now, nil)
			results <- result{r, err}
		}()
	}
	close(start)
	for range cap(results) {
		got := <-results
		mustBotTest(t, got.err)
		if got.receipt != (BotMessageReceipt{"m1", "m1", 1, "journaled"}) {
			t.Fatalf("concurrent send: %+v", got.receipt)
		}
	}
	page, err := list.BotRead(0, 100, now)
	mustBotTest(t, err)
	if page.Tail != 1 {
		t.Fatalf("concurrent sends wrote %d rows", page.Tail)
	}
}

func TestOpenBotBatchScopesMessageHints(t *testing.T) {
	bot := Msg{ID: "m1", From: OpenBotPeer, Text: "OpenBot note"}.note()
	peer := Msg{ID: "m2", From: "boss-other", Text: "Ordinary note"}.note()
	onlyBot := (Batch{Notes: []Note{bot}}).String()
	if strings.Contains(onlyBot, messageHint) || !strings.Contains(onlyBot, "--json --request-id") {
		t.Fatalf("bot-only hint: %s", onlyBot)
	}
	mixed := (Batch{Notes: []Note{bot, peer}}).String()
	if !strings.Contains(mixed, messageHint) || !strings.Contains(mixed, "follow the OpenBot rule and replies require --json --request-id") {
		t.Fatalf("mixed hint: %s", mixed)
	}
}

func TestOpenBotRejectsLegacyThreadWritesAndClosedRecipient(t *testing.T) {
	m, list, boss, now := botMessageFixture(t)
	in := BotMessageInput{RequestID: "once", Text: "Check the draft"}
	mustSend := func() (Boss, error) { return boss, nil }
	first, _, err := m.SendBot(list, true, in, now, mustSend)
	mustBotTest(t, err)
	if _, err := m.Reply(boss.Name, first.ID, "Done", true, now, nil); !errors.Is(err, ErrBotMessageFlags) {
		t.Fatalf("legacy reply: %v", err)
	}
	if _, err := m.Post(boss.Name, OpenBotPeer, "Done", false, now); !errors.Is(err, ErrBotMessageFlags) {
		t.Fatalf("legacy message: %v", err)
	}
	in.RequestID = "closed"
	r, committed, err := m.SendBot(list, true, in, now, func() (Boss, error) { return Boss{}, ErrNoRecipient })
	if !errors.Is(err, ErrNoRecipient) || r.ID != "" || committed == nil || *committed {
		t.Fatalf("closed boss: %+v, %v, %v", r, committed, err)
	}
	f, err := m.read()
	mustBotTest(t, err)
	if len(f.Messages) != 1 {
		t.Fatalf("refusals changed the store: %+v", f.Messages)
	}
}

func TestOpenBotFullInboxKeepsAcceptedNotes(t *testing.T) {
	m, list, boss, now := botMessageFixture(t)
	recipient := func() (Boss, error) { return boss, nil }
	for i := range maxNotes {
		_, _, err := m.SendBot(list, true, BotMessageInput{RequestID: fmt.Sprint(i), Text: "Note", FYI: i%2 == 0}, now, recipient)
		mustBotTest(t, err)
	}
	_, err := boss.Box.Add(Note{Worker: "worker", Kind: Finished, Text: "Done", Key: "done"}, now)
	mustBotTest(t, err)
	in := BotMessageInput{RequestID: "extra", Text: "Later"}
	first, committed, err := m.SendBot(list, true, in, now, recipient)
	if err == nil || !strings.Contains(err.Error(), "inbox is full") || committed == nil || !*committed {
		t.Fatalf("full inbox: %+v, %v, %v", first, committed, err)
	}
	batch, err := boss.Box.Take()
	mustBotTest(t, err)
	if len(batch.Notes) != maxNotes || !slices.ContainsFunc(batch.Notes, func(n Note) bool { return n.Key == "m1" }) {
		t.Fatalf("inbox lost a bot note: %+v", batch.Notes)
	}
	for i := range 2 {
		r, _, err := m.SendBot(list, true, in, now, recipient)
		mustBotTest(t, err)
		if r.ID != first.ID || r.Delivery != "queued" {
			t.Fatalf("retry after drain: %+v", r)
		}
		batch, err = boss.Box.Take()
		mustBotTest(t, err)
		if len(batch.Notes) != 1-i {
			t.Fatalf("retry %d: %+v", i, batch.Notes)
		}
	}
}

func TestOpenBotBossMessageWriteAndAppendFailures(t *testing.T) {
	m, list, _, now := botMessageFixture(t)
	in := BotMessageInput{RequestID: "once", Text: "For info", FYI: true}
	temp := m.path + ".tmp"
	mustBotTest(t, os.MkdirAll(temp, 0o700))
	r, committed, err := m.SendBot(list, false, in, now, nil)
	if err == nil || r.ID != "" || committed == nil || *committed {
		t.Fatalf("store write: %+v, %v, %v", r, committed, err)
	}
	mustBotTest(t, os.Remove(temp))
	m.botAppend = func(*openbot.Journal, *openbot.Outbox) error { return errors.New("append failed") }
	r, committed, err = m.SendBot(list, false, in, now, nil)
	mustBotTest(t, err)
	if r != (BotMessageReceipt{ID: "m1", Thread: "m1", Delivery: "pending"}) || committed == nil || !*committed {
		t.Fatalf("append failure: %+v, %v", r, committed)
	}
	page, err := list.BotRead(0, 100, now)
	mustBotTest(t, err)
	if page.Tail != 1 || !strings.Contains(string(page.Events[0].Data), `"fyi":true`) {
		t.Fatalf("FYI journal: %+v", page)
	}
	again, _, err := m.SendBot(list, false, in, now, nil)
	mustBotTest(t, err)
	if again != r {
		t.Fatalf("replay after append failure: %+v, want %+v", again, r)
	}
}

func TestOpenBotRecoversLegacyMessageStore(t *testing.T) {
	for _, want := range []string{"queued", "unknown"} {
		t.Run(want, func(t *testing.T) {
			m, list, boss, now := botMessageFixture(t)
			recipient := func() (Boss, error) { return boss, nil }
			in := BotMessageInput{RequestID: "once", Text: "Check the draft"}
			if want == "unknown" {
				mustBotTest(t, os.MkdirAll(boss.Box.path+".tmp", 0o700))
			}
			first, committed, err := m.SendBot(list, true, in, now, recipient)
			if committed == nil || !*committed || (err != nil) != (want == "unknown") {
				t.Fatalf("first send: %+v, %v, %v", first, committed, err)
			}
			f, err := m.read()
			mustBotTest(t, err)
			mustBotTest(t, writeJSON(m.path, map[string]any{"next": f.Next, "messages": f.Messages}))
			page, err := list.BotRead(0, 100, now)
			mustBotTest(t, err)
			if page.Tail != 1 {
				t.Fatalf("recovered journal: %+v", page)
			}
			if want == "unknown" {
				mustBotTest(t, os.Remove(boss.Box.path+".tmp"))
			}
			r, _, err := m.SendBot(list, true, in, now, recipient)
			mustBotTest(t, err)
			if r != (BotMessageReceipt{"m1", "m1", 1, want}) {
				t.Fatalf("rebuilt receipt: %+v", r)
			}
			in.Text = "Changed input"
			if _, _, err := m.SendBot(list, true, in, now, recipient); !errors.As(err, new(BotMessageRefused)) {
				t.Fatalf("changed retry: %v", err)
			}
			f, err = m.read()
			mustBotTest(t, err)
			if len(f.Messages) != 1 {
				t.Fatalf("legacy rewrite duplicated messages: %+v", f.Messages)
			}
		})
	}
}

func TestOpenBotTornMessageAfterLegacyStoreWrite(t *testing.T) {
	m, list, _, now := botMessageFixture(t)
	_, err := list.Add(todo.Item{Text: "First?", Options: []string{"Yes", "No"}}, now)
	mustBotTest(t, err)
	// The list acknowledges its own row only, as if dev died in the next append.
	_, err = list.BotRead(0, 100, now)
	mustBotTest(t, err)
	_, _, err = m.SendBot(list, false, BotMessageInput{RequestID: "torn", Text: "Cut in the middle"}, now, nil)
	mustBotTest(t, err)
	stateDir, err := config.StateDir()
	mustBotTest(t, err)
	journal := filepath.Join(stateDir, "openbot", "trial", "events.jsonl")
	data, err := os.ReadFile(journal)
	mustBotTest(t, err)
	mustBotTest(t, os.WriteFile(journal, data[:len(data)-10], 0o600))
	f, err := m.read()
	mustBotTest(t, err)
	mustBotTest(t, writeJSON(m.path, map[string]any{"next": f.Next, "messages": f.Messages}))
	page, err := list.BotRead(0, 100, now)
	mustBotTest(t, err)
	if page.Tail != 1 || page.Events[0].Type != "ask" {
		t.Fatalf("recovered journal: %+v", page)
	}
	_, _, err = m.SendBot(list, false, BotMessageInput{RequestID: "next", Text: "After the repair"}, now, nil)
	mustBotTest(t, err)
	page, err = list.BotRead(0, 100, now)
	mustBotTest(t, err)
	if page.Tail != 2 || !strings.Contains(string(page.Events[1].Data), "After the repair") {
		t.Fatalf("journal after the repair: %+v", page)
	}
}

// Only the message whose row is torn lets the repair cut it: a message store without an outbox alone doesn't.
func TestOpenBotTornRowNeedsItsLostMessage(t *testing.T) {
	for _, tt := range []struct {
		name             string
		send, tear, drop bool
		tail             string
		outage, repaired bool
	}{
		{name: "never a message", tail: `{"seq":2`},
		{name: "only one sent since the damage", tail: `{"seq":2`, outage: true},
		{name: "every message has its row", send: true, drop: true, tail: `{"seq":3`},
		{name: "other bytes", send: true, tear: true, drop: true, tail: `{"seq":2,"at":"1999`},
		{name: "the lost message's row", send: true, tear: true, drop: true, repaired: true},
		{name: "the lost message's row, one sent since", send: true, tear: true, drop: true, outage: true, repaired: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m, list, _, now := botMessageFixture(t)
			_, err := list.Add(todo.Item{Text: "First?", Options: []string{"Yes", "No"}}, now)
			mustBotTest(t, err)
			_, err = list.BotRead(0, 100, now)
			mustBotTest(t, err)
			state, err := config.StateDir()
			mustBotTest(t, err)
			journal := filepath.Join(state, "openbot", "trial", "events.jsonl")
			asked, err := os.ReadFile(journal)
			mustBotTest(t, err)
			if tt.send {
				_, _, err = m.SendBot(list, false, BotMessageInput{RequestID: "lost", Text: "Lost"}, now, nil)
				mustBotTest(t, err)
			}
			data, err := os.ReadFile(journal)
			mustBotTest(t, err)
			switch {
			case tt.tear && tt.tail == "":
				data = data[:len(data)-10]
			case tt.tear:
				data = asked
			}
			data = append(data, tt.tail...)
			if tt.drop {
				f, err := m.read()
				mustBotTest(t, err)
				mustBotTest(t, writeJSON(m.path, map[string]any{"next": f.Next, "messages": f.Messages}))
			}
			if tt.outage {
				mustBotTest(t, os.WriteFile(journal, []byte("corrupt\n"), 0o600))
				r, _, err := m.SendBot(list, false, BotMessageInput{RequestID: "since", Text: "Sent since"}, now, nil)
				if err != nil || r.Delivery != "pending" {
					t.Fatalf("a message during the outage: %+v, %v", r, err)
				}
			}
			mustBotTest(t, os.WriteFile(journal, data, 0o600))
			page, err := list.BotRead(0, 100, now)
			if !tt.repaired {
				left, readErr := os.ReadFile(journal)
				if err == nil || readErr != nil || string(left) != string(data) {
					t.Fatalf("want an error and the journal as it was, got %v, %v:\n%s", err, readErr, left)
				}
				return
			}
			mustBotTest(t, err)
			want := uint64(1)
			if tt.outage {
				want = 2
			}
			if page.Tail != want || tt.outage && !strings.Contains(string(page.Events[1].Data), "Sent since") {
				t.Fatalf("recovered journal: %+v", page)
			}
		})
	}
}

func TestOpenBotRecoveryAfterBossRestart(t *testing.T) {
	m, list, old, now := botMessageFixture(t)
	obstruction := old.Box.path + ".tmp"
	mustBotTest(t, os.MkdirAll(obstruction, 0o700))
	in := BotMessageInput{RequestID: "restart", Text: "Deliver once after restart"}
	receipt, committed, err := m.SendBot(list, true, in, now, func() (Boss, error) { return old, nil })
	if err == nil || receipt.ID != "m1" || committed == nil || !*committed {
		t.Fatalf("first send: %+v, committed %v, %v", receipt, committed, err)
	}
	page, err := list.BotRead(0, 100, now)
	mustBotTest(t, err)
	if page.Tail != 1 {
		t.Fatalf("undelivered message missing from journal: %+v", page)
	}
	mustBotTest(t, os.Remove(obstruction))
	box, err := Open(botTestSocket, "$0-2")
	mustBotTest(t, err)
	current := func() (Boss, error) { return Boss{Name: old.Name, Box: box}, nil }
	mustBotTest(t, m.RecoverBotDelivery("trial", now, current))
	r, _, err := m.SendBot(list, true, in, now, current)
	mustBotTest(t, err)
	if r != (BotMessageReceipt{"m1", "m1", 1, "queued"}) {
		t.Fatalf("receipt after restart: %+v", r)
	}
	oldBatch, err := old.Box.Take()
	mustBotTest(t, err)
	newBatch, err := box.Take()
	mustBotTest(t, err)
	if len(oldBatch.Notes) != 0 || len(newBatch.Notes) != 1 {
		t.Fatalf("after restart: old inbox %v, new inbox %v", oldBatch.Notes, newBatch.Notes)
	}
}

func TestOpenBotBossMessagesDuringJournalOutage(t *testing.T) {
	m, list, boss, now := botMessageFixture(t)
	recipient := func() (Boss, error) { return boss, nil }
	start := BotMessageInput{RequestID: "start", Text: "Is the draft ready?"}
	first, _, err := m.SendBot(list, false, start, now, nil)
	mustBotTest(t, err)
	if first.Delivery != "journaled" {
		t.Fatalf("initial send: %+v", first)
	}
	stateDir, err := config.StateDir()
	mustBotTest(t, err)
	journal := filepath.Join(stateDir, "openbot", "trial", "events.jsonl")
	original, err := os.ReadFile(journal)
	mustBotTest(t, err)
	mustBotTest(t, os.WriteFile(journal, []byte("corrupt\n"), 0o600))
	queued := []BotMessageInput{
		{RequestID: "updated", Text: "Status update", ReplyTo: first.ID, More: true},
		{RequestID: "next", Text: "Second message"},
	}
	receipts := make([]BotMessageReceipt, len(queued))
	for i, in := range queued {
		r, committed, err := m.SendBot(list, false, in, now, nil)
		mustBotTest(t, err)
		if r.ID != fmt.Sprintf("m%d", i+2) || r.Seq != 0 || r.Delivery != "pending" || committed == nil || !*committed {
			t.Fatalf("outage send: %+v, committed %v", r, committed)
		}
		receipts[i] = r
		if i == 0 {
			_, err := list.Add(todo.Item{Text: "Start?", Options: []string{"Start", "Decline"}}, now)
			mustBotTest(t, err)
		}
	}
	if got, _, err := m.SendBot(list, false, start, now, nil); err != nil || got != first {
		t.Fatalf("replay during outage: %+v, %v", got, err)
	}
	changed := queued[0]
	changed.Text = "Another update"
	if _, _, err := m.SendBot(list, false, changed, now, nil); !errors.As(err, new(BotMessageRefused)) {
		t.Fatalf("request ID conflict during outage: %v", err)
	}
	if _, _, err := m.SendBot(list, true, start, now, recipient); err == nil {
		t.Fatal("an OpenBot send accepted a corrupt journal")
	}
	if _, err := list.BotRead(0, 100, now); err == nil {
		t.Fatal("the corrupt journal must be reported to OpenBot")
	}
	mustBotTest(t, os.WriteFile(journal, original, 0o600))
	page, err := list.BotRead(0, 100, now)
	mustBotTest(t, err)
	if page.Tail != 4 || len(page.Events) != 4 || page.Events[1].Type != "ask" {
		t.Fatalf("recovered journal: %+v", page)
	}
	for i, in := range queued {
		var data openbot.MessageData
		mustBotTest(t, json.Unmarshal(page.Events[i+2].Data, &data))
		if data.ID != receipts[i].ID || data.Text != in.Text || data.RequestID != in.RequestID {
			t.Fatalf("recovered journal row: %+v", data)
		}
		got, _, err := m.SendBot(list, false, in, now, nil)
		mustBotTest(t, err)
		if got != receipts[i] {
			t.Fatalf("replay after recovery: %+v, want %+v", got, receipts[i])
		}
	}
	page, err = list.BotRead(0, 100, now)
	mustBotTest(t, err)
	if page.Tail != 4 {
		t.Fatalf("replay duplicated rows: %+v", page)
	}
}

func TestOpenBotBossMessageBeforeJournalCanOpen(t *testing.T) {
	m, list, _, now := botMessageFixture(t)
	stateDir, err := config.StateDir()
	mustBotTest(t, err)
	lock := filepath.Join(stateDir, "openbot", "trial", "events.lock")
	mustBotTest(t, os.MkdirAll(lock, 0o700))
	in := BotMessageInput{RequestID: "first", Text: "First message"}
	sent, committed, err := m.SendBot(list, false, in, now, nil)
	mustBotTest(t, err)
	if sent != (BotMessageReceipt{ID: "m1", Thread: "m1", Delivery: "pending"}) || committed == nil || !*committed {
		t.Fatalf("first send: %+v, committed %v", sent, committed)
	}
	mustBotTest(t, os.Remove(lock))
	temp := m.path + ".tmp"
	mustBotTest(t, os.Mkdir(temp, 0o700))
	if _, err := list.BotRead(0, 100, now); err == nil {
		t.Fatal("publishing a deferred message must first save its sequence")
	}
	mustBotTest(t, os.Remove(temp))
	page, err := list.BotRead(0, 100, now)
	mustBotTest(t, err)
	if page.Tail != 1 || page.Events[0].Seq != 1 || !strings.Contains(string(page.Events[0].Data), `"id":"m1"`) {
		t.Fatalf("recovered journal: %+v", page)
	}
	replay, _, err := m.SendBot(list, false, in, now, nil)
	mustBotTest(t, err)
	if replay != sent {
		t.Fatalf("replay after enrolment: %+v, want %+v", replay, sent)
	}
}

func TestOpenBotListWritesWhenMessageReservationsAreUnreadable(t *testing.T) {
	m, list, _, now := botMessageFixture(t)
	decide := func(text string) int {
		t.Helper()
		id, err := list.Decide(todo.Item{Text: text, Options: []string{"Yes (Recommended)", "No"}}, "Agreed", now)
		mustBotTest(t, err)
		return id
	}
	first := decide("Already decided?")
	_, _, err := m.SendBot(list, false, BotMessageInput{RequestID: "one", Text: "First message"}, now, nil)
	mustBotTest(t, err)
	snapshot, err := os.ReadFile(m.path)
	mustBotTest(t, err)
	mustBotTest(t, os.WriteFile(m.path, []byte("unreadable message snapshot"), 0o600))
	second := decide("Decided during the outage?")
	for _, d := range []struct {
		id   int
		text string
	}{{first, "Already decided?"}, {second, "Decided during the outage?"}} {
		_, _, err := list.Overrule(d.id, d.text, "No", "", now)
		mustBotTest(t, err)
	}
	mustBotTest(t, os.WriteFile(m.path, snapshot, 0o600))
	page, err := list.BotRead(0, 100, now)
	mustBotTest(t, err)
	if page.Tail != 5 || page.Events[1].Type != "message" || page.Events[2].Type != "settle" {
		t.Fatalf("journal after recovery: %+v", page)
	}
	for i, seq := range []uint64{1, 3} {
		var data struct {
			Decision uint64 `json:"decision_seq"`
		}
		row := page.Events[3+i]
		mustBotTest(t, json.Unmarshal(row.Data, &data))
		if row.Type != "overrule" || data.Decision != seq || row.AskKey != page.Events[seq-1].AskKey {
			t.Fatalf("overrule %d lost its decision: %+v, %+v", i, row, data)
		}
	}
}

func TestOpenBotMessageOutageSurvivesLegacyListWrite(t *testing.T) {
	m, list, _, now := botMessageFixture(t)
	_, err := list.Add(todo.Item{Text: "First?", Options: []string{"Yes", "No"}}, now)
	mustBotTest(t, err)
	stateDir, err := config.StateDir()
	mustBotTest(t, err)
	journal := filepath.Join(stateDir, "openbot", "trial", "events.jsonl")
	good, err := os.ReadFile(journal)
	mustBotTest(t, err)
	mustBotTest(t, os.WriteFile(journal, []byte("corrupt\n"), 0o600))
	_, err = list.Add(todo.Item{Text: "Second?", Options: []string{"Yes", "No"}}, now)
	mustBotTest(t, err)
	in := BotMessageInput{RequestID: "once", Text: "During outage"}
	r, _, err := m.SendBot(list, false, in, now, nil)
	mustBotTest(t, err)
	path := filepath.Join(stateDir, "todo", config.ServerKey(botTestSocket)+"-boss-trial.json")
	blob, err := os.ReadFile(path)
	mustBotTest(t, err)
	var file map[string]json.RawMessage
	mustBotTest(t, json.Unmarshal(blob, &file))
	delete(file, "openbot")
	mustBotTest(t, writeJSON(path, file))
	mustBotTest(t, os.WriteFile(journal, good, 0o600))
	page, err := list.BotRead(0, 100, now)
	mustBotTest(t, err)
	if r.Seq != 0 || !strings.Contains(string(page.Events[len(page.Events)-1].Data), "During outage") {
		t.Fatalf("receipt %+v and recovered events %+v", r, page)
	}
}

func TestOpenBotMessageOutageAfterLegacyStoreWrite(t *testing.T) {
	m, list, _, now := botMessageFixture(t)
	_, err := list.Add(todo.Item{Text: "First?", Options: []string{"Yes", "No"}}, now)
	mustBotTest(t, err)
	_, _, err = m.SendBot(list, false, BotMessageInput{RequestID: "before", Text: "Before outage"}, now, nil)
	mustBotTest(t, err)
	f, err := m.read()
	mustBotTest(t, err)
	mustBotTest(t, writeJSON(m.path, map[string]any{"next": f.Next, "messages": f.Messages}))
	stateDir, err := config.StateDir()
	mustBotTest(t, err)
	journal := filepath.Join(stateDir, "openbot", "trial", "events.jsonl")
	good, err := os.ReadFile(journal)
	mustBotTest(t, err)
	mustBotTest(t, os.WriteFile(journal, []byte("corrupt\n"), 0o600))
	_, _, err = m.SendBot(list, false, BotMessageInput{RequestID: "during", Text: "During outage"}, now, nil)
	mustBotTest(t, err)
	mustBotTest(t, os.WriteFile(journal, good, 0o600))
	page, err := list.BotRead(0, 100, now)
	mustBotTest(t, err)
	if page.Tail != 3 || len(page.Events) != 3 || page.Events[0].Type != "ask" ||
		!strings.Contains(string(page.Events[1].Data), "Before outage") || !strings.Contains(string(page.Events[2].Data), "During outage") {
		t.Fatalf("recovered journal: %+v", page)
	}
}

func TestOpenBotThreadLimitsAndProject(t *testing.T) {
	m, list, boss, now := botMessageFixture(t)
	recipient := func() (Boss, error) { return boss, nil }
	send := func(s todo.Store, fromBot bool, at time.Time, in BotMessageInput, reason string) BotMessageReceipt {
		t.Helper()
		r, _, err := m.SendBot(s, fromBot, in, at, recipient)
		if reason == "" {
			mustBotTest(t, err)
		} else if err == nil || !strings.Contains(err.Error(), reason) {
			t.Fatalf("%+v: %v, want %q", in, err, reason)
		}
		return r
	}
	fyi := send(list, true, now, BotMessageInput{RequestID: "fyi", Text: "For info", FYI: true}, "")
	testReply := BotMessageInput{RequestID: "reply", ReplyTo: fyi.ID, Text: "Reply"}
	send(list, false, now, testReply, "takes no reply")
	post := BotMessageInput{RequestID: "new", Text: "Question?"}
	open := send(list, false, now, post, "")
	other, err := todo.BotStore("other", botTestSocket)
	mustBotTest(t, err)
	send(other, false, now, post, "")
	testReply.ReplyTo = open.ID
	send(other, true, now, testReply, "outside this project's")
	send(other, false, now, testReply, "isn't in thread")
	off, err := todo.BotStore("off", botTestSocket)
	mustBotTest(t, err)
	send(off, false, now, post, "OpenBot is off")
	testReply.More = true
	for i := 1; i < ThreadCap; i++ {
		testReply.RequestID = fmt.Sprint(i)
		send(list, i%2 == 1, now, testReply, "")
	}
	testReply.RequestID = "full"
	send(list, true, now, testReply, "the cap")
	expired := now.Add(keepThreads + time.Second)
	send(list, true, expired, testReply, "no message")
	if r := send(list, false, expired, post, ""); r != open {
		t.Fatalf("expired post replay: %+v, want %+v", r, open)
	}
	page, err := list.BotRead(0, 100, expired)
	mustBotTest(t, err)
	if page.Tail != ThreadCap+1 || !strings.Contains(string(page.Events[0].Data), `"fyi":true`) {
		t.Fatalf("expiry changed replay: %+v", page)
	}
	batch, err := boss.Box.Take()
	mustBotTest(t, err)
	if len(batch.Notes) == 0 || !batch.Notes[0].Quiet {
		t.Fatalf("FYI should be quiet: %+v", batch)
	}
}

func TestOpenBotMessageFaults(t *testing.T) {
	for _, fault := range []string{"store", "append", "ack", "inbox"} {
		t.Run(fault, func(t *testing.T) {
			m, list, boss, now := botMessageFixture(t)
			_, err := list.Add(todo.Item{Text: "Existing list"}, now)
			mustBotTest(t, err)
			stateDir, err := config.StateDir()
			mustBotTest(t, err)
			journal := filepath.Join(stateDir, "openbot", "trial", "events.jsonl")
			storeTemp, inboxTemp := m.path+".tmp", boss.Box.path+".tmp"
			var obstruction string
			var injected = errors.New("interrupted journal append")
			switch fault {
			case "store":
				obstruction = storeTemp
			case "inbox":
				obstruction = inboxTemp
			case "ack":
				m.botAppend = func(_ *openbot.Journal, _ *openbot.Outbox) error {
					mustBotTest(t, os.Mkdir(storeTemp, 0o700))
					obstruction = storeTemp
					return nil
				}
			case "append":
				m.botAppend = func(_ *openbot.Journal, box *openbot.Outbox) error {
					row, err := json.Marshal(box.Pending[0])
					mustBotTest(t, err)
					mustBotTest(t, os.WriteFile(journal, row[:len(row)/2], 0o600))
					return injected
				}
			}
			if obstruction != "" {
				mustBotTest(t, os.MkdirAll(obstruction, 0o700))
			}
			in := BotMessageInput{RequestID: "retry", Text: "One note"}
			recipient := func() (Boss, error) { return boss, nil }
			failed, committed, err := m.SendBot(list, true, in, now, recipient)
			if err == nil || committed == nil || *committed != (fault != "store") || (failed.ID != "") != *committed {
				t.Fatalf("fault: receipt %+v, committed %v, error %v", failed, committed, err)
			}
			page, err := list.BotRead(0, 100, now)
			mustBotTest(t, err)
			if (page.Tail != 0) != *committed {
				t.Fatalf("journal after %s failure: %+v", fault, page)
			}
			if obstruction != "" {
				mustBotTest(t, os.Remove(obstruction))
			}
			if fault == "inbox" {
				// Crash after enqueue, before acknowledging the delivery in the source.
				mustBotTest(t, os.Mkdir(storeTemp, 0o700))
				if err := m.RecoverBotDelivery("trial", now, recipient); err == nil {
					t.Fatal("expected an interrupted queue acknowledgement")
				}
				mustBotTest(t, os.Remove(storeTemp))
			}
			first, err := boss.Box.Take()
			mustBotTest(t, err)
			m.botAppend = nil
			r, committed, err := m.SendBot(list, true, in, now, recipient)
			mustBotTest(t, err)
			if r != (BotMessageReceipt{"m1", "m1", 1, "queued"}) || committed == nil || !*committed {
				t.Fatalf("retry: %+v, committed %v", r, committed)
			}
			page, err = list.BotRead(0, 100, now)
			mustBotTest(t, err)
			file, err := m.read()
			mustBotTest(t, err)
			last, err := boss.Box.Take()
			mustBotTest(t, err)
			if page.Tail != 1 || len(file.Messages) != 1 || len(first.Notes)+len(last.Notes) != 1 {
				t.Fatalf("retry: %d rows, %d messages, %d then %d notes", page.Tail, len(file.Messages), len(first.Notes), len(last.Notes))
			}
			mustBotTest(t, os.Truncate(journal, 0))
			if _, err := list.BotRead(0, 100, now); err == nil || !strings.Contains(err.Error(), "truncated") {
				t.Fatalf("acknowledged journal truncation: %v", err)
			}
		})
	}
}
