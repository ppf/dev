package inbox

import (
	"cmp"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Transcript lines as Claude Code writes them, by sender.
const (
	lineReply     = `{"type":"assistant","uuid":"a1","timestamp":"2026-11-24T10:00:00.000Z","message":{"content":[{"type":"text","text":"Start it today?"}]}}`
	lineTyped     = `{"type":"user","uuid":"u1","timestamp":"2026-11-24T10:01:00.000Z","isSidechain":false,"origin":{"kind":"human"},"promptSource":"typed","message":{"role":"user","content":"Tak, ruszaj z tym dziś"}}`
	lineQueued    = `{"type":"user","uuid":"u2","timestamp":"2026-11-24T10:01:00.000Z","origin":{"kind":"human"},"promptSource":"queued","message":{"content":[{"type":"text","text":"[Image #1]Tak ruszaj"}]}}`
	lineImage     = `{"type":"user","uuid":"i1","timestamp":"2026-11-24T10:01:01.000Z","isMeta":true,"turnCompanion":true,"message":{"content":[{"type":"text","text":"[Image: source: /tmp/x.png]"}]}}`
	lineTool      = `{"type":"user","uuid":"t1","timestamp":"2026-11-24T10:01:02.000Z","toolUseResult":{"stdout":"ok"},"message":{"content":[{"type":"tool_result","content":"ok"}]}}`
	linePeer      = `{"type":"user","uuid":"p1","timestamp":"2026-11-24T10:02:00.000Z","isMeta":true,"origin":{"kind":"peer","from":"unknown"},"promptSource":"system","message":{"content":"Another Claude session sent a message:\n[dev boss inbox] 1 worker update(s): Tak ruszaj"}}`
	linePlugin    = `{"type":"user","uuid":"g1","timestamp":"2026-11-24T10:02:00.000Z","origin":{"kind":"plugin","name":"assumption-check"},"promptSource":"system","message":{"content":"Tak ruszaj"}}`
	lineTask      = `{"type":"user","uuid":"k1","timestamp":"2026-11-24T10:02:00.000Z","origin":{"kind":"task-notification"},"promptSource":"system","message":{"content":"<task-notification>Tak ruszaj"}}`
	lineHook      = `{"type":"user","uuid":"h1","timestamp":"2026-11-24T10:02:00.000Z","isMeta":true,"hookText":true,"message":{"content":"Stop hook feedback:\n[dev boss inbox] Tak ruszaj"}}`
	linePick      = `{"type":"user","uuid":"q1","timestamp":"2026-11-24T10:02:00.000Z","toolUseResult":{"questions":[],"answers":{"Start?":"Tak ruszaj"}},"message":{"content":[{"type":"tool_result","content":"Tak ruszaj"}]}}`
	lineSuggested = `{"type":"user","uuid":"s1","timestamp":"2026-11-24T10:02:00.000Z","origin":{"kind":"human"},"promptSource":"suggestion_accepted","message":{"content":"Tak ruszaj"}}`
	linePasted    = `{"type":"user","uuid":"v1","timestamp":"2026-11-24T10:02:00.000Z","origin":{"kind":"human"},"promptSource":"typed","message":{"content":"<pasted_content id=\"ab12\">\nTak ruszaj\n</pasted_content id=\"ab12\">"}}`
	lineTypedOver = `{"type":"user","uuid":"v2","timestamp":"2026-11-24T10:02:00.000Z","origin":{"kind":"human"},"promptSource":"typed","message":{"content":"Tak ruszaj, see: <pasted_content id=\"cd34\">\nlog\n</pasted_content id=\"cd34\">"}}`
	lineDev       = `{"type":"user","uuid":"d1","timestamp":"2026-11-24T10:02:00.000Z","origin":{"kind":"human"},"promptSource":"typed","message":{"content":"[dev agent clear] Tak ruszaj"}}`
	lineOutage    = `{"type":"user","uuid":"d2","origin":{"kind":"human"},"promptSource":"typed","message":{"content":"Continue where you left off: your last turn stopped because the model could not be reached."}}`
	lineUnknown   = `{"type":"user","uuid":"n1","timestamp":"2026-11-24T10:02:00.000Z","message":{"content":"[Request interrupted by user]"}}`
	lineBroken    = `{"type":"user","uuid":"b1","origin":"human","message":{"content":"Tak"}}`
	lineAsk       = `{"type":"assistant","uuid":"a2","timestamp":"2026-11-24T10:02:00.000Z","message":{"content":[{"type":"tool_use","name":"AskUserQuestion","input":{}}]}}`
	lineGrep      = `{"type":"assistant","uuid":"a3","message":{"content":[{"type":"tool_use","name":"Bash","input":{"command":"grep -n \"name\":\"AskUserQuestion\" x"}}]}}`
	lineNested    = `{"type":"assistant","uuid":"a4","message":{"content":[{"type":"tool_use","name":"mcp","input":{"filter":{"type":"user"}}}]}}`
	lineQuestion  = `{"type":"user","uuid":"q2","origin":{"kind":"human"},"promptSource":"typed","message":{"content":"Tak czy nie, ruszamy?"}}`
	lineSplit     = `{"type":"user","uuid":"w1","origin":{"kind":"human"},"promptSource":"typed","message":{"content":"Ta[Image #1]k"}}`
	// Typed while a turn ran: an attachment after the running tool's result; a peer's batch comes the same way
	lineMidTurn     = `{"parentUuid":"t1","isSidechain":false,"attachment":{"type":"queued_command","prompt":"Musimy kontynuować wszystkie prace.","source_uuid":"s9","commandMode":"prompt","origin":{"kind":"human"},"humanTurn":true},"type":"attachment","uuid":"m1","timestamp":"2026-11-30T11:18:08.317Z"}`
	lineMidTurnPeer = `{"isSidechain":false,"attachment":{"type":"queued_command","prompt":"[dev boss inbox] 1 worker update(s): zrób PR","commandMode":"prompt","origin":{"kind":"peer","from":"unknown"}},"type":"attachment","uuid":"m2"}`
	lineMidTurnTask = `{"isSidechain":false,"attachment":{"type":"queued_command","prompt":"<task-notification>zrób PR","commandMode":"task-notification","origin":{"kind":"task-notification"}},"type":"attachment","uuid":"m3"}`
	lineSide        = `{"type":"user","uuid":"x1","timestamp":"2026-11-24T10:02:00.000Z","isSidechain":true,"origin":{"kind":"human"},"promptSource":"typed","message":{"content":"Tak ruszaj"}}`
)

func transcript(t *testing.T, lines ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "t.jsonl")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLatestGo(t *testing.T) {
	for _, tc := range []struct {
		name, words, want string
		lines             []string
		uuid              string
	}{
		{name: "typed", words: "tak,  RUSZAJ", lines: []string{lineReply, lineTyped, lineImage, lineTool}, uuid: "u1"},
		{name: "queued with an image", words: "„Tak ruszaj”", lines: []string{lineReply, lineQueued, lineImage}, uuid: "u2"},
		{name: "typed beside a paste", words: "Tak ruszaj", lines: []string{lineTypedOver}, uuid: "v2"},
		{name: "a go typed mid-turn", words: "Musimy", lines: []string{lineReply, lineTyped, lineTool, lineMidTurn}, uuid: "m1"},
		{name: "a sidechain's prompt doesn't count", words: "Tak", lines: []string{lineTyped, lineSide}, uuid: "u1"},
		{name: "nothing yet", words: "Tak", lines: []string{lineReply}, want: "the user has said nothing here yet"},
		{name: "words elsewhere", words: "start the release", lines: []string{lineTyped}, want: `"start the release" is not in the user's latest message`},
		{name: "inbox batch since", words: "Tak", lines: []string{lineTyped, linePeer}, want: "another session's (an inbox batch or a relayed message)"},
		{name: "plugin since", words: "Tak", lines: []string{lineTyped, linePlugin}, want: "a plugin's prompt"},
		{name: "task's end since", words: "Tak", lines: []string{lineTyped, lineTask}, want: "a task-notification, not the user's"},
		{name: "hook's batch since", words: "Tak", lines: []string{lineTyped, lineHook}, want: "a hook's text (an inbox batch)"},
		{name: "pick since", words: "Tak", lines: []string{lineTyped, linePick}, want: "a pick, not a typed message"},
		{name: "accepted suggestion after pick", words: "Tak", lines: []string{linePick, lineSuggested}, want: "did not immediately follow a manager message"},
		{name: "accepted suggestion after manager reply", words: "Tak ruszaj", lines: []string{lineReply, lineSuggested}, uuid: "s1"},
		{name: "accepted suggestion after manager reply to inbox batch", words: "Tak ruszaj", lines: []string{linePeer, lineReply, lineSuggested}, uuid: "s1"},
		{name: "accepted suggestion at start", words: "Tak ruszaj", lines: []string{lineSuggested}, want: "did not immediately follow a manager message"},
		{name: "accepted suggestion after inbox batch", words: "Tak ruszaj", lines: []string{lineReply, linePeer, lineSuggested}, want: "did not immediately follow a manager message"},
		{name: "accepted suggestion after mid-turn peer", words: "Tak ruszaj", lines: []string{lineReply, lineMidTurnPeer, lineSuggested}, want: "did not immediately follow a manager message"},
		{name: "accepted suggestion after mid-turn task", words: "Tak ruszaj", lines: []string{lineReply, lineMidTurnTask, lineSuggested}, want: "did not immediately follow a manager message"},
		{name: "accepted suggestion after hook", words: "Tak ruszaj", lines: []string{lineReply, lineHook, lineSuggested}, want: "did not immediately follow a manager message"},
		{name: "accepted suggestion after plugin", words: "Tak ruszaj", lines: []string{lineReply, linePlugin, lineSuggested}, want: "did not immediately follow a manager message"},
		{name: "accepted suggestion after AskUserQuestion", words: "Tak ruszaj", lines: []string{lineReply, lineAsk, lineSuggested}, want: "did not immediately follow a manager message"},
		{name: "accepted suggestion after dismissed AskUserQuestion", words: "Tak ruszaj", lines: []string{lineReply, lineAsk, lineTool, lineSuggested}, want: "did not immediately follow a manager message"},
		{name: "accepted suggestion after assistant tool_use only", words: "Tak ruszaj", lines: []string{lineReply, lineGrep, lineSuggested}, want: "did not immediately follow a manager message"},
		{name: "accepted suggestion with devPrompt refused (Blocker 6)", words: "Tak ruszaj", lines: []string{lineReply, `{"type":"user","uuid":"sd1","origin":{"kind":"human"},"promptSource":"suggestion_accepted","message":{"content":"[dev agent clear] Tak ruszaj"}}`}, want: "one dev typed"},
		{name: "accepted suggestion with hookText and human origin refused (Blocker 6)", words: "Tak ruszaj", lines: []string{lineReply, `{"type":"user","uuid":"sh1","origin":{"kind":"human"},"hookText":true,"promptSource":"suggestion_accepted","message":{"content":"Tak ruszaj"}}`}, want: "a hook's text"},
		{name: "typed with hookText and human origin refused (Blocker 6)", words: "Tak ruszaj", lines: []string{lineReply, `{"type":"user","uuid":"th1","origin":{"kind":"human"},"hookText":true,"promptSource":"typed","message":{"content":"Tak ruszaj"}}`}, want: "a hook's text"},
		{name: "accepted suggestion invalidated by later mid-turn peer (Blocker 6)", words: "Tak ruszaj", lines: []string{lineReply, lineSuggested, lineMidTurnPeer}, want: "did not immediately follow a manager message"},
		{name: "accepted suggestion invalidated by later mid-turn task (Blocker 6)", words: "Tak ruszaj", lines: []string{lineReply, lineSuggested, lineMidTurnTask}, want: "did not immediately follow a manager message"},
		{name: "accepted suggestion with wrong words", words: "start release", lines: []string{lineReply, lineSuggested}, want: `"start release" is not in the user's latest message`},
		{name: "accepted suggestion not reached by walk-back", words: "Tak ruszaj", lines: []string{lineReply, lineSuggested, midTurnLine("ok")}, want: `"Tak ruszaj" is not in the user's latest message`},
		{name: "agy transcript falls back to hand-on card", words: "Tak ruszaj", lines: []string{`{"source":"MODEL","type":"PLANNER_RESPONSE","content":"Start it?"}`, `{"source":"USER","type":"USER_INPUT","content":"Tak ruszaj"}`}, want: "agy transcript provenance cannot be verified"},
		{name: "pasted", words: "Tak", lines: []string{lineTyped, linePasted}, want: "pasted text, not typed"},
		{name: "dev typed", words: "Tak", lines: []string{lineTyped, lineDev}, want: "one dev typed"},
		{name: "outage retry", words: "continue", lines: []string{lineTyped, lineOutage}, want: "one dev typed"},
		{name: "a line of a kind dev doesn't know since", words: "Tak", lines: []string{lineTyped, lineUnknown}, want: "of a kind dev doesn't know"},
		{name: "an unreadable line since", words: "Tak", lines: []string{lineTyped, lineBroken}, want: "can't be read"},
		{name: "a question asked since", words: "Tak", lines: []string{lineTyped, lineAsk}, want: "a question was asked after the user's latest message"},
		{name: "a question dismissed since", words: "Tak", lines: []string{lineTyped, lineAsk, lineTool}, want: "a question was asked after"},
		{name: "a question before the go", words: "Tak", lines: []string{lineAsk, linePick, lineTyped}, uuid: "u1"},
		{name: "part of a word", words: "dzi", lines: []string{lineTyped}, want: `"dzi" is not in the user's latest message`},
		{name: "no words", words: ` „” `, lines: []string{lineTyped}, want: "no words quoted"},
		{name: "an unreadable line before the go", words: "Tak", lines: []string{lineBroken, lineTyped}, uuid: "u1"},
		{name: "a tool's text naming AskUserQuestion", words: "Tak", lines: []string{lineTyped, lineGrep}, uuid: "u1"},
		{name: "words across an image", words: "Tak", lines: []string{lineSplit}, want: `"Tak" is not in the user's latest message`},
		{name: "a tool's input holding a user type", words: "Tak", lines: []string{lineTyped, lineNested}, uuid: "u1"},
		// Under #759 provenance gate, messages with questions beside an order pass dev (manager judges semantics).
		{name: "order with trailing question (#195)", words: "Wpisać wyjątek dla linków", lines: []string{cmdLine("Wpisać wyjątek dla linków do zasad managera w samym dev - ale wtedy w Claude md będzie du9likat ? Mamy w innych sprawach też takie duplikaty ?")}, uuid: "c1"},
		{name: "order with leading questions (#189)", words: "możemy zrównoleglić prace", lines: []string{cmdLine("ale to inne prace nie mogą być robione równolegle? Czy to musi być po kolei coś robione? Teraz mamy więcej użycia agentów Google, więc możemy zrównoleglić prace, które się da zrównoleglić.")}, uuid: "c1"},
		{name: "message ending in question mark passes provenance", words: "Tak", lines: []string{lineQuestion}, uuid: "q2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, err := LatestGo(transcript(t, tc.lines...), tc.words)
			switch {
			case tc.want == "" && (err != nil || g.UUID != tc.uuid):
				t.Errorf("❌ LatestGo = %+v, %v; want %s", g, err, tc.uuid)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want) || !strings.HasSuffix(err.Error(), askAgain)):
				t.Errorf("❌ LatestGo = %+v, %v; want %q", g, err, tc.want)
			}
		})
	}
	partial := filepath.Join(t.TempDir(), "partial.jsonl")
	if err := os.WriteFile(partial, []byte(lineTyped+"\n"+`{"type":"user","origin":{"ki`), 0o600); err != nil {
		t.Fatal(err)
	}
	if g, err := LatestGo(partial, "Tak"); err != nil || g.UUID != "u1" {
		t.Errorf("❌ a last line still being written: %+v, %v", g, err)
	}
	// Verify HasImage and byte offsets are captured for captioned image rows and consecutive human turns (Blocker 1).
	imgLine := `{"type":"user","uuid":"u-img","origin":{"kind":"human"},"promptSource":"typed","message":{"content":[{"type":"image","source":{"type":"base64","data":"AA=="}},{"type":"text","text":"zrób PR z tego"}]}}`
	gImg, err := LatestGo(transcript(t, lineTyped, imgLine), "zrób PR")
	if err != nil {
		t.Fatalf("captioned image LatestGo: %v", err)
	}
	if !gImg.HasImage {
		t.Errorf("gImg.HasImage = false, want true")
	}
	if gImg.PrevHumanOffset != 0 || gImg.Offset <= gImg.PrevHumanOffset {
		t.Errorf("offsets = (prev=%d, cur=%d), want prev=0 and cur>0", gImg.PrevHumanOffset, gImg.Offset)
	}
	gComp, err := LatestGo(transcript(t, lineReply, lineTyped, lineImage), "Tak")
	if err != nil {
		t.Fatalf("companion image LatestGo: %v", err)
	}
	if !gComp.HasImage {
		t.Errorf("gComp.HasImage = false for companion image row, want true")
	}
	if _, err := LatestGo("", "Tak"); err == nil || !strings.Contains(err.Error(), "transcript is unknown") {
		t.Errorf("❌ no transcript: %v", err)
	}
	if _, err := LatestGo(filepath.Join(t.TempDir(), "gone.jsonl"), "Tak"); err == nil {
		t.Error("❌ a missing transcript passed")
	}
}

