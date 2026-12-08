package cmd

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

func TestAgentPromptHandOnHelp(t *testing.T) {
	help := newAgentPromptCmd().Long
	for _, want := range []string{
		"Close its open card with dev todo done only after\nthe send reaches the boss. A refused send leaves it open.",
		"Work requested from the /manager web page's message box always gets a hand-on card. --go and --command are refused for it.",
	} {
		if !strings.Contains(help, want) {
			t.Errorf("prompt help missing %q", want)
		}
	}
}

func TestScreenshotFlag(t *testing.T) {
	for _, cmd := range []*cobra.Command{newAgentPromptCmd(), newAgentMessageCmd(), newAgentReplyCmd()} {
		if cmd.Flags().Lookup("screenshot") == nil {
			t.Errorf("%s is missing --screenshot", cmd.Name())
		}
	}
	for _, tt := range []struct{ kind, goWords, command, approval, want string }{
		{inbox.KindQuestion, "", "", "", "--screenshot goes with --kind work"},
		{inbox.KindWork, "go", "", "", "--screenshot cannot be combined"},
		{inbox.KindWork, "", "go", "", "--screenshot cannot be combined"},
		{inbox.KindWork, "", "", "id", "--screenshot cannot be combined"},
	} {
		if _, err := gateHandOnWithApproval(nil, tt.kind, tt.goWords, tt.command, tt.approval, "boss-dev", "", true); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("screenshot flag combination %+v returned %v", tt, err)
		}
	}
}

// --kind work passes only on a pick of "Hand it on" for one question naming the boss and the brief's first line.
func TestHandOnPick(t *testing.T) {
	pick := func(q, a string) *inbox.Prompt { return &inbox.Prompt{Pick: true, Question: q, Answer: a} }
	brief := "Cache the CI builds.\ncontract first"
	asked := "Hand on to boss-dev? Sound: faster CI.\n\nCache  the CI builds."
	for _, tt := range []struct {
		name string
		pick *inbox.Prompt
		want string
	}{
		{"its pick", pick(asked, "Hand it on"), ""},
		{"its pick, recommended", pick(asked, "Hand it on (Recommended)"), ""},
		{"Drop it, recommended", pick(asked, "Drop it (Recommended)"), `picked "Drop it": not handed on`},
		{"typed message", &inbox.Prompt{Text: "hand it on"}, "a typed message, not a pick"},
		{"several questions", pick("", ""), "wasn't one question: a hand-on question stays alone in its dialog"},
		{"beside an item's question", &inbox.Prompt{Pick: true, HandOnMixed: true, Asks: []inbox.Asked{{Question: asked, Answer: "Hand it on"}, {Question: "dev #7: Merge #148?", Answer: "Merge"}}},
			"a hand-on question stays alone in its dialog"},
		{"Drop it", pick(asked, "Drop it"), `picked "Drop it": not handed on`},
		{"correction under Other", pick(asked, "only the release builds"), `answered "only the release builds"`},
		{"the label typed under Other", &inbox.Prompt{Pick: true, Question: asked, Answer: "hand it on", Typed: true}, "typed \"hand it on\" under Other"},
		{"boss named only in the assessment", pick("Hand on to boss-api?\nSound, unlike boss-dev.\n\nCache the CI builds.", "Hand it on"), "not boss-dev"},
		{"brief inside a longer line", pick("Hand on to boss-dev?\n\nDo not cache the CI builds.", "Hand it on"), "the user's pick was for"},
		{"another brief", pick("Hand on to boss-dev?\n\nRename the repo.", "Hand it on"), "the user's pick was for"},
		{"another boss", pick("Hand on to boss-api?\n\nCache the CI builds.", "Hand it on"), "not boss-dev"},
		{"a second boss after the first", pick("Hand on to boss-api? This overlaps with boss-dev.\n\nCache the CI builds.", "Hand it on"), "not boss-dev"},
		{"a boss whose name holds this one", pick("Hand on to boss-devops?\n\nCache the CI builds.", "Hand it on"), "not boss-dev"},
		{"an item's pick", pick("dev #7: Merge #148?", "Merge"), "answered \"Merge\""},
	} {
		err := handOnPick(tt.pick, "boss-dev", brief)
		if tt.want == "" && err != nil || tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)) {
			t.Errorf("%s: %v, want %q", tt.name, err, tt.want)
		}
	}
	if err := handOnPick(pick(asked, "Hand it on"), "boss-dev", "\n  \n"); err == nil || !strings.Contains(err.Error(), "brief is empty") {
		t.Errorf("empty brief: %v", err)
	}
}

