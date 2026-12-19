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
	"github.com/ppf/dev/internal/herd"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

func TestAgentPromptHandOnHelp(t *testing.T) {
	help := newAgentPromptCmd().Long
	for _, want := range []string{
		"Close an open card with dev todo done <n> --result 'handed on as #H<n>' only after\nthe send reaches the boss. A refused send leaves it open.",
		"authenticated /manager web page messages",
		"accepted suggestion (suggestion_accepted)",
		"auto-fallback to\nmandatory cards after 3 false starts in the last 20 no-card handoffs or 2 consecutive false starts",
		"The manager judges semantic exclusions",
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

func TestScreenshotBriefOrder(t *testing.T) {
	if strings.Contains(screenshotOrder, "Send nothing.") {
		t.Fatalf("screenshotOrder still contains ambiguous bare 'Send nothing.': %q", screenshotOrder)
	}
	got := screenshotBrief([]string{"/tmp/shot1.png"}, "Thread is about export docs")
	for _, want := range []string{
		"Send nothing to any person",
		"dev todo ask --type draft",
		"project's drafts place",
		"Never send anything to another person",
		"/tmp/shot1.png",
		herd.OwnLines,
		"Thread is about export docs",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("screenshotBrief missing %q:\n%s", want, got)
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
		{"work", "zrób PR z cache", "", `--go: the brief doesn't carry the user's words word for word: ` + inbox.PutUpCard},
	} {
		if _, err := gateHandOn(nil, tt.kind, tt.words, tt.command, "boss-dev", "Zrób PR"); err == nil || err.Error() != tt.want {
			t.Errorf("%+v: %v, want %q", tt, err, tt.want)
		}
	}
	// A brief carrying the words passes the flag checks (outside tmux nothing further is checked here)
	for _, flags := range [][2]string{{"zrób PR", ""}, {"", "zrób PR"}} {
		if _, err := gateHandOn(nil, inbox.KindWork, flags[0], flags[1], "boss-dev", `"Zrób PR"`+"\nManager's lines (not the user's words):\nz cache"); err != nil && strings.Contains(err.Error(), "word for word") {
			t.Errorf("%q: %v", flags, err)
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
			case fmtStr == tmux.Format[managerAgentRow]():
				return tmux.FormatRow("manager", "", "claude"), nil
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

	// Unscoped / unauthenticated /manager web send (no paired device/manager scope) stays refused.
	if _, _, err := inbox.BeginUserSend(sock, "web-1", "s1", appCmd, todo.ViaPage, now); err != nil {
		t.Fatal(err)
	}
	if _, err := gateHandOnWithApproval(c, inbox.KindWork, appCmd, "", "", "boss-dev", "Please "+appCmd, false); err == nil || !strings.Contains(err.Error(), "manager scope") {
		t.Fatalf("--go from unscoped app send err = %v, want manager scope refusal", err)
	}
	if _, err := gateHandOnWithApproval(c, inbox.KindWork, "", appCmd, "", "boss-dev", "Please "+appCmd, false); err == nil || !strings.Contains(err.Error(), "manager scope") {
		t.Fatalf("--command from unscoped app send err = %v, want manager scope refusal", err)
	}

	// Authenticated /manager web send (paired device + manager scope + dispatched + exact text + non-picture) passes once with Source="page",
	// and refuses replay on a new transcript UUID.
	const pageCmd = "parallelize boss-dev work"
	line2 := `{"type":"user","uuid":"u2","promptSource":"typed","origin":{"kind":"human"},"message":{"content":"` + pageCmd + `"}}` + "\n"
	if err := os.WriteFile(transcript, []byte(line2), 0o600); err != nil {
		t.Fatal(err)
	}
	dev := inbox.PageDevice{ID: "pair-1", Label: "Phone", ManagerScope: true}
	if _, _, err := inbox.BeginUserSendWithDevice(sock, "web-auth-1", "s1", pageCmd, todo.ViaPage, dev, now); err != nil {
		t.Fatal(err)
	}
	if err := inbox.FinishUserSend(sock, "web-auth-1", inbox.UserSendDispatched, false); err != nil {
		t.Fatal(err)
	}
	pageBrief := "Please " + pageCmd + "\n\nKeep the PR small and run tests."
	gPage, err := gateHandOnFull(c, inbox.KindWork, pageCmd, "", "", "explicit user order", "boss-dev", pageBrief, false)
	if err != nil {
		t.Fatalf("authenticated /manager --go failed: %v", err)
	}
	if gPage.h.Source != inbox.SourcePage || gPage.h.PageMsgID != "web-auth-1" || gPage.h.Why != "explicit user order" || gPage.h.Brief != pageBrief {
		t.Fatalf("gPage.h = %+v, want source=page page_msg_id=web-auth-1 why=explicit user order brief=%q", gPage.h, pageBrief)
	}
	if err := gPage.done(true, now); err != nil {
		t.Fatal(err)
	}
	if gPage.h.ID != "H1" {
		t.Fatalf("gPage.h.ID = %q, want H1", gPage.h.ID)
	}
	if hStore, err := inbox.OpenHandoffs(sock); err != nil {
		t.Fatal(err)
	} else if got, err := hStore.RecentNoCard(5); err != nil || len(got) == 0 || got[0].Brief != pageBrief {
		t.Fatalf("persisted handoff brief = %+v, err=%v; want %q", got, err, pageBrief)
	}
	// Replay on a new UUID with the same text is refused.
	line2Replay := `{"type":"user","uuid":"u2-replay","promptSource":"typed","origin":{"kind":"human"},"message":{"content":"` + pageCmd + `"}}` + "\n"
	if err := os.WriteFile(transcript, []byte(line2Replay), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := gateHandOnWithApproval(c, inbox.KindWork, pageCmd, "", "", "boss-dev", "Please "+pageCmd, false); err == nil || !strings.Contains(err.Error(), "replay refused") {
		t.Fatalf("page replay err = %v, want replay refused", err)
	}

	// Authenticated /manager text+image send (#813):
	// 1. Quoting the image path itself is refused (RedactImagePaths strips paths from quotable text).
	// 2. Quoting only the user's typed words with valid BeforeOffset passes with Source="page".
	const picCmd = "draft reply for /tmp/chat.png"
	linePic := `{"type":"user","uuid":"u-pic","promptSource":"typed","origin":{"kind":"human"},"message":{"content":"` + picCmd + `"}}` + "\n"
	if err := os.WriteFile(transcript, []byte(linePic), 0o600); err != nil {
		t.Fatal(err)
	}
	zeroOff := int64(0)
	picDev := inbox.PageDevice{ID: dev.ID, Label: dev.Label, ManagerScope: true, BeforeOffset: &zeroOff}
	if _, _, err := inbox.BeginUserSendWithDevice(sock, "web-pic-1", "s1", picCmd, todo.ViaPage, picDev, now); err != nil {
		t.Fatal(err)
	}
	if err := inbox.FinishUserSend(sock, "web-pic-1", inbox.UserSendDispatched, false); err != nil {
		t.Fatal(err)
	}
	if _, err := gateHandOnWithApproval(c, inbox.KindWork, picCmd, "", "", "boss-dev", picCmd, false); err == nil || !strings.Contains(err.Error(), "is not in the user's latest message") {
		t.Fatalf("web picture quoting image path err = %v, want quote refusal", err)
	}
	gPic, err := gateHandOnWithApproval(c, inbox.KindWork, "draft reply", "", "", "boss-dev", "Please draft reply", false)
	if err != nil {
		t.Fatalf("authenticated /manager text+image --go failed: %v", err)
	}
	if gPic.h.Source != inbox.SourcePage || gPic.h.PageMsgID != "web-pic-1" {
		t.Fatalf("gPic.h = %+v, want Source=page PageMsgID=web-pic-1", gPic.h)
	}
	if err := gPic.done(true, now); err != nil {
		t.Fatalf("gPic.done: %v", err)
	}

	// Finding #2 end-to-end: duplicate --command for the SAME boss on a spent page message fails ClaimGo AND MUST NOT
	// release the spent page UUID binding (so a replay on a new transcript UUID u-cmd-replay is STILL refused!).
	const cmdText = "run all checks"
	cmdLine := `{"type":"user","uuid":"u-cmd","promptSource":"typed","origin":{"kind":"human"},"message":{"content":"` + cmdText + `"}}` + "\n"
	if err := os.WriteFile(transcript, []byte(cmdLine), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := inbox.BeginUserSendWithDevice(sock, "web-cmd-1", "s1", cmdText, todo.ViaPage, dev, now); err != nil {
		t.Fatal(err)
	}
	if err := inbox.FinishUserSend(sock, "web-cmd-1", inbox.UserSendDispatched, false); err != nil {
		t.Fatal(err)
	}
	gCmd, err := gateHandOnWithApproval(c, inbox.KindWork, "", cmdText, "", "boss-dev", cmdText, false)
	if err != nil {
		t.Fatalf("first page --command failed: %v", err)
	}
	if err := gCmd.done(true, now); err != nil {
		t.Fatal(err)
	}
	if _, err := gateHandOnWithApproval(c, inbox.KindWork, "", cmdText, "", "boss-dev", cmdText, false); err == nil || !strings.Contains(err.Error(), "used for a send already") {
		t.Fatalf("duplicate --command same boss err = %v, want used for a send already", err)
	}
	replayLine := `{"type":"user","uuid":"u-cmd-replay","promptSource":"typed","origin":{"kind":"human"},"message":{"content":"` + cmdText + `"}}` + "\n"
	if err := os.WriteFile(transcript, []byte(replayLine), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := gateHandOnWithApproval(c, inbox.KindWork, "", cmdText, "", "boss-other", cmdText, false); err == nil || !strings.Contains(err.Error(), "replay refused") {
		t.Fatalf("replay after refused duplicate err = %v, want replay refused", err)
	}

	// Accepted suggestion immediately following manager text reply passes with Source="suggestion".
	suggLines := `{"type":"assistant","uuid":"a1","message":{"content":[{"type":"text","text":"Should I hand this to boss-dev?"}]}}` + "\n" +
		`{"type":"user","uuid":"u-sugg","promptSource":"suggestion_accepted","origin":{"kind":"human"},"message":{"content":"Yes, hand it to boss-dev"}}` + "\n"
	if err := os.WriteFile(transcript, []byte(suggLines), 0o600); err != nil {
		t.Fatal(err)
	}
	gSugg, err := gateHandOnWithApproval(c, inbox.KindWork, "hand it to boss-dev", "", "", "boss-dev", "Yes, hand it to boss-dev", false)
	if err != nil {
		t.Fatalf("accepted suggestion failed: %v", err)
	}
	if gSugg.h.Source != inbox.SourceSuggestion {
		t.Fatalf("gSugg.h.Source = %q, want suggestion", gSugg.h.Source)
	}
	if err := gSugg.done(true, now); err != nil {
		t.Fatal(err)
	}

	// Blocker 1: captioned web image (web composer recorded picture path, Claude rewrote it to an image block leaving
	// only caption text in transcript) MUST fail closed and never fall through to SourceTyped!
	devPic := inbox.PageDevice{ID: "pair-1", Label: "Phone", ManagerScope: true}
	if _, _, err := inbox.BeginUserSendWithDevice(sock, "page-pic-1", "conv-1", "zrób PR /tmp/screen.png", todo.ViaPage, devPic, now); err != nil {
		t.Fatal(err)
	}
	if err := inbox.FinishUserSend(sock, "page-pic-1", inbox.UserSendDispatched, false); err != nil {
		t.Fatal(err)
	}
	captionedImgLine := `{"type":"user","uuid":"u-cap-img","promptSource":"typed","origin":{"kind":"human"},"message":{"content":[{"type":"image","source":{"type":"base64","data":"AA=="}},{"type":"text","text":"zrób PR"}]}}` + "\n"
	if err := os.WriteFile(transcript, []byte(captionedImgLine), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := gateHandOnWithApproval(c, inbox.KindWork, "zrób PR", "", "", "boss-dev", "zrób PR", false); err == nil || !strings.Contains(err.Error(), "picture") {
		t.Fatalf("captioned web image err = %v, want picture refusal", err)
	}

	// Auto-fallback / manual RequireCards refuses --go, --command, AND --screenshot (Should-Fix 1), while --approval still passes.
	if _, err := store.SetRequireCards(true, "auto-fallback: 2 consecutive false starts", "auto", now); err != nil {
		t.Fatal(err)
	}
	line3 := `{"type":"user","uuid":"u3","promptSource":"typed","origin":{"kind":"human"},"message":{"content":"zrób PR teraz"}}` + "\n"
	if err := os.WriteFile(transcript, []byte(line3), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := gateHandOnWithApproval(c, inbox.KindWork, "zrób PR", "", "", "boss-dev", "zrób PR", false); err == nil || !strings.Contains(err.Error(), "selective card-skipping is disabled") {
		t.Fatalf("during require_cards --go err = %v, want disabled refusal", err)
	}
	if _, err := gateHandOnWithApproval(c, inbox.KindWork, "", "zrób PR", "", "boss-dev", "zrób PR", false); err == nil || !strings.Contains(err.Error(), "selective card-skipping is disabled") {
		t.Fatalf("during require_cards --command err = %v, want disabled refusal", err)
	}
	if _, err := gateHandOnWithApproval(c, inbox.KindWork, "", "", "", "boss-dev", "", true); err == nil || !strings.Contains(err.Error(), "selective card-skipping is disabled") {
		t.Fatalf("during require_cards --screenshot err = %v, want disabled refusal", err)
	}
	appr2, err := store.IssueApproval("boss-dev", brief, 8, 1, todo.ViaPage, now)
	if err != nil {
		t.Fatal(err)
	}
	if gAppr, err := gateHandOnWithApproval(c, inbox.KindWork, "", "", appr2.ID, "boss-dev", brief, false); err != nil || gAppr.approvalID != appr2.ID {
		t.Fatalf("approval during require_cards = %+v, %v", gAppr, err)
	}
}

// A manager running on Antigravity (agy) without an authenticated /manager UserSendRecord MUST refuse --go, --command,
// and --screenshot and fall back to requiring a hand-on card (--approval <id>), never loosening safety.
func TestAgyManagerFallsBackToHandOnCard(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(tmp, "state"))
	t.Setenv("TMUX_PANE", "%1")
	sock := filepath.Join(tmp, "tmux.sock")
	transcript := filepath.Join(tmp, "transcript_full.jsonl")
	if err := os.WriteFile(transcript, []byte(`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","created_at":"2026-12-09T20:00:00Z","content":"<USER_REQUEST>\nzrób PR\n</USER_REQUEST>\n<ADDITIONAL_METADATA>\ntime\n</ADDITIONAL_METADATA>"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	makeFake := func(agentCmd, agyPrompt string) *tmux.Client {
		return tmux.NewFake(func(args []string) (string, error) {
			switch args[0] {
			case "display-message":
				fmtStr := args[len(args)-1]
				switch {
				case fmtStr == tmux.Format[managerAgentRow]():
					return tmux.FormatRow("manager", "agy", agentCmd), nil
				case strings.Contains(fmtStr, "@agent_transcript"):
					return strings.Join([]string{transcript, "conv-agy", agentCmd, agentCmd, agyPrompt, ""}, "\x1f"), nil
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
					"#{pane_current_command}": agentCmd,
					"#{@agent_cmd}":           agentCmd,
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
	}

	for _, tc := range []struct {
		name, agentCmd, agyPrompt, markerEnv string
	}{
		{"by @agent_cmd=agy", "agy", "", ""},
		{"by @dev_agy_prompt", "node", "/tmp/manager.md", ""},
		{"by DEV_AGENT=agy", "node", "", "agy"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("DEV_AGENT", tc.markerEnv)
			c := makeFake(tc.agentCmd, tc.agyPrompt)
			if _, err := gateHandOnWithApproval(c, inbox.KindWork, "zrób PR", "", "", "boss-dev", "zrób PR", false); err == nil || !strings.Contains(err.Error(), "on agy only authenticated /manager page messages") {
				t.Fatalf("--go on agy without /manager record = %v, want agy page-only refusal", err)
			}
			if _, err := gateHandOnWithApproval(c, inbox.KindWork, "", "zrób PR", "", "boss-dev", "zrób PR", false); err == nil || !strings.Contains(err.Error(), "on agy only authenticated /manager page messages") {
				t.Fatalf("--command on agy without /manager record = %v, want agy page-only refusal", err)
			}
			if _, err := gateHandOnWithApproval(c, inbox.KindWork, "", "", "", "boss-dev", "", true); err == nil || !strings.Contains(err.Error(), "unavailable on agy") {
				t.Fatalf("--screenshot on agy = %v, want agy fallback refusal", err)
			}
		})
	}

	// Explicit hand-on approval card (--approval <id>) still works on an agy manager!
	t.Setenv("DEV_AGENT", "agy")
	store, err := inbox.OpenHandoffs(sock)
	if err != nil {
		t.Fatal(err)
	}
	brief := "Ship agy-approved task"
	appr, err := store.IssueApproval("boss-dev", brief, 9, 1, todo.ViaPage, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if g, err := gateHandOnWithApproval(makeFake("agy", "/tmp/manager.md"), inbox.KindWork, "", "", appr.ID, "boss-dev", brief, false); err != nil || g.approvalID != appr.ID {
		t.Fatalf("--approval on agy manager = %+v, %v", g, err)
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
		case args[0] == "display-message" && last == tmux.Format[managerAgentRow]():
			return tmux.FormatRow("manager", "agy", "agy"), nil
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
		{"--go refused on agy without transcript/page", "Tak ruszaj", "", false, "conversation id is unknown"},
		{"--command refused on agy without transcript/page", "", "start dev", false, "conversation id is unknown"},
		{"--screenshot refused on agy", "", "", true, "--screenshot: unavailable on agy"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := gateHandOnWithApproval(c, inbox.KindWork, tt.words, tt.command, "", "boss-dev", "Tak ruszaj: start dev", tt.screenshot); err == nil || !strings.Contains(err.Error(), tt.want) {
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

func TestHandOnRefusesUploadedWebPicturesWithAndWithoutText(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("TMUX_PANE", "%1")
	dir := t.TempDir()
	sock := filepath.Join(dir, "tmux.sock")
	transcript := filepath.Join(dir, "mgr.jsonl")
	const convID = "conv-web-pic-765"
	now := time.Now()

	c := tmux.NewFake(func(args []string) (string, error) {
		joined := strings.Join(args, " ")
		switch {
		case args[0] == "display-message" && args[len(args)-1] == tmux.Format[managerAgentRow]():
			return tmux.FormatRow("manager", "", "claude"), nil
		case args[0] == "display-message" && strings.Contains(joined, "@dev_boss_inbox"):
			return tmux.FormatRow("$1", "100", "manager", "1", "", sock), nil
		case args[0] == "display-message" && strings.Contains(joined, "#{socket_path}"):
			return sock + "\n", nil
		case args[0] == "display-message" && strings.Contains(joined, "#{session_id}-#{session_created}"):
			return "$2-200\n", nil
		case args[0] == "display-message" && strings.Contains(joined, "#{@agent_transcript}"):
			return transcript + "\x1f" + convID + "\x1fclaude\x1fclaude\x1f\x1f\n", nil
		case args[0] == "list-panes":
			return tmux.FormatRow("manager", "1", "%1", dir, "t", "claude", "idle", "claude", "", "", "", "$1", "", "1", "", "", "", "", "", "", "", "", "", "", "", "", ""), nil
		default:
			return "", nil
		}
	})

	dev := inbox.PageDevice{ID: "pair-1", Label: "Phone", ManagerScope: true}

	// Pick #765: web message with uploaded picture + text ALWAYS keeps the approval card
	// (refused by --go, --command, and --screenshot, even when Claude keeps path in text instead of image block).
	const userWords = "Fix the button spacing in manager.css"
	const delivered = userWords + "\n\n/Users/storm/.local/state/dev/screenshots/web-deadbeef-1.png"
	if _, _, err := inbox.BeginUserSendFull(sock, "pic-with-text", convID, userWords, delivered, []string{"imgsha1"}, todo.ViaPage, dev, now); err != nil {
		t.Fatal(err)
	}
	if err := inbox.FinishUserSend(sock, "pic-with-text", inbox.UserSendDispatched, false); err != nil {
		t.Fatal(err)
	}
	pathLine := `{"type":"user","uuid":"u-web-path","sessionId":"` + convID + `","promptSource":"typed","origin":{"kind":"human"},"message":{"content":"` + strings.ReplaceAll(delivered, "\n", `\n`) + `"}}` + "\n"
	if err := os.WriteFile(transcript, []byte(pathLine), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := gateHandOnWithApproval(c, inbox.KindWork, userWords, "", "", "boss-dev", userWords, false); err == nil || !strings.Contains(err.Error(), "picture") {
		t.Fatalf("--go on web picture+text err = %v, want picture refusal", err)
	}
	if _, err := gateHandOnWithApproval(c, inbox.KindWork, "", userWords, "", "boss-dev", userWords, false); err == nil || !strings.Contains(err.Error(), "picture") {
		t.Fatalf("--command on web picture+text err = %v, want picture refusal", err)
	}

	// Picture-only web upload (Claude turns lone path into inline image block) refused by --screenshot too.
	imgOnlyLine := `{"type":"user","uuid":"u-web-only","sessionId":"` + convID + `","promptSource":"typed","origin":{"kind":"human"},"message":{"content":[{"type":"text","text":"[Image #1]"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBORw0KGgoAAAANSUhEUgAAAAQAAAAECAIAAAAmkwkpAAAAEElEQVR4nGP4z8AARwzEcQCukw/x0F8jngAAAABJRU5ErkJggg=="}}]}}` + "\n"
	if err := os.WriteFile(transcript, []byte(imgOnlyLine), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := gateHandOnWithApproval(c, inbox.KindWork, "", "", "", "boss-dev", "context", true); err == nil || !strings.Contains(err.Error(), "/manager web composer") {
		t.Fatalf("--screenshot on web picture err = %v, want web composer refusal", err)
	}

	// Approval card (--approval <id>) still succeeds!
	store, err := inbox.OpenHandoffs(sock)
	if err != nil {
		t.Fatal(err)
	}
	appr, err := store.IssueApproval("boss-dev", userWords, 42, 1, todo.ViaPage, now)
	if err != nil {
		t.Fatal(err)
	}
	if g, err := gateHandOnWithApproval(c, inbox.KindWork, "", "", appr.ID, "boss-dev", userWords, false); err != nil || g == nil || g.approvalID != appr.ID {
		t.Fatalf("--approval on web picture = %+v, %v", g, err)
	}

	// Blocker 1 regression (review-441): after the 7-day retry-log prune (triggered by a later send
	// that is then rejected for a draft), a path-form captioned web picture (HasImage=false in transcript)
	// MUST STILL be refused by BOTH --go and --command and never fall through to terminal provenance!
	const agedConv = "conv-web-pic-aged-765"
	sockAged := filepath.Join(dir, "tmux-aged.sock")
	agedTranscript := filepath.Join(dir, "mgr-aged.jsonl")
	const agedWords = "Align the footer buttons"
	const agedDelivered = agedWords + "\n\n/Users/storm/.local/state/dev/screenshots/web-0123456789abcdef0123456789abcdef-1.png"
	eightDaysAgo := now.Add(-8 * 24 * time.Hour)
	if _, _, err := inbox.BeginUserSendFull(sockAged, "aged-cap-pic", agedConv, agedWords, agedDelivered, []string{"agedsha"}, todo.ViaPage, dev, eightDaysAgo); err != nil {
		t.Fatal(err)
	}
	if err := inbox.FinishUserSend(sockAged, "aged-cap-pic", inbox.UserSendDispatched, false); err != nil {
		t.Fatal(err)
	}
	// Trigger 7-day prune with a newer send that gets rolled back (refused for tmux draft).
	if _, _, err := inbox.BeginUserSendWithDevice(sockAged, "later-refused", agedConv, "status?", todo.ViaPage, dev, now); err != nil {
		t.Fatal(err)
	}
	if err := inbox.FinishUserSend(sockAged, "later-refused", "", true); err != nil {
		t.Fatal(err)
	}
	agedLine := `{"type":"user","uuid":"u-aged-path","sessionId":"` + agedConv + `","timestamp":"` + eightDaysAgo.UTC().Format(time.RFC3339) + `","promptSource":"typed","origin":{"kind":"human"},"message":{"content":"` + strings.ReplaceAll(agedDelivered, "\n", `\n`) + `"}}` + "\n"
	if err := os.WriteFile(agedTranscript, []byte(agedLine), 0o600); err != nil {
		t.Fatal(err)
	}
	cAged := tmux.NewFake(func(args []string) (string, error) {
		joined := strings.Join(args, " ")
		switch {
		case args[0] == "display-message" && args[len(args)-1] == tmux.Format[managerAgentRow]():
			return tmux.FormatRow("manager", "", "claude"), nil
		case args[0] == "display-message" && strings.Contains(joined, "@dev_boss_inbox"):
			return tmux.FormatRow("$1", "100", "manager", "1", "", sockAged), nil
		case args[0] == "display-message" && strings.Contains(joined, "#{socket_path}"):
			return sockAged + "\n", nil
		case args[0] == "display-message" && strings.Contains(joined, "#{session_id}-#{session_created}"):
			return "$2-200\n", nil
		case args[0] == "display-message" && strings.Contains(joined, "#{@agent_transcript}"):
			return agedTranscript + "\x1f" + agedConv + "\x1fclaude\x1fclaude\x1f\x1f\n", nil
		case args[0] == "list-panes":
			return tmux.FormatRow("manager", "1", "%1", dir, "t", "claude", "idle", "claude", "", "", "", "$1", "", "1", "", "", "", "", "", "", "", "", "", "", "", "", ""), nil
		default:
			return "", nil
		}
	})
	if _, err := gateHandOnWithApproval(cAged, inbox.KindWork, agedWords, "", "", "boss-dev", agedWords, false); err == nil || !strings.Contains(err.Error(), "picture") {
		t.Fatalf("--go on pruned path-form captioned web picture err = %v, want picture refusal", err)
	}
	if _, err := gateHandOnWithApproval(cAged, inbox.KindWork, "", agedWords, "", "boss-dev", agedWords, false); err == nil || !strings.Contains(err.Error(), "picture") {
		t.Fatalf("--command on pruned path-form captioned web picture err = %v, want picture refusal", err)
	}
	// A fresh genuine plain-text terminal command repeating the EXACT same caption words
	// (no image, no path) still works as SourceTyped after the 7-day prune!
	termLine := `{"type":"user","uuid":"u-fresh-term-repeat","sessionId":"` + agedConv + `","timestamp":"` + now.UTC().Format(time.RFC3339) + `","promptSource":"typed","origin":{"kind":"human"},"message":{"content":"` + agedWords + `"}}` + "\n"
	if err := os.WriteFile(agedTranscript, []byte(agedLine+termLine), 0o600); err != nil {
		t.Fatal(err)
	}
	gTerm, err := gateHandOnWithApproval(cAged, inbox.KindWork, agedWords, "", "", "boss-dev", agedWords, false)
	if err != nil || gTerm == nil || gTerm.h.Source != inbox.SourceTyped {
		t.Fatalf("fresh terminal command repeating old picture caption = %+v, %v; want SourceTyped", gTerm, err)
	}
	_ = gTerm.done(false, now)

	// A fresh authenticated text-only /manager page send repeating the EXACT same caption words
	// (no image, no path) also works as SourcePage after the 7-day prune!
	pageTranscript := agedLine + termLine
	beforeOff := int64(len(pageTranscript))
	devFresh := inbox.PageDevice{ID: "pair-1", Label: "Phone", ManagerScope: true, BeforeOffset: &beforeOff}
	if _, _, err := inbox.BeginUserSendWithDevice(sockAged, "fresh-text-repeat", agedConv, agedWords, todo.ViaPage, devFresh, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := inbox.FinishUserSend(sockAged, "fresh-text-repeat", inbox.UserSendDispatched, false); err != nil {
		t.Fatal(err)
	}
	pageLine := `{"type":"user","uuid":"u-fresh-page-repeat","sessionId":"` + agedConv + `","timestamp":"` + now.Add(time.Minute+time.Second).UTC().Format(time.RFC3339) + `","promptSource":"typed","origin":{"kind":"human"},"message":{"content":"` + agedWords + `"}}` + "\n"
	if err := os.WriteFile(agedTranscript, []byte(pageTranscript+pageLine), 0o600); err != nil {
		t.Fatal(err)
	}
	gFreshPage, err := gateHandOnWithApproval(cAged, inbox.KindWork, agedWords, "", "", "boss-dev", agedWords, false)
	if err != nil || gFreshPage == nil || gFreshPage.h.Source != inbox.SourcePage || gFreshPage.h.PageMsgID != "fresh-text-repeat" {
		t.Fatalf("fresh text-only /manager send repeating old picture caption = %+v, %v; want SourcePage fresh-text-repeat", gFreshPage, err)
	}
	_ = gFreshPage.done(false, now.Add(time.Minute+time.Second))
}

func TestWithListStatePersistsAssembledBrief(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(tmp, "state"))
	t.Setenv("TMUX_PANE", "%1")
	sock := filepath.Join(tmp, "tmux.sock")
	transcript := filepath.Join(tmp, "mgr.jsonl")
	const goWords = "fix the handoff brief"
	line := `{"type":"user","uuid":"u-list-1","promptSource":"typed","origin":{"kind":"human"},"message":{"content":"` + goWords + `"}}` + "\n"
	if err := os.WriteFile(transcript, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}

	c := tmux.NewFake(func(args []string) (string, error) {
		switch args[0] {
		case "display-message":
			target := ""
			for i := 0; i < len(args)-1; i++ {
				if args[i] == "-t" {
					target = args[i+1]
				}
			}
			fmtStr := args[len(args)-1]
			switch {
			case fmtStr == tmux.Format[managerAgentRow]():
				return tmux.FormatRow("manager", "", "claude"), nil
			case strings.Contains(fmtStr, "@agent_transcript"):
				return transcript + "\x1fs1", nil
			case strings.Contains(fmtStr, "#{pane_id}\t"):
				if target == "%2" || strings.HasPrefix(target, "=boss-dev") || target == "boss-dev" {
					return "%2\t1", nil
				}
				return "%1\t1", nil
			case strings.Contains(fmtStr, tmux.Sep):
				isBoss := target == "%2" || strings.HasPrefix(target, "=boss-dev") || target == "boss-dev"
				set := map[string]string{
					"#{session_id}":      "$1",
					"#{session_created}": "1700000000",
					"#{session_name}":    "manager",
					"#{@dev_herd}":       "1",
					"#{@dev_started_by}": "",
					"#{socket_path}":     sock,
				}
				if isBoss {
					set["#{session_id}"] = "$2"
					set["#{session_created}"] = "1700000001"
					set["#{session_name}"] = "boss-dev"
				}
				var row []string
				for _, f := range strings.Split(fmtStr, tmux.Sep) {
					row = append(row, set[f])
				}
				return tmux.FormatRow(row[:len(row)-1]...), nil
			case strings.Contains(fmtStr, "session_id"):
				if target == "%2" || strings.HasPrefix(target, "=boss-dev") || target == "boss-dev" {
					return "$2-1700000001", nil
				}
				return "$1-1700000000", nil
			default:
				return sock, nil
			}
		case "list-panes":
			fmtStr := args[len(args)-1]
			formatRow := func(set map[string]string) string {
				var row []string
				for _, f := range strings.Split(fmtStr, tmux.Sep) {
					row = append(row, set[f])
				}
				return tmux.FormatRow(row[:len(row)-1]...)
			}
			mgr := map[string]string{
				"#{pane_id}":              "%1",
				"#{session_name}":         "manager",
				"#{session_id}":           "$1",
				"#{window_index}":         "1",
				"#{pane_current_command}": "claude",
				"#{@agent_cmd}":           "claude",
				"#{@agent_state}":         "idle",
				"#{@dev_herd}":            "1",
			}
			boss := map[string]string{
				"#{pane_id}":              "%2",
				"#{session_name}":         "boss-dev",
				"#{session_id}":           "$2",
				"#{window_index}":         "1",
				"#{pane_current_command}": "claude",
				"#{@agent_cmd}":           "claude",
				"#{@agent_state}":         "idle",
				"#{@dev_herd}":            "1",
			}
			target := ""
			for i := 0; i < len(args)-1; i++ {
				if args[i] == "-t" {
					target = args[i+1]
				}
			}
			if strings.HasPrefix(target, "=boss-dev") || target == "boss-dev" {
				return formatRow(boss), nil
			}
			return formatRow(mgr) + formatRow(boss), nil
		case "list-sessions":
			return "", nil
		}
		return "", nil
	})

	oldTodo, oldClosed := todoTmux, closedTmux
	todoTmux = func() *tmux.Client { return c }
	closedTmux = func() *tmux.Client { return c }
	t.Cleanup(func() {
		todoTmux = oldTodo
		closedTmux = oldClosed
	})

	// Seed boss-dev's todo list with an open ask so listBlock is non-empty.
	bossList, err := todo.ForPane(c, "%2")
	if err != nil {
		t.Fatalf("todo.ForPane(boss-dev): %v", err)
	}
	now := time.Now()
	if _, err := bossList.Add(todo.Item{Text: "Confirm PR #449 scope", Options: []string{"Yes", "No"}}, now); err != nil {
		t.Fatal(err)
	}

	baseBrief := "Please " + goWords + "\n\nAdd unit tests for the full brief."
	g, err := gateHandOnFull(c, inbox.KindWork, goWords, "", "", "explicit user go", "boss-dev", baseBrief, false)
	if err != nil {
		t.Fatalf("gateHandOnFull: %v", err)
	}
	wantSum := inbox.TextSum(baseBrief)
	if g.h.Sum != wantSum {
		t.Fatalf("g.h.Sum = %q, want %q", g.h.Sum, wantSum)
	}
	full, block, err := withListState(io.Discard, g, baseBrief, inbox.CheckText)
	if err != nil {
		t.Fatalf("withListState: %v", err)
	}
	if block == "" || !strings.Contains(block, herd.ListStateHeading) || !strings.Contains(block, "Confirm PR #449 scope") {
		t.Fatalf("unexpected list block: %q", block)
	}
	if err := g.done(true, now); err != nil {
		t.Fatalf("g.done: %v", err)
	}

	hStore, err := inbox.OpenHandoffs(sock)
	if err != nil {
		t.Fatal(err)
	}
	recent, err := hStore.RecentNoCard(5)
	if err != nil || len(recent) != 1 {
		t.Fatalf("RecentNoCard(5) = %+v, %v; want 1 record", recent, err)
	}
	got := recent[0]
	if got.ID != g.h.ID {
		t.Fatalf("got.ID = %q, want %q", got.ID, g.h.ID)
	}
	if got.Brief != strings.TrimSpace(full) {
		t.Fatalf("persisted Brief mismatch:\ngot:\n%s\nwant:\n%s", got.Brief, strings.TrimSpace(full))
	}
	if got.Sum != wantSum {
		t.Fatalf("persisted Sum = %q, want %q", got.Sum, wantSum)
	}
}

func TestGateHandOnClaudeTextWithImage(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	newClaudeFake := func(sock, transcript, convID string) *tmux.Client {
		return tmux.NewFake(func(args []string) (string, error) {
			switch args[0] {
			case "display-message":
				fmtStr := args[len(args)-1]
				switch {
				case fmtStr == tmux.Format[managerAgentRow]():
					return tmux.FormatRow("manager", "claude", "claude"), nil
				case fmtStr == "#{session_name}\t#{@dev_boss_agent}\t#{pane_current_command}":
					return "manager\tclaude\tclaude\n", nil
				case strings.Contains(fmtStr, "@agent_transcript"):
					return transcript + "\x1f" + convID + "\x1fclaude\x1fclaude\x1f\x1f\n", nil
				case strings.Contains(fmtStr, "@dev_boss_inbox"):
					return tmux.FormatRow("$1", "1700000000", "manager", "1", "", sock), nil
				case strings.Contains(fmtStr, "#{session_id}-#{session_created}"):
					return "$2-200\n", nil
				default:
					return sock + "\n", nil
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
			case "show-options":
				return "", nil
			}
			return "", nil
		})
	}

	t.Run("authenticated /manager text+image passes --go and --command on Claude (kept path and image block)", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			line string
		}{
			{
				name: "kept path",
				line: `{"type":"user","uuid":"u-img-1","timestamp":"` + now.UTC().Format(time.RFC3339) + `","promptSource":"typed","origin":{"kind":"human"},"message":{"content":"Napraw ten błąd\n\n/tmp/web-c1.png"}}` + "\n",
			},
			{
				name: "image block",
				line: `{"type":"user","uuid":"u-img-1","timestamp":"` + now.UTC().Format(time.RFC3339) + `","promptSource":"typed","origin":{"kind":"human"},"message":{"content":[{"type":"text","text":"Napraw ten błąd"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AA=="}}]}}` + "\n",
			},
			{
				name: "[Image #1] marker",
				line: `{"type":"user","uuid":"u-img-1","timestamp":"` + now.UTC().Format(time.RFC3339) + `","promptSource":"typed","origin":{"kind":"human"},"message":{"content":"Napraw ten błąd\n\n[Image #1]"}}` + "\n",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				tmp := t.TempDir()
				t.Setenv("XDG_STATE_HOME", filepath.Join(tmp, "state"))
				t.Setenv("TMUX_PANE", "%1")
				sock := filepath.Join(tmp, "tmux.sock")
				transcript := filepath.Join(tmp, "t.jsonl")
				if err := os.WriteFile(transcript, []byte(tc.line), 0o600); err != nil {
					t.Fatal(err)
				}
				zero := int64(0)
				dev := inbox.PageDevice{ID: "dev-1", ManagerScope: true, BeforeOffset: &zero}
				if _, _, err := inbox.BeginUserSendFull(sock, "web-c1", "conv-c", "Napraw ten błąd", "Napraw ten błąd\n\n/tmp/web-c1.png", []string{"h1"}, todo.ViaPage, dev, now); err != nil {
					t.Fatal(err)
				}
				if err := inbox.FinishUserSend(sock, "web-c1", inbox.UserSendDispatched, false); err != nil {
					t.Fatal(err)
				}
				c := newClaudeFake(sock, transcript, "conv-c")
				g, err := gateHandOnFull(c, inbox.KindWork, "Napraw ten błąd", "", "", "claude img", "boss-dev", "Napraw ten błąd.", false)
				if err != nil {
					t.Fatalf("gateHandOnFull: %v", err)
				}
				if g.h.Source != inbox.SourcePage || g.h.PageMsgID != "web-c1" || !strings.HasPrefix(g.h.ID, "H") {
					t.Fatalf("g.h = %+v, want Source=page PageMsgID=web-c1 ID=H*", g.h)
				}
				if err := g.done(true, now); err != nil {
					t.Fatalf("g.done: %v", err)
				}
			})
		}
	})

	t.Run("tmux terminal text+image and suggestion_accepted with image stay refused on Claude (zero fallback)", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			lines string
			want  string
		}{
			{
				name:  "terminal image block",
				lines: `{"type":"user","uuid":"u-t1","timestamp":"` + now.UTC().Format(time.RFC3339) + `","promptSource":"typed","origin":{"kind":"human"},"message":{"content":[{"type":"text","text":"Napraw ten błąd"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AA=="}}]}}` + "\n",
				want:  "only skip a hand-on card when sent from authenticated /manager",
			},
			{
				name:  "terminal local image path",
				lines: `{"type":"user","uuid":"u-t2","timestamp":"` + now.UTC().Format(time.RFC3339) + `","promptSource":"typed","origin":{"kind":"human"},"message":{"content":"Napraw ten błąd /tmp/local.png"}}` + "\n",
				want:  "only skip a hand-on card when sent from authenticated /manager",
			},
			{
				name: "suggestion_accepted with image",
				lines: `{"type":"assistant","uuid":"a1","message":{"content":[{"type":"text","text":"Mam naprawić?"}]}}` + "\n" +
					`{"type":"user","uuid":"u-s1","timestamp":"` + now.UTC().Format(time.RFC3339) + `","promptSource":"suggestion_accepted","origin":{"kind":"human"},"message":{"content":[{"type":"text","text":"Napraw ten błąd"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AA=="}}]}}` + "\n",
				want: "accepted suggestions with images stay on a hand-on card",
			},
			{
				name:  "image-only message",
				lines: `{"type":"user","uuid":"u-o1","timestamp":"` + now.UTC().Format(time.RFC3339) + `","promptSource":"typed","origin":{"kind":"human"},"message":{"content":"/tmp/only.png"}}` + "\n",
				want:  "carries an image without typed text",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				tmp := t.TempDir()
				t.Setenv("XDG_STATE_HOME", filepath.Join(tmp, "state"))
				t.Setenv("TMUX_PANE", "%1")
				sock := filepath.Join(tmp, "tmux.sock")
				transcript := filepath.Join(tmp, "t.jsonl")
				if err := os.WriteFile(transcript, []byte(tc.lines), 0o600); err != nil {
					t.Fatal(err)
				}
				c := newClaudeFake(sock, transcript, "conv-term")
				if _, err := gateHandOnFull(c, inbox.KindWork, "Napraw ten błąd", "", "", "", "boss-dev", "Napraw ten błąd", false); err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("err = %v, want substring %q", err, tc.want)
				}
			})
		}
	})
}