func TestClaimGo(t *testing.T) {
	b := testBox(t)
	g := Go{UUID: "u1"}
	if err := b.ClaimGo(g); err != nil {
		t.Fatalf("❌ first claim: %v", err)
	}
	if err := b.ClaimGo(g); err == nil || !strings.Contains(err.Error(), "used for a send already") {
		t.Errorf("❌ second claim: %v", err)
	}
	if err := b.UnclaimGo(g); err != nil {
		t.Fatal(err)
	}
	if err := b.ClaimGo(g); err != nil {
		t.Errorf("❌ claim after unclaim: %v", err)
	}
	if err := b.ClaimGo(Go{UUID: "u2"}); err != nil {
		t.Errorf("❌ claim of a newer go: %v", err)
	}
	if err := b.ClaimGo(g); err == nil {
		t.Error("❌ an older go claimed again after a newer one")
	}
	// A command goes once to each boss it names, never as a go too
	for _, tc := range []struct {
		uuid string
		ok   bool
	}{{"c1 boss-a", true}, {"c1 boss-b", true}, {"c1 boss-a", false}, {"c1", false}, {"g1", true}, {"g1 boss-a", false}} {
		if err := b.ClaimGo(Go{UUID: tc.uuid}); (err == nil) != tc.ok {
			t.Errorf("❌ claim %q: %v, want ok=%v", tc.uuid, err, tc.ok)
		}
	}
}