// --go and --command: only with --kind work, never both, a command only in a brief carrying its words; refused before tmux.
func TestGateHandOnFlags(t *testing.T) {
	for _, tt := range []struct{ kind, words, command, want string }{
		{"question", "", "zrób PR", "--command goes with --kind work"},
		{"", "", "zrób PR", "--command goes with --kind work"},
		{"question", "Tak", "", "--go goes with --kind work"},
		{"work", "Tak", "zrób PR", "--go or --command, not both"},
		{"work", "", "zrób PR z cache", `--command: the brief doesn't carry the user's words word for word: ` + inbox.PutUpCard},
	} {
		if _, err := gateHandOn(nil, tt.kind, tt.words, tt.command, "boss-dev", "Zrób PR"); err == nil || err.Error() != tt.want {
			t.Errorf("%+v: %v, want %q", tt, err, tt.want)
		}
	}
}

// dev's block on a hand-on of work names the boss's open asks and items in progress, "none" for an empty row, at
// most listStateMax each before "+N more".
func TestListState(t *testing.T) {
	now := time.Date(2026, 11, 30, 10, 42, 0, 0, time.Local)
	ask := func(id int, text string) todo.Shown {
		return todo.Shown{ID: id, Text: text, Options: []string{"Yes", "No"}}
	}
	working := func(id int, text, on string) todo.Shown {
		return todo.Shown{ID: id, Text: text, On: on, Session: &todo.Session{ID: on, Name: on}, Status: todo.StatusWorking, Placement: todo.Placement{Column: sidebar.ColumnProgress}}
	}
	if got, want := listState("boss-a", todo.List{}, now), "--- dev: boss-a's list at 10:42:\nOpen asks: none\nIn progress: none"; got != want {
		t.Errorf("empty list:\n%s\nwant\n%s", got, want)
	}
	quiet := ask(9, "test ask")
	quiet.Quiet = true
	done := working(8, "shipped", "w8")
	done.Done = true
	l := todo.List{Items: []todo.Shown{ask(1, "Pick the cache?"), working(2, "Fix CI", "fix-ci"), quiet, done, {ID: 7, Text: "later"}}}
	want := "--- dev: boss-a's list at 10:42:\nOpen asks: #1 Pick the cache?\nIn progress: #2 Fix CI (on fix-ci)"
	if got := listState("boss-a", l, now); got != want {
		t.Errorf("asks and progress:\n%s\nwant\n%s", got, want)
	}
	l = todo.List{Items: []todo.Shown{ask(1, strings.Repeat("x", 80)), ask(2, "b"), ask(3, "c"), ask(4, "d"), ask(5, "e")}}
	got := listState("boss-a", l, now)
	if !strings.Contains(got, "#1 "+strings.Repeat("x", 59)+"…; #2 b; #3 c; +2 more: dev todo --boss boss-a\n") {
		t.Errorf("long list not cut to %d with +N more:\n%s", listStateMax, got)
	}
	// The boss's own item names no one; a worker's ask is no ask of the user's; text stays on one line
	own := todo.Shown{ID: 3, Text: "Review #12\nthen\x08merge", On: todo.Boss, Status: todo.StatusWorking, Placement: todo.Placement{Column: sidebar.ColumnProgress}}
	workerAsk := working(4, "Which DB?", "w4")
	workerAsk.Options = []string{"A", "B"}
	want = "--- dev: boss-a's list at 10:42:\nOpen asks: none\nIn progress: #3 Review #12 then merge; #4 Which DB? (on w4)"
	if got := listState("boss-a", todo.List{Items: []todo.Shown{own, workerAsk}}, now); got != want {
		t.Errorf("own item and a worker's ask:\n%s\nwant\n%s", got, want)
	}
	// An item on a worker with no status: the workers weren't read, which the block says
	unread := working(5, "Fix CI", "fix-ci")
	unread.Status, unread.Column = "", sidebar.ColumnWaiting
	if got := listState("boss-a", todo.List{Items: []todo.Shown{unread}}, now); !strings.HasSuffix(got, "\nIn progress: none\nWorkers not read: items on them may be missing from In progress") {
		t.Errorf("workers not read, not said:\n%s", got)
	}
}

