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
		{name: "accepted suggestion", words: "Tak", lines: []string{linePick, lineSuggested}, want: `came as "suggestion_accepted", not typed`},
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
		{name: "a question", words: "Tak", lines: []string{lineQuestion}, want: "is a question, not a go"},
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

// A plain command passes as a typed go does.
func TestLatestCommand(t *testing.T) {
	for _, tc := range []struct {
		name, words, want, uuid string
		lines                   []string
	}{
		{name: "a command", words: "start nocworx morning routine", lines: []string{lineReply, cmdLine("Start nocworx morning routine")}},
		{name: "a command with a link's query", words: "zrób PR", lines: []string{cmdLine("zrób PR wg https://x.dev/a?b=1 teraz")}},
		{name: "a command beside a paste", words: "zrób PR", lines: []string{cmdLine("zrób PR <pasted_content id=\"a\">\nczy?\n</pasted_content id=\"a\">")}},
		{name: "an idea asked", words: "dodamy X", lines: []string{cmdLine("a może dodamy X?")}, want: "holds a question, not a plain command"},
		{name: "a question mid-message", words: "zrób PR", lines: []string{cmdLine("czy to głupi pomysł? zrób PR")}},
		{name: "a question before a paste", words: "zrób PR", lines: []string{cmdLine("zrób PR, ok?<pasted_content id=\"a\">\nlog\n</pasted_content id=\"a\"> i dalej")}, want: "holds a question"},
		{name: "a question run into the next sentence", words: "zrób PR", lines: []string{cmdLine("ok?zrób PR")}, want: "holds a question"},
		{name: "a link's encoded query", words: "zrób PR", lines: []string{cmdLine("zrób PR wg https://x.dev/?%71=1")}},
		{name: "a question in brackets", words: "zrób PR", lines: []string{cmdLine("zrób PR (ok?) teraz")}, want: "holds a question"},
		{name: "a question in quotes", words: "zrób PR", lines: []string{cmdLine(`zrób PR "czy?" teraz`)}, want: "holds a question"},
		{name: "a question with ?!", words: "zrób PR", lines: []string{cmdLine("zrób PR?! teraz")}, want: "holds a question"},
		{name: "a full-width question mark", words: "zrób PR", lines: []string{cmdLine("zrób PR？")}, want: "holds a question"},
		{name: "words not in the message", words: "start the release", lines: []string{cmdLine("zrób PR")}, want: `"start the release" is not in the user's latest message`},
		{name: "an inbox batch since", words: "zrób PR", lines: []string{cmdLine("zrób PR"), linePeer}, want: "another session's"},
		{name: "a plugin since", words: "zrób PR", lines: []string{cmdLine("zrób PR"), linePlugin}, want: "a plugin's prompt"},
		{name: "an accepted suggestion", words: "Tak ruszaj", lines: []string{lineSuggested}, want: `came as "suggestion_accepted"`},
		{name: "only pasted", words: "Tak ruszaj", lines: []string{linePasted}, want: "pasted text, not typed"},
		{name: "a command typed mid-turn", words: "Musimy kontynuować wszystkie prace.", lines: []string{cmdLine("zrób PR"), lineTool, lineMidTurn}, uuid: "m1"},
		{name: "a peer's batch mid-turn stays unseen", words: "zrób PR", lines: []string{cmdLine("zrób PR"), lineMidTurnPeer, lineMidTurnTask}},
		{name: "a pick after a mid-turn command", words: "Musimy", lines: []string{lineMidTurn, linePick}, want: "a pick, not a typed message"},
		{name: "another message typed later in the turn", words: "zrób PR", lines: []string{cmdLine("zrób PR"), lineTool, lineMidTurn}},
		{name: "a question typed later in the turn", words: "zrób PR", lines: []string{cmdLine("zrób PR"), midTurnLine("a może jednak nie?")}, want: "may withdraw it"},
		{name: "a later turn's message", words: "zrób PR", lines: []string{cmdLine("zrób PR"), lineTyped}, want: `"zrób PR" is not in the user's latest message`},
		{name: "a question then a mid-turn message", words: "zrób PR", lines: []string{cmdLine("zrób PR"), lineAsk, midTurnLine("ok")}, want: `"zrób PR" is not in the user's latest message`},
		{name: "a dismissed question then a mid-turn message", words: "zrób PR", lines: []string{cmdLine("zrób PR"), lineAsk, lineTool, midTurnLine("ok")}, want: `"zrób PR" is not in`},
		{name: "a question after a mid-turn command", words: "Musimy", lines: []string{lineMidTurn, lineAsk}, want: "a question was asked after"},
		{name: "an unreadable line then a mid-turn message", words: "zrób PR", lines: []string{cmdLine("zrób PR"), lineBroken, midTurnLine("ok")}, want: `"zrób PR" is not in`},
		{name: "an unreadable mid-turn line", words: "zrób PR", lines: []string{cmdLine("zrób PR"), `{"type":"attachment","attachment":{"type":"queued_command","prompt":`}, want: "can't be read"},
		{name: "a withdrawal typed later in the turn", words: "zrób PR", lines: []string{cmdLine("zrób PR"), midTurnLine("Nie, stop.")}, want: "may withdraw it"},
		{name: "a hold typed later in the turn", words: "zrób PR", lines: []string{cmdLine("zrób PR"), midTurnLine("jednak nie, poczekaj z tym")}, want: "may withdraw it"},
		{name: "a mid-turn message of a kind dev doesn't know", words: "zrób PR", lines: []string{cmdLine("zrób PR"), `{"type":"attachment","uuid":"z1","attachment":{"type":"queued_command","prompt":"ls","commandMode":"bash","origin":{"kind":"human"}}}`}, want: "can't be read"},
		{name: "a peer's batch between", words: "zrób PR", lines: []string{cmdLine("zrób PR"), lineMidTurnPeer, midTurnLine("ok")}},
		{name: "a mid-turn message as blocks", words: "zrób PR", lines: []string{`{"type":"attachment","uuid":"c1","attachment":{"type":"queued_command","prompt":[{"type":"text","text":"zrób PR"}],"commandMode":"prompt","origin":{"kind":"human"}}}`}},
		{name: "an inbox batch's turn", words: "zrób PR", lines: []string{cmdLine("zrób PR"), linePeer, lineMidTurn}, want: `"zrób PR" is not in the user's latest message`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, err := LatestCommand(transcript(t, tc.lines...), tc.words)
			switch {
			case tc.want == "" && (err != nil || g.UUID != cmp.Or(tc.uuid, "c1")):
				t.Errorf("❌ LatestCommand = %+v, %v; want %s", g, err, cmp.Or(tc.uuid, "c1"))
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want) || !strings.HasPrefix(err.Error(), "--command: ") || !strings.HasSuffix(err.Error(), askAgain)):
				t.Errorf("❌ LatestCommand = %+v, %v; want %q", g, err, tc.want)
			}
		})
	}
}