// cmdLine is the user's typed message with text, as Claude Code writes it.
func cmdLine(text string) string {
	b, _ := json.Marshal(text)
	return `{"type":"user","uuid":"c1","timestamp":"2026-11-24T10:03:00.000Z","origin":{"kind":"human"},"promptSource":"typed","message":{"content":` + string(b) + `}}`
}

// midTurnLine is the user's message with text typed while a turn ran, as Claude Code writes it.
func midTurnLine(text string) string {
	b, _ := json.Marshal(text)
	return `{"isSidechain":false,"attachment":{"type":"queued_command","prompt":` + string(b) + `,"commandMode":"prompt","origin":{"kind":"human"}},"type":"attachment","uuid":"m9"}`
}

// Provenance gate for --command: accepts explicit orders (even with questions beside them, #189/#195) and accepted
// suggestions after a manager reply, while enforcing provenance, paste hygiene, and walk-back withdrawals.
func TestLatestCommand(t *testing.T) {
	for _, tc := range []struct {
		name, words, want, uuid, source string
		lines                           []string
	}{
		{name: "a command", words: "start nocworx morning routine", lines: []string{lineReply, cmdLine("Start nocworx morning routine")}, source: SourceTyped},
		{name: "a command with a link's query", words: "zrób PR", lines: []string{cmdLine("zrób PR wg https://x.dev/a?b=1 teraz")}, source: SourceTyped},
		{name: "a command beside a paste", words: "zrób PR", lines: []string{cmdLine("zrób PR <pasted_content id=\"a\">\nczy?\n</pasted_content id=\"a\">")}, source: SourceTyped},
		{name: "order with question before (#189)", words: "zrób PR", lines: []string{cmdLine("czy to głupi pomysł? zrób PR")}, source: SourceTyped},
		{name: "order with question after (#195)", words: "zrób PR", lines: []string{cmdLine("zrób PR, czy mamy duplikaty?")}, source: SourceTyped},
		{name: "accepted suggestion after manager reply", words: "Tak ruszaj", lines: []string{lineReply, lineSuggested}, uuid: "s1", source: SourceSuggestion},
		{name: "accepted suggestion without manager reply", words: "Tak ruszaj", lines: []string{lineSuggested}, want: "did not immediately follow a manager message"},
		{name: "agy transcript falls back to hand-on card", words: "zrób PR", lines: []string{`{"source":"USER","type":"USER_INPUT","content":"zrób PR"}`}, want: "agy transcript provenance cannot be verified"},
		{name: "words not in the message", words: "start the release", lines: []string{cmdLine("zrób PR")}, want: `"start the release" is not in the user's latest message`},
		{name: "an inbox batch since", words: "zrób PR", lines: []string{cmdLine("zrób PR"), linePeer}, want: "another session's"},
		{name: "a plugin since", words: "zrób PR", lines: []string{cmdLine("zrób PR"), linePlugin}, want: "a plugin's prompt"},
		{name: "only pasted", words: "Tak ruszaj", lines: []string{linePasted}, want: "pasted text, not typed"},
		{name: "a command typed mid-turn", words: "Musimy kontynuować wszystkie prace.", lines: []string{cmdLine("zrób PR"), lineTool, lineMidTurn}, uuid: "m1", source: SourceTyped},
		{name: "a peer's batch mid-turn stays unseen", words: "zrób PR", lines: []string{cmdLine("zrób PR"), lineMidTurnPeer, lineMidTurnTask}, source: SourceTyped},
		{name: "a pick after a mid-turn command", words: "Musimy", lines: []string{lineMidTurn, linePick}, want: "a pick, not a typed message"},
		{name: "another message typed later in the turn", words: "zrób PR", lines: []string{cmdLine("zrób PR"), lineTool, lineMidTurn}, source: SourceTyped},
		{name: "a withdrawal typed later in the turn (jednak nie)", words: "zrób PR", lines: []string{cmdLine("zrób PR"), midTurnLine("a może jednak nie?")}, want: "may withdraw it"},
		{name: "review-424 scratch that mid-turn", words: "archive the old notes", lines: []string{cmdLine("Archive the old notes"), midTurnLine("Where are they stored?"), midTurnLine("Scratch that")}, want: "may withdraw it"},
		{name: "review-424 wait em-dash scratch that mid-turn", words: "archive the old notes", lines: []string{cmdLine("Archive the old notes"), midTurnLine("Wait—scratch that.")}, want: "may withdraw it"},
		{name: "review-424 consent challenge PL mid-turn", words: "Zarchiwizuj notatki", lines: []string{cmdLine("Zarchiwizuj notatki"), midTurnLine("Gdzie ja na to pozwoliłem?")}, want: "may withdraw it"},
		{name: "review-424 consent challenge EN mid-turn", words: "archive the old notes", lines: []string{cmdLine("Archive the old notes"), midTurnLine("When did I approve that?")}, want: "may withdraw it"},
		{name: "a later turn's message", words: "zrób PR", lines: []string{cmdLine("zrób PR"), lineTyped}, want: `"zrób PR" is not in the user's latest message`},
		{name: "a question then a mid-turn message", words: "zrób PR", lines: []string{cmdLine("zrób PR"), lineAsk, midTurnLine("ok")}, want: `"zrób PR" is not in the user's latest message`},
		{name: "a dismissed question then a mid-turn message", words: "zrób PR", lines: []string{cmdLine("zrób PR"), lineAsk, lineTool, midTurnLine("ok")}, want: `"zrób PR" is not in`},
		{name: "a question after a mid-turn command", words: "Musimy", lines: []string{lineMidTurn, lineAsk}, want: "a question was asked after"},
		{name: "an unreadable line then a mid-turn message", words: "zrób PR", lines: []string{cmdLine("zrób PR"), lineBroken, midTurnLine("ok")}, want: `"zrób PR" is not in`},
		{name: "an unreadable mid-turn line", words: "zrób PR", lines: []string{cmdLine("zrób PR"), `{"type":"attachment","attachment":{"type":"queued_command","prompt":`}, want: "can't be read"},
		{name: "a withdrawal typed later in the turn", words: "zrób PR", lines: []string{cmdLine("zrób PR"), midTurnLine("Nie, stop.")}, want: "may withdraw it"},
		{name: "a hold typed later in the turn", words: "zrób PR", lines: []string{cmdLine("zrób PR"), midTurnLine("jednak nie, poczekaj z tym")}, want: "may withdraw it"},
		{name: "a mid-turn message of a kind dev doesn't know", words: "zrób PR", lines: []string{cmdLine("zrób PR"), `{"type":"attachment","uuid":"z1","attachment":{"type":"queued_command","prompt":"ls","commandMode":"bash","origin":{"kind":"human"}}}`}, want: "can't be read"},
		{name: "a peer's batch between", words: "zrób PR", lines: []string{cmdLine("zrób PR"), lineMidTurnPeer, midTurnLine("ok")}, source: SourceTyped},
		{name: "a mid-turn message as blocks", words: "zrób PR", lines: []string{`{"type":"attachment","uuid":"c1","attachment":{"type":"queued_command","prompt":[{"type":"text","text":"zrób PR"}],"commandMode":"prompt","origin":{"kind":"human"}}}`}, source: SourceTyped},
		{name: "an inbox batch's turn", words: "zrób PR", lines: []string{cmdLine("zrób PR"), linePeer, lineMidTurn}, want: `"zrób PR" is not in the user's latest message`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, err := LatestCommand(transcript(t, tc.lines...), tc.words)
			switch {
			case tc.want == "" && (err != nil || g.UUID != cmp.Or(tc.uuid, "c1") || (tc.source != "" && g.Source != tc.source)):
				t.Errorf("❌ LatestCommand = %+v, %v; want uuid=%s source=%s", g, err, cmp.Or(tc.uuid, "c1"), tc.source)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want) || !strings.HasPrefix(err.Error(), "--command: ") || !strings.HasSuffix(err.Error(), askAgain)):
				t.Errorf("❌ LatestCommand = %+v, %v; want %q", g, err, tc.want)
			}
		})
	}
	// Linear-time performance test from review-424.md (32 KB punctuation-heavy line must not go quadratic).
	longLine := "Archive the old notes. " + strings.Repeat("Dr. ", 8192) + "Smith"
	p := transcript(t, cmdLine(longLine))
	start := time.Now()
	if g, err := LatestCommand(p, "Archive the old notes"); err != nil || g.UUID != "c1" {
		t.Fatalf("32KB line LatestCommand = %+v, %v", g, err)
	}
	if g, err := LatestGo(p, "Archive the old notes"); err != nil || g.UUID != "c1" {
		t.Fatalf("32KB line LatestGo = %+v, %v", g, err)
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Errorf("32KB punctuation-heavy line took %v, want linear time (<500ms)", elapsed)
	}
}