// Only a claimed pick, go or command gets the block: other kinds and other panes send text as it is.
func TestListBlockOnlyForWork(t *testing.T) {
	for _, g := range []*handOn{nil, {h: inbox.Handoff{Kind: inbox.KindQuestion, Boss: "boss-a"}}} {
		if block, err := g.listBlock(io.Discard, time.Now()); block != "" || err != nil {
			t.Errorf("listBlock(%v) = %q, %v: want none", g, block, err)
		}
	}
}

// reserved is a question to boss-a about to be sent.
func reserved(t *testing.T, store inbox.Handoffs, messages inbox.Messages, text string, now time.Time) *handOn {
	t.Helper()
	g := &handOn{store: store, messages: messages, h: inbox.Handoff{Kind: inbox.KindQuestion, Boss: "boss-a", Line: text, Sum: inbox.TextSum(text)}}
	if err := g.reserve(text, now); err != nil {
		t.Fatal(err)
	}
	return g
}

// The refusal of a resend says whether the first is on its way, was cut off or is there, then naming the boss's reply.
func TestResentStates(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	const socket, text = "/tmp/tmux-501/default", "Is #150 merged?"
	store, err := inbox.OpenHandoffs(socket)
	if err != nil {
		t.Fatal(err)
	}
	messages, err := inbox.OpenMessages(socket)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(10_000, 0)
	g := reserved(t, store, messages, text, now)
	refused := func(what string, at time.Time, want string) {
		t.Helper()
		again := &handOn{store: store, messages: messages, h: inbox.Handoff{Kind: inbox.KindQuestion, Boss: "boss-a", Sum: inbox.TextSum(text)}}
		if err := again.reserve(text, at); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", what, err, want)
		}
	}
	refused("on its way", now.Add(30*time.Second), "is being sent to boss-a now")
	refused("cut off", now.Add(2*time.Minute), "was cut off, so it may be there or not")
	if err := g.done(true, now); err != nil {
		t.Fatal(err)
	}
	refused("there", now.Add(2*time.Minute), "it reached its pane or inbox")
	if _, err := messages.Post(inbox.Manager, "boss-a", text, false, now); err != nil {
		t.Fatal(err)
	}
	if _, err := messages.Reply("boss-a", "m1", "Yes, at 9:40", true, now.Add(time.Minute), nil); err != nil {
		t.Fatal(err)
	}
	refused("replied", now.Add(2*time.Minute), `boss-a replied in m2 (dev agent messages): "Yes, at 9:40"`)
}

// A reserved send keeps its record once its text reached the pane, errors after it saying a resend is refused; one
// that never went drops it.
func TestReservedSend(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	store, err := inbox.OpenHandoffs("/tmp/tmux-501/default")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(10_000, 0)
	send := func() *handOn {
		t.Helper()
		g := &handOn{store: store, h: inbox.Handoff{Kind: inbox.KindQuestion, Boss: "boss-a", Line: "Is #150 merged?", Sum: inbox.TextSum("Is #150 merged?")}}
		if err := g.reserve("Is #150 merged?", now); err != nil {
			t.Fatal(err)
		}
		return g
	}
	g := send()
	if err := g.done(true, now); err != nil {
		t.Fatal(err)
	}
	if err := (&handOn{store: store, h: g.h}).reserve("Is #150 merged?", now); err == nil || !strings.Contains(err.Error(), "the same text went to boss-a 0m ago") {
		t.Errorf("resend after a send that reached the pane: %v", err)
	}
	// An error after the prompt was submitted is still a send
	late, failed := reserved(t, store, inbox.Messages{}, "Did CI pass?", now), errors.New("state not read")
	if err := errors.Join(late.reached(failed), late.done(!control.NotSent(failed), now)); !errors.Is(err, failed) {
		t.Errorf("error after the submit: %v", err)
	}
	if err := (&handOn{store: store, h: late.h}).reserve("Did CI pass?", now); err == nil || !strings.Contains(err.Error(), "the same text went to boss-a 0m ago") {
		t.Errorf("resend after an error past the submit: %v", err)
	}
	if err := g.reached(errors.New("Enter not pressed")); !strings.Contains(err.Error(), "a resend within "+inbox.Span(inbox.ResendWindow)+" is refused: read the pane with dev agent read boss-a") {
		t.Errorf("reached = %v", err)
	}
	if err := (&handOn{h: g.h, approvalID: "a1"}).reached(failed); !strings.Contains(err.Error(), "the brief reached boss-a's pane") {
		t.Errorf("reached on an approval = %v", err)
	}
	if err := store.Drop(g.h); err != nil {
		t.Fatal(err)
	}
	g = send()
	if err := g.done(false, now); err != nil {
		t.Fatal(err)
	}
	send()
}