// The sentence holding the quoted words decides, for --go and --command alike.
func TestTypedOrder(t *testing.T) {
	const question, condition, doubted = "question, not a", "stand under a condition", "may withdraw it"
	for _, tc := range []struct {
		name, text, words, want string
		newer                   []string // typed later in the turn
	}{
		{name: "an order between questions", text: "And we already have the collection, right? Go ahead then. Will any of it help before the meeting at 11?", words: "Go ahead then"},
		{name: "an order after a question", text: "czy to głupi pomysł? zrób PR", words: "zrób PR"},
		{name: "an order before a question", text: "Zrób PR. Ile to potrwa?", words: "zrób PR"},
		{name: "in lower case", text: "zrób pr z cache. kiedy mamy spotkanie?", words: "zrób pr z cache"},
		{name: "an exclamation", text: "Ruszaj! Kiedy spotkanie?", words: "Ruszaj"},
		{name: "two sentences quoted", text: "Tak. Ruszaj z tym. Kiedy spotkanie?", words: "Tak. Ruszaj z tym."},
		{name: "a link with a query", text: "Zrób PR wg https://x.dev/a?b=1. Kiedy spotkanie?", words: "zrób PR wg https://x.dev/a?b=1"},
		{name: "an abbreviation in the order", text: "Zrób PR, np. z cache CI. Kiedy spotkanie?", words: "np. z cache CI"},
		{name: "a version in the order", text: "Wydaj v0.123.0 dziś. Kiedy spotkanie?", words: "wydaj v0.123.0 dziś"},
		{name: "a question on the next line", text: "Zrób PR\nKiedy spotkanie?", words: "zrób PR"},
		{name: "a question in the next paragraph", text: "zrób PR\n\nkiedy spotkanie?", words: "zrób PR"},
		{name: "a list", text: "- zrób PR\n- kiedy spotkanie?", words: "zrób PR"},
		{name: "a numbered list", text: "1. kiedy spotkanie?\n\n2. zrób PR", words: "zrób PR"},
		{name: "an order over two lines", text: "zrób PR\nz cache CI", words: "zrób PR z cache CI"},
		{name: "a check, not a condition", text: "Check if the tests pass. When is the meeting?", words: "check if the tests pass"},
		{name: "a limit on the order", text: "Zrób PR. Nie wysyłaj nic.", words: "zrób PR"},
		{name: "a newer question", text: "Zrób PR", words: "zrób PR", newer: []string{"Ile to potrwa?"}},
		{name: "newer questions", text: "Zrób PR", words: "zrób PR", newer: []string{"Ile to potrwa?", "And when is the meeting?"}},

		{name: "a newer question beside a paste", text: "Go ahead", words: "go ahead", newer: []string{"When is it? <pasted_content id=\"a\">\nmaybe\n</pasted_content id=\"a\">"}},
		{name: "an order ending in a number", text: "Zrób PR do 8. Kiedy spotkanie?", words: "zrób PR do 8"},
		{name: "a number, then a paragraph", text: "Zrób PR 420.\n\nkiedy spotkanie?", words: "zrób PR 420"},
		{name: "a short question of fact", text: "Zrób PR. A kiedy?", words: "zrób PR"},
		{name: "an order ending in a bracket", text: "Zrób PR (z cache.) Kiedy spotkanie?", words: "zrób PR"},
		{name: "a word of doubt in a link", text: "Zrób PR. Kiedy będzie https://x.dev/first/a gotowe?", words: "zrób PR"},
		{name: "as soon as possible", text: "Release it as soon as possible.", words: "release it"},
		{name: "as soon as possible in Polish", text: "Jak najszybciej zrób PR.", words: "zrób PR"},
		{name: "as I said", text: "Jak mówiłem, zrób PR.", words: "zrób PR"},
		{name: "a bug's description", text: "Fix the crash when the list is empty", words: "fix the crash when the list is empty"},
		{name: "a bug's description in Polish", text: "Napraw błąd, gdy lista jest pusta", words: "napraw błąd, gdy lista jest pusta"},
		{name: "news asked for", text: "Zrób PR i daj znać, jeżeli coś nie działa", words: "zrób PR"},

		{name: "a link's closing question mark", text: "Merge https://x.dev/pr/1?", words: "merge", want: question},
		{name: "a link's full-width question mark", text: "Merge https://x.dev/pr/1？", words: "merge", want: question},
		{name: "an unknown abbreviation", text: "Release it Mon. after the meeting?", words: "release it", want: question},
		{name: "a company's abbreviation", text: "Mam zrobić PR dla sp. z o.o. Kowalski?", words: "zrobić PR", want: question},
		{name: "a date's abbreviation", text: "Wydać wersję z dn. 8 grudnia?", words: "wydać wersję", want: question},
		{name: "an English question without its mark", text: "so, should we go ahead", words: "go ahead", want: question},
		{name: "a maybe without its mark", text: "maybe go ahead", words: "go ahead", want: question},
		{name: "a question without its mark in a list", text: "- czy mam zrobić PR", words: "zrobić PR", want: question},
		{name: "a question split by an image", text: "Should[Image #1]we go ahead", words: "go ahead", want: question},
		{name: "a question over a colon and a blank line", text: "PR zrobić:\n\ndziś?", words: "PR zrobić", want: question},
		{name: "an option of two sentences", text: "Co wolisz?\n- Zrób PR. Dziś.\n- wydaj", words: "dziś", want: question},
		{name: "lettered options", text: "Co wolisz?\na) zrób PR\nb) wydaj", words: "wydaj", want: question},
		{name: "options without markers", text: "Co wolisz?\nzrób PR\nwydaj", words: "wydaj", want: question},
		{name: "options above their question", text: "- zrób PR\n- wydaj\n\nKtóre z nich jest ważniejsze?", words: "wydaj", want: question},
		{name: "a condition with once", text: "Once CI passes, release it.", words: "release it", want: condition},
		{name: "a condition with once after it", text: "Release it once CI passes.", words: "release it", want: condition},
		{name: "a condition with jak", text: "Jak CI przejdzie, wydaj.", words: "wydaj", want: condition},
		{name: "a condition with jak after it", text: "Wydaj, jak CI przejdzie.", words: "wydaj", want: condition},
		{name: "a condition on the next line", text: "Release it\nWhen CI passes", words: "release it", want: condition},
		{name: "a condition as a list's item", text: "- if CI passes:\n  - release it\n- fix docs", words: "release it", want: condition},
		{name: "another one asked", text: "Do the PR. Or the release?", words: "do the PR", want: doubted},
		{name: "another one asked in a list", text: "- zrób PR teraz\n- albo wydaj jutro?", words: "zrób PR teraz", want: doubted},
		{name: "another one asked in Polish", text: "Zrób PR. Czy zrobić wydanie?", words: "zrób PR", want: doubted},
		{name: "without Polish letters", text: "Zrob PR. A moze wydanie?", words: "zrob PR", want: doubted},
		{name: "a mistake asked", text: "Do the PR. Is that a mistake?", words: "do the PR", want: doubted},
		{name: "an approval asked", text: "Go ahead. Is that OK with you?", words: "go ahead", want: doubted},
		{name: "a wait asked", text: "Zrób PR. Czy powinniśmy poczekać?", words: "zrób PR", want: doubted},
		{name: "held after a question", text: "Go ahead. When is the meeting? Please hold.", words: "go ahead", want: doubted},
		{name: "a curly apostrophe", text: "Go ahead. When is the meeting? Don’t send it yet.", words: "go ahead", want: doubted},
		{name: "taken back without a question", text: "Go ahead. No, wait.", words: "go ahead", want: doubted},
		{name: "a condition after it without a question", text: "Release it. But only if CI passes.", words: "release it", want: doubted},
		{name: "a newer question, then another order", text: "Zrób PR", words: "zrób PR", newer: []string{"Kiedy spotkanie?", "Lepiej wydanie"}, want: doubted},
		{name: "a newer no", text: "Zrób PR", words: "zrób PR", newer: []string{"Nie."}, want: doubted},
		{name: "a doubt beside the order, then a newer question", text: "Zrób PR. Lepiej dziś.", words: "zrób PR", newer: []string{"Kiedy spotkanie?"}, want: "is not in the user's latest message"},
		{name: "the hour asked", text: "Zrób PR. O której spotkanie?", words: "zrób PR"},
		{name: "a bug with if", text: "Fix the crash if the list is empty", words: "fix the crash if the list is empty"},
		{name: "an if statement", text: "Add an if statement to the hook", words: "add an if statement to the hook"},
		{name: "enough of it", text: "Mam dość tego błędu, napraw go.", words: "napraw go"},
		{name: "another thing to stop", text: "Release it. Stop the old server.", words: "release it"},

		{name: "a condition asked", text: "Release it. When CI passes, ok?", words: "release it", want: doubted},
		{name: "a condition asked without a comma", text: "Release it. When CI is green?", words: "release it", want: doubted},
		{name: "a condition asked in Polish", text: "Wydaj wersję. Kiedy CI przejdzie?", words: "wydaj wersję", want: doubted},
		{name: "a doubt behind a question of fact", text: "Release it. When is the meeting, and is this safe?", words: "release it", want: doubted},
		{name: "a condition as the answer", text: "Release it. When? Once CI passes.", words: "release it", want: doubted},
		{name: "a condition as the answer in Polish", text: "Wydaj wersję. Kiedy? Jak CI przejdzie.", words: "wydaj wersję", want: doubted},
		{name: "a newer condition asked", text: "Wydaj wersję", words: "wydaj wersję", newer: []string{"Kiedy CI przejdzie, ok?"}, want: doubted},
		{name: "a newer condition", text: "Release it", words: "release it", newer: []string{"once CI passes"}, want: doubted},
		{name: "a condition in its own sentence", text: "Release it. If CI passes.", words: "release it", want: doubted},
		{name: "cancelled", text: "Zrób PR. Czekaj, nie rób tego.", words: "zrób PR", want: doubted},
		{name: "a day's abbreviation", text: "Is it ok to release it Mon. when everyone is off?", words: "release it", want: question},
		{name: "a day's abbreviation in Polish", text: "Planujemy wydać wersję w pon. kiedy CI będzie zielone?", words: "wydać wersję", want: question},
		{name: "a colon before a paste", text: "Do we agree on this:\n<pasted_content id=\"a\">\nx\n</pasted_content id=\"a\">\n\nrelease it\n\nWhen is the meeting?", words: "release it", want: question},
		{name: "a list under a question's item", text: "- Should we do these?\n  - release it\n  - fix docs", words: "release it", want: question},
		{name: "a list under a question and its lead-in", text: "Should we do these? In this order:\n- release it\n- fix docs", words: "release it", want: question},
		{name: "a condition before the words stand again", text: "Release it if CI passes. Tell me when you release it.", words: "release it", want: condition},
		{name: "a prohibition", text: "Should we release it today? Don't release it yet.", words: "release it", want: "says not to"},
		{name: "a prohibition in Polish", text: "Czy v2 jest gotowe? Nie wydawaj v2.", words: "wydawaj v2", want: "says not to"},
		{name: "news asked for after it", text: "Wydaj to. Jak skończysz, daj znać.", words: "wydaj to"},
		{name: "news asked for after it in English", text: "Release it. When done, tell me.", words: "release it"},
		{name: "soon, in its own sentence", text: "Zrób to. Jak najszybciej.", words: "zrób to"},
		{name: "a story above a list", text: "When I opened the app I saw bugs. Fix these:\n- crash in list\n- login", words: "crash in list"},

		{name: "taken back behind a day", text: "Release it on Fri. Wait, no. When is the meeting?", words: "release it on Fri", want: doubted},
		{name: "taken back behind a day, its dot quoted", text: "Release it on Fri. Wait, no.", words: "release it on Fri.", want: doubted},
		{name: "taken back behind a link and a day", text: "Merge https://x.dev/pr/1 on Fri. Wait, no.", words: "merge https://x.dev/pr/1", want: doubted},
		{name: "taken back behind a day in Polish", text: "Wydaj wersję w pon. Jednak nie. O której spotkanie?", words: "wydaj wersję", want: doubted},
		{name: "taken back behind an abbreviation", text: "Zrób testy itd. Jednak nie.", words: "zrób testy", want: doubted},
		{name: "a condition as a list's lead-in", text: "When CI passes:\n- release it", words: "release it", want: condition},
		{name: "an order on a tag", text: "And we already have the collection, right? Then go ahead.", words: "go ahead"},
		{name: "an order on a tag in Polish", text: "Kolekcję już mamy, tak? No to działaj.", words: "działaj"},
		{name: "an order on a tag in Polish, then a question of fact", text: "Kolekcję już mamy, prawda? W takim razie działaj. Kiedy spotkanie?", words: "działaj"},

		{name: "an order on an answer", text: "Is CI green? Then release it.", words: "release it", want: condition},
		{name: "an order on an answer, then last", text: "Is CI green? Release it then.", words: "release it", want: condition},
		{name: "an order on an answer, in that case", text: "Is CI green? In that case release it.", words: "release it", want: condition},
		{name: "an order on an answer in Polish", text: "Czy CI jest zielone? Wtedy wydaj.", words: "wydaj", want: condition},
		{name: "an order on an answer in Polish, no to", text: "CI przeszło? No to wydaj.", words: "wydaj", want: condition},
		{name: "an order on a tagged question", text: "Is CI green, right? Then release it.", words: "release it", want: condition},
		{name: "a condition over a list without a colon", text: "When CI passes\n- release it", words: "release it", want: condition},
		{name: "a condition's sentence over a list", text: "Do these once CI is green.\n- release it\n- tag it", words: "tag it", want: condition},
		{name: "a condition over a list in Polish", text: "Zrób to, gdy CI przejdzie.\n- wydaj v2", words: "wydaj v2", want: condition},
		{name: "cut out of a question", text: "should I go ahead?", words: "go ahead", want: question},
		{name: "cut out of a question before another sentence", text: "Should I go ahead? The meeting is at 11.", words: "go ahead", want: question},
		{name: "a question without its mark", text: "czy mam zrobić PR", words: "zrobić PR", want: question},
		{name: "a question after a comma", text: "Go ahead, will it help?", words: "go ahead", want: question},
		{name: "a question with an abbreviation", text: "Mam zrobić PR, np. dziś?", words: "zrobić PR", want: question},
		{name: "a question with an English abbreviation", text: "Do I go ahead, e.g. Today?", words: "go ahead", want: question},
		{name: "a question with a date", text: "Mam zrobić PR 8. grudnia?", words: "zrobić PR", want: question},
		{name: "a question with dots", text: "Go ahead... or not?", words: "go ahead", want: question},
		{name: "a question ending in a link", text: "Do I merge https://x.dev/pr/1?", words: "merge https://x.dev/pr/1", want: question},
		{name: "a question over lines", text: "Mam\nzrobić PR dziś\nczy jutro?", words: "zrobić PR dziś", want: question},
		{name: "a question around an image", text: "Mam zrobić PR [Image #1] dziś?", words: "zrobić PR", want: question},
		{name: "a bracketed question inside", text: "Do I (really?) go ahead", words: "go ahead", want: question},
		{name: "a list of options", text: "Co wolisz?\n- zrób PR\n- wydaj", words: "wydaj", want: question},
		{name: "a question's sentence quoted along", text: "Dobrze? Zrób PR.", words: "dobrze? zrób PR", want: question},
		{name: "a condition", text: "Jeśli CI przejdzie, wydaj.", words: "wydaj", want: condition},
		{name: "a condition after the order", text: "Release it if CI passes. When is the meeting?", words: "release it", want: condition},
		{name: "a condition over a list", text: "If CI passes:\n- release it\n- tell me", words: "tell me", want: condition},
		{name: "a doubt", text: "Do the PR. Or rather the release?", words: "do the PR", want: doubted},
		{name: "a doubt in Polish", text: "Zrób PR. A może lepiej wydanie?", words: "zrób PR", want: doubted},
		{name: "an order taken back", text: "Zrób PR. Albo jednak nie?", words: "zrób PR", want: doubted},
		{name: "a doubt after one letter", text: "Do X. Or rather Y?", words: "do X", want: question},
		{name: "a tag question", text: "Go ahead. OK?", words: "go ahead", want: doubted},
		{name: "a tag question in Polish", text: "Zrób PR. Dobrze?", words: "zrób PR", want: doubted},
		{name: "an opinion asked", text: "Zrób PR. Co myślisz?", words: "zrób PR", want: doubted},
		{name: "taken back after a question", text: "Go ahead. When is the meeting? No, wait.", words: "go ahead", want: doubted},
		{name: "a better way asked", text: "Go ahead. Would the release be simpler?", words: "go ahead", want: doubted},
		{name: "another order first", text: "Go ahead. Can you do the other one first?", words: "go ahead", want: doubted},
		{name: "too early", text: "Go ahead. Is it too early?", words: "go ahead", want: doubted},
		{name: "safe, in Polish", text: "Zrób PR. Czy to bezpieczne?", words: "zrób PR", want: doubted},
		{name: "another one in Polish", text: "Zrób PR. A nie samo wydanie?", words: "zrób PR", want: doubted},
		{name: "a condition beside a question", text: "Go ahead. Only if CI passes. When is the meeting?", words: "go ahead", want: doubted},
		{name: "asked again", text: "Zrób PR. Zrób PR jeszcze dziś?", words: "zrób PR", want: question},
		{name: "a newer doubt", text: "Zrób X", words: "zrób X", newer: []string{"a może lepiej Y?"}, want: doubted},
		{name: "a newer doubt past a question", text: "Do X", words: "do X", newer: []string{"Or rather Y?", "When is the meeting?"}, want: doubted},
		{name: "a newer question on the order", text: "Zrób PR", words: "zrób PR", newer: []string{"zrób PR? ile to potrwa?"}, want: question},
	} {
		lines := []string{cmdLine(tc.text)}
		for _, n := range tc.newer {
			lines = append(lines, midTurnLine(n))
		}
		path := transcript(t, lines...)
		for flag, latest := range map[string]func(string, string) (Go, error){"--go": LatestGo, "--command": LatestCommand} {
			t.Run(tc.name+" "+flag, func(t *testing.T) {
				g, err := latest(path, tc.words)
				switch {
				case tc.want == "" && (err != nil || g.UUID != "c1" || g.Text != tc.text):
					t.Errorf("❌ %+v, %v; want the order", g, err)
				case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want) || !strings.HasPrefix(err.Error(), flag+": ") || !strings.HasSuffix(err.Error(), askAgain)):
					t.Errorf("❌ %+v, %v; want %q", g, err, tc.want)
				}
			})
		}
	}
}

// A long list is judged at once.
func TestTypedOrderLong(t *testing.T) {
	path := transcript(t, cmdLine("Zrób PR.\n"+strings.Repeat("- popraw jeszcze jeden plik w katalogu cmd\n", 2000)))
	start := time.Now()
	if _, err := LatestCommand(path, "zrób PR"); err != nil || time.Since(start) > 5*time.Second {
		t.Errorf("❌ %v after %s", err, time.Since(start))
	}
}