func TestGateHandOnWithApprovalAndAppUserSend(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(tmp, "state"))
	t.Setenv("TMUX_PANE", "%1")
	sock := filepath.Join(tmp, "tmux.sock")
	transcript := filepath.Join(tmp, "mgr.jsonl")
	const appCmd = "run boss-dev on it"
	line := `{"type":"user","uuid":"u1","promptSource":"typed","origin":{"kind":"human"},"message":{"content":"` + appCmd + `"}}` + "\n"
	if err := os.WriteFile(transcript, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}

	c := tmux.NewFake(func(args []string) (string, error) {
		switch args[0] {
		case "display-message":
			fmtStr := ""
			if len(args) > 0 {
				fmtStr = args[len(args)-1]
			}
			switch {
			case strings.Contains(fmtStr, "@agent_transcript"):
				return transcript + "\x1fs1", nil
			case strings.Contains(fmtStr, "session_id"):
				return tmux.FormatRow("$1", "1700000000", "manager", "1", "", sock), nil
			default:
				return sock, nil
			}
		case "list-panes":
			set := map[string]string{
				"#{pane_id}":              "%1",
				"#{session_name}":         "manager",
				"#{session_id}":           "$1",
				"#{window_index}":         "1",
				"#{pane_current_command}": "claude",
				"#{@agent_cmd}":           "claude",
				"#{@agent_state}":         "idle",
				"#{@dev_herd}":            "1",
			}
			var row []string
			for _, f := range strings.Split(args[len(args)-1], tmux.Sep) {
				row = append(row, set[f])
			}
			return tmux.FormatRow(row[:len(row)-1]...), nil
		}
		return "", nil
	})

	store, err := inbox.OpenHandoffs(sock)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	brief := "Ship feature X\nThen verify"
	appr, err := store.IssueApproval("boss-dev", brief, 7, 1, todo.ViaPage, now)
	if err != nil {
		t.Fatal(err)
	}

	// Flag combinations rejected cleanly.
	if _, err := gateHandOnWithApproval(c, inbox.KindQuestion, "", "", appr.ID, "boss-dev", brief, false); err == nil || !strings.Contains(err.Error(), "--approval goes with --kind work") {
		t.Fatalf("wrong kind err = %v", err)
	}
	if _, err := gateHandOnWithApproval(c, inbox.KindWork, "yes", "", appr.ID, "boss-dev", brief, false); err == nil || !strings.Contains(err.Error(), "--approval cannot be combined") {
		t.Fatalf("combined flags err = %v", err)
	}

	// Mismatched brief or boss fails and does not spend approval.
	if _, err := gateHandOnWithApproval(c, inbox.KindWork, "", "", appr.ID, "boss-dev", brief+" edited", false); err == nil {
		t.Fatal("mismatched brief should fail")
	}
	if _, err := gateHandOnWithApproval(c, inbox.KindWork, "", "", appr.ID, "boss-api", brief, false); err == nil {
		t.Fatal("mismatched boss should fail")
	}

	// Matching approval succeeds once and refuses replay.
	g, err := gateHandOnWithApproval(c, inbox.KindWork, "", "", appr.ID, "boss-dev", brief, false)
	if err != nil {
		t.Fatalf("gateHandOnWithApproval valid: %v", err)
	}
	if g == nil || g.approvalID != appr.ID {
		t.Fatalf("unexpected handOn = %+v", g)
	}
	if _, err := gateHandOnWithApproval(c, inbox.KindWork, "", "", appr.ID, "boss-dev", brief, false); err == nil {
		t.Fatal("approval replay should be refused")
	}

	// Prompt originating from /manager web composer cannot bypass hand-on approval via --go or --command.
	if _, _, err := inbox.BeginUserSend(sock, "web-1", "s1", appCmd, todo.ViaPage, now); err != nil {
		t.Fatal(err)
	}
	if _, err := gateHandOnWithApproval(c, inbox.KindWork, appCmd, "", "", "boss-dev", "Please "+appCmd, false); err == nil || !strings.Contains(err.Error(), "/manager web composer") {
		t.Fatalf("--go from app send err = %v, want web composer refusal", err)
	}
	if _, err := gateHandOnWithApproval(c, inbox.KindWork, "", appCmd, "", "boss-dev", "Please "+appCmd, false); err == nil || !strings.Contains(err.Error(), "/manager web composer") {
		t.Fatalf("--command from app send err = %v, want web composer refusal", err)
	}
}

func TestGateHandOnAgyManagerRefusesTranscriptFlagsAllowsApproval(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", dir)
	t.Setenv("TMUX_PANE", "%1")
	sock := filepath.Join(dir, "tmux-sock")
	c := tmux.NewFake(func(args []string) (string, error) {
		joined := strings.Join(args, " ")
		last := args[len(args)-1]
		switch {
		case args[0] == "display-message" && last == "#{session_name}\t#{@dev_boss_agent}\t#{pane_current_command}":
			return "manager\tagy\tagy\n", nil
		case args[0] == "display-message" && strings.Contains(joined, "@dev_boss_inbox"):
			return tmux.FormatRow("$1", "100", "manager", "1", "", sock), nil
		case args[0] == "display-message" && strings.Contains(joined, "#{socket_path}"):
			return sock + "\n", nil
		case args[0] == "display-message" && strings.Contains(joined, "#{session_id}-#{session_created}"):
			return "$2-200\n", nil
		case args[0] == "list-panes":
			return tmux.FormatRow("manager", "1", "%1", dir, "t", "agy", "idle", "agy", "", "", "", "$1", "", "1", "", "", "", "", "", "", "", "", "", "", "", "", ""), nil
		default:
			return "", nil
		}
	})

	for _, tt := range []struct {
		name, words, command string
		screenshot           bool
		want                 string
	}{
		{"--go refused on agy", "Tak ruszaj", "", false, "--go: unavailable on agy"},
		{"--command refused on agy", "", "start dev", false, "--command: unavailable on agy"},
		{"--screenshot refused on agy", "", "", true, "--screenshot: unavailable on agy"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := gateHandOnWithApproval(c, inbox.KindWork, tt.words, tt.command, "", "boss-dev", "start dev", tt.screenshot); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("got %v, want substring %q", err, tt.want)
			}
		})
	}

	// Non-work kind (question) passes on agy manager.
	if g, err := gateHandOnWithApproval(c, inbox.KindQuestion, "", "", "", "boss-dev", "What is the PR status?", false); err != nil || g == nil {
		t.Fatalf("--kind question on agy manager = %v, %v", g, err)
	}

	// Hand-on card --approval <id> passes on agy manager with exact brief.
	store, err := inbox.OpenHandoffs(sock)
	if err != nil {
		t.Fatal(err)
	}
	brief := "Ship item #763 on agy manager."
	appr, err := store.IssueApproval("boss-dev", brief, 11, 1, todo.ViaPage, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if g, err := gateHandOnWithApproval(c, inbox.KindWork, "", "", appr.ID, "boss-dev", brief, false); err != nil || g == nil || g.approvalID != appr.ID {
		t.Fatalf("--approval on agy manager = %+v, %v", g, err)
	}
}
