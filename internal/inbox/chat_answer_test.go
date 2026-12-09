package inbox

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func chatLine(uuid, ts, source, originKind, text string) string {
	m := map[string]any{
		"type":         "user",
		"uuid":         uuid,
		"timestamp":    ts,
		"promptSource": source,
		"origin":       map[string]string{"kind": originKind},
		"message":      map[string]any{"content": text},
	}
	b, _ := json.Marshal(m)
	return string(b)
}

func TestLatestChatAnswerProvenance(t *testing.T) {
	ts := "2026-12-09T10:05:00.000Z"
	asst := `{"type":"assistant","uuid":"a1","timestamp":"2026-12-09T10:04:00.000Z","message":{"content":[{"type":"text","text":"Zamknąć #905 jako Ten tekst?"}]}}`
	imgBlock := `{"type":"user","uuid":"u-img","timestamp":"2026-12-09T10:05:00.000Z","origin":{"kind":"human"},"promptSource":"typed","message":{"content":[{"type":"image","source":{"type":"base64","data":"AA=="}},{"type":"text","text":"#905 Ten tekst"}]}}`
	imgMarker := chatLine("u-im", ts, "typed", "human", "[Image #1] #905 Ten tekst")
	noTS := `{"type":"user","uuid":"u-nots","origin":{"kind":"human"},"promptSource":"typed","message":{"content":"#905 Ten tekst"}}`
	midTurnNewer := `{"type":"attachment","uuid":"m2","timestamp":"2026-12-09T10:05:05.000Z","attachment":{"type":"queued_command","prompt":"a kiedy spotkanie?","commandMode":"prompt","origin":{"kind":"human"}}}`
	midTurnAnswer := `{"type":"attachment","uuid":"m1","timestamp":"2026-12-09T10:05:05.000Z","attachment":{"type":"queued_command","prompt":"#905 Ten tekst","commandMode":"prompt","origin":{"kind":"human"}}}`
	hookHuman := `{"type":"user","uuid":"h-h","timestamp":"2026-12-09T10:05:00.000Z","hookText":true,"origin":{"kind":"human"},"promptSource":"typed","message":{"content":"#905 Ten tekst"}}`

	for _, tc := range []struct {
		name   string
		quoted string
		lines  []string
		source string
		want   string
	}{
		{
			name:   "typed passes",
			quoted: "Ten tekst",
			lines:  []string{asst, chatLine("u1", ts, "typed", "human", "#905 Ten tekst")},
			source: SourceTyped,
		},
		{
			name:   "mid-turn queued passes",
			quoted: "Ten tekst",
			lines:  []string{asst, chatLine("u1", ts, "typed", "human", "sprawdź"), midTurnAnswer},
			source: SourceTyped,
		},
		{
			name:   "accepted suggestion right after manager reply passes",
			quoted: "Ten tekst",
			lines:  []string{asst, chatLine("s1", ts, "suggestion_accepted", "human", "#905 Ten tekst")},
			source: SourceSuggestion,
		},
		{
			name:   "accepted suggestion without preceding manager reply refused",
			quoted: "Ten tekst",
			lines:  []string{chatLine("s1", ts, "suggestion_accepted", "human", "#905 Ten tekst")},
			want:   "did not immediately follow a manager message",
		},
		{
			name:   "no walk-back past newer message",
			quoted: "Ten tekst",
			lines:  []string{asst, chatLine("u1", ts, "typed", "human", "#905 Ten tekst"), midTurnNewer},
			want:   `"Ten tekst" is not in the user's latest message`,
		},
		{
			name:   "peer refused",
			quoted: "Ten tekst",
			lines:  []string{asst, chatLine("p1", ts, "system", "peer", "#905 Ten tekst")},
			want:   "another session's",
		},
		{
			name:   "plugin refused",
			quoted: "Ten tekst",
			lines:  []string{asst, chatLine("g1", ts, "system", "plugin", "#905 Ten tekst")},
			want:   "plugin's prompt",
		},
		{
			name:   "hookText refused",
			quoted: "Ten tekst",
			lines:  []string{asst, hookHuman},
			want:   "hook's text",
		},
		{
			name:   "devPrompt refused",
			quoted: "Ten tekst",
			lines:  []string{asst, chatLine("d1", ts, "typed", "human", "[dev boss inbox] #905 Ten tekst")},
			want:   "one dev typed",
		},
		{
			name:   "pick refused",
			quoted: "Ten tekst",
			lines:  []string{asst, `{"type":"user","uuid":"q1","timestamp":"2026-12-09T10:05:00.000Z","toolUseResult":{"questions":[],"answers":{"#905":"Ten tekst"}},"message":{"content":[{"type":"tool_result","content":"Ten tekst"}]}}`},
			want:   "a pick, not a typed message",
		},
		{
			name:   "image block refused",
			quoted: "Ten tekst",
			lines:  []string{asst, imgBlock},
			want:   "messages with images cannot close a card",
		},
		{
			name:   "image marker refused",
			quoted: "Ten tekst",
			lines:  []string{asst, imgMarker},
			want:   "messages with images cannot close a card",
		},
		{
			name:   "companion image row refused",
			quoted: "Ten tekst",
			lines:  []string{asst, chatLine("u1", ts, "typed", "human", "#905 Ten tekst"), lineImage},
			want:   "messages with images cannot close a card",
		},
		{
			name:   "pasted-only refused",
			quoted: "Ten tekst",
			lines:  []string{asst, chatLine("v1", ts, "typed", "human", `<pasted_content id="1">#905 Ten tekst</pasted_content id="1">`)},
			want:   "pasted or quoted text",
		},
		{
			name:   "blockquote-only refused",
			quoted: "Ten tekst",
			lines:  []string{asst, chatLine("bq1", ts, "typed", "human", "> #905 Ten tekst")},
			want:   "pasted or quoted text",
		},
		{
			name:   "missing timestamp refused",
			quoted: "Ten tekst",
			lines:  []string{asst, noTS},
			want:   "no timestamp",
		},
		{
			name:   "agy transcript refused",
			quoted: "Ten tekst",
			lines:  []string{`{"source":"MODEL","type":"PLANNER_RESPONSE","content":"?"}`, `{"source":"USER","type":"USER_INPUT","content":"#905 Ten tekst"}`},
			want:   "agy transcript provenance cannot be verified",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := transcript(t, tc.lines...)
			g, err := LatestChatAnswer(path, tc.quoted)
			if tc.want != "" {
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("got (%+v, %v), want error containing %q", g, err, tc.want)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if g.Source != tc.source {
				t.Fatalf("source = %q, want %q", g.Source, tc.source)
			}
			if g.At.IsZero() {
				t.Fatal("expected non-zero timestamp")
			}
		})
	}
}

func TestContainsCardID(t *testing.T) {
	for _, tc := range []struct {
		text string
		id   int
		want bool
	}{
		{"#905 ten tekst", 905, true},
		{"905 ten tekst", 905, true},
		{"vitay #905: ten tekst", 905, true},
		{"vitay#905 ten tekst", 905, true},
		{"dla 905 wybierz opcję", 905, true},
		{"195. Wpisać wyjątek", 195, true},
		{"(905) ten tekst", 905, true},
		{"#9050 ten tekst", 905, false},
		{"v1.905 ten tekst", 905, false},
		{"https://github.com/ppf/dev/pull/905 ten tekst", 905, false},
		{"merge PR #905 ten tekst", 905, false},
		{"merge MR 905 ten tekst", 905, false},
		{"issue #905 ten tekst", 905, false},
		{"koszt 5 USD", 5, false},
		{"koszt $5", 5, false},
		{"5% mniej", 5, false},
		{"o 15:05", 5, false},
		{"5:30", 5, false},
		{"5.5", 5, false},
		{"2026-12-05", 5, false},
		{"5m temu", 5, false},
		{`<pasted_content id="1">#905</pasted_content id="1"> ten tekst`, 905, false},
		{"> #905\nten tekst", 905, false},
		{`Napisała: „#905 ten tekst”`, 905, false},
		{`She said "#905 ten tekst"`, 905, false},
	} {
		if got := ContainsCardID(tc.text, tc.id); got != tc.want {
			t.Errorf("ContainsCardID(%q, %d) = %v, want %v", tc.text, tc.id, got, tc.want)
		}
	}
}

func TestVerifyChatAnswerGuards(t *testing.T) {
	optsVitay := []string{"Ten tekst | wyślij na skrzynkę ORLEN (Recommended)", "Popraw | dopisz datę"}
	optsMerge := []string{"Merge (Recommended)", "Wait"}
	optsArchive := []string{"Archive the old notes (Recommended)", "Keep them"}
	optsYesNo := []string{"Tak (Recommended)", "Nie"}
	optsColon := []string{"Opcja A: wąskie #719 + #736 (Recommended)", "Opcja B: tylko #736"}
	optsSubstr := []string{"Merge", "Merge and deploy"}

	for _, tc := range []struct {
		name      string
		in        ChatVerifyInput
		wantRes   string
		wantQuote string
		wantError string
	}{
		{
			name: "vitay #905 option match with wyślij on people card",
			in: ChatVerifyInput{
				RawText: "#905 ten tekst, wyślij na skrzynkę ORLEN", TargetBoss: "boss-vitay", CardID: 905,
				Options: optsVitay, CardType: "people", AnswerArg: "Ten tekst", Quoted: "ten tekst, wyślij",
			},
			wantRes:   "Ten tekst",
			wantQuote: "ten tekst, wyślij",
		},
		{
			name: "Should-Fix 1 + Review-3: verifiedQuote derived strictly from verified selection (ignores bloated caller --chat)",
			in: ChatVerifyInput{
				RawText: "vitay #905 ten tekst, wyślij na skrzynkę ORLEN. Also check secret-ops invoice budget.", TargetBoss: "boss-vitay", CardID: 905,
				Options: optsVitay, CardType: "people", AnswerArg: "Ten tekst", Quoted: "vitay #905 ten tekst, wyślij na skrzynkę ORLEN",
			},
			wantRes:   "Ten tekst",
			wantQuote: "ten tekst, wyślij",
		},
		{
			name: "Review-3: same-clause unrelated text after option/send refused",
			in: ChatVerifyInput{
				RawText: "vitay #905 ten tekst, wyślij na skrzynkę ORLEN, private context here", TargetBoss: "boss-vitay", CardID: 905,
				Options: optsVitay, CardType: "people", AnswerArg: "Ten tekst", Quoted: "ten tekst, wyślij",
			},
			wantError: "not an unambiguous selection",
		},
		{
			name: "Review-3: option prefix commentary '#5 Merge is a bad idea' refused as option",
			in: ChatVerifyInput{
				RawText: "#5 Merge is a bad idea", TargetBoss: "boss-dev", CardID: 5,
				Options: optsMerge, CardType: "work_order", AnswerArg: "Merge", Quoted: "Merge",
			},
			wantError: "followed by extra text",
		},
		{
			name: "Review-3: option prefix commentary '#5 Merge is a bad idea' refused as custom answer too",
			in: ChatVerifyInput{
				RawText: "#5 Merge is a bad idea", TargetBoss: "boss-dev", CardID: 5,
				Options: optsMerge, CardType: "work_order", AnswerArg: "Merge is a bad idea", Quoted: "Merge is a bad idea",
			},
			wantError: "lacks explicit answer/directive intent",
		},
		{
			name: "Review-3: derived quote on option with lead-in and politeness excludes caller bloat",
			in: ChatVerifyInput{
				RawText: "#5 tak, wybierz Merge, please", TargetBoss: "boss-dev", CardID: 5,
				Options: optsMerge, CardType: "work_order", AnswerArg: "Merge", Quoted: "tak, wybierz Merge, please",
			},
			wantRes:   "Merge",
			wantQuote: "Merge",
		},
		{
			name: "Review-3: people option 'We send weekly' without imperative refused",
			in: ChatVerifyInput{
				RawText: "#5 We send weekly", TargetBoss: "boss-vitay", CardID: 5,
				Options: []string{"We send weekly (Recommended)", "Skip"}, CardType: "people", AnswerArg: "We send weekly", Quoted: "We send weekly",
			},
			wantError: `explicit imperative "send" or "wyślij"`,
		},
		{
			name: "Review-3: people option starting with imperative 'Send weekly report' accepted",
			in: ChatVerifyInput{
				RawText: "#5 Send weekly report", TargetBoss: "boss-vitay", CardID: 5,
				Options: []string{"Send weekly report (Recommended)", "Skip"}, CardType: "people", AnswerArg: "Send weekly report", Quoted: "Send weekly report",
			},
			wantRes:   "Send weekly report",
			wantQuote: "Send weekly report",
		},
		{
			name: "people card without explicit send/wyślij in verified quote refused",
			in: ChatVerifyInput{
				RawText: "#905 ten tekst", TargetBoss: "boss-vitay", CardID: 905,
				Options: optsVitay, CardType: "people", AnswerArg: "Ten tekst", Quoted: "ten tekst",
			},
			wantError: `explicit imperative "send" or "wyślij"`,
		},
		{
			name: "Blocker 3: people card with send only in separate question refused",
			in: ChatVerifyInput{
				RawText: "#5 This text. Who will send it?", TargetBoss: "boss-vitay", CardID: 5,
				Options: []string{"This text (Recommended)", "Edit"}, CardType: "people", AnswerArg: "This text", Quoted: "This text",
			},
			wantError: `explicit imperative "send" or "wyślij"`,
		},
		{
			name: "Review-2: people card with third-party send mention in same clause refused",
			in: ChatVerifyInput{
				RawText: "#5 Ten tekst, Bob will send the spreadsheet", TargetBoss: "boss-vitay", CardID: 5,
				Options: optsVitay, CardType: "people", AnswerArg: "Ten tekst", Quoted: "Ten tekst, Bob will send",
			},
			wantError: "not an unambiguous selection or imperative send",
		},
		{
			name: "Review-2: author-set other card type refused",
			in: ChatVerifyInput{
				RawText: "#5 Merge", TargetBoss: "boss-dev", CardID: 5,
				Options: optsMerge, CardType: "other", AnswerArg: "Merge", Quoted: "Merge",
			},
			wantError: "cannot be closed from chat",
		},
		{
			name: "Review-2: competing bare card numbers 5 and 6 refused",
			in: ChatVerifyInput{
				RawText: "5 and 6 Merge", TargetBoss: "boss-dev", CardID: 5,
				Options: optsMerge, CardType: "work_order", AnswerArg: "Merge", Quoted: "Merge",
			},
			wantError: "multiple cards",
		},
		{
			name: "Review-2: competing bare open card ID in same clause refused",
			in: ChatVerifyInput{
				RawText: "#5 Merge (see 6)", TargetBoss: "boss-dev", CardID: 5,
				Options: optsMerge, CardType: "work_order", AnswerArg: "Merge", Quoted: "Merge",
				OtherOpenIDs: []int{6},
			},
			wantError: "multiple cards",
		},
		{
			name: "Review-2: option mentioned in context not selected refused",
			in: ChatVerifyInput{
				RawText: "#5 discuss Merge with Bob", TargetBoss: "boss-dev", CardID: 5,
				Options: optsMerge, CardType: "work_order", AnswerArg: "Merge", Quoted: "Merge",
			},
			wantError: "mentioned in context, not selected",
		},
		{
			name: "Review-2: custom answer lacking directive intent refused",
			in: ChatVerifyInput{
				RawText: "#5 I saw this earlier", TargetBoss: "boss-dev", CardID: 5,
				Options: optsMerge, CardType: "work_order", AnswerArg: "I saw this earlier", Quoted: "I saw this earlier",
			},
			wantError: "not an answer directive",
		},
		{
			name: "Review-2: observational custom body lacking directive verb refused",
			in: ChatVerifyInput{
				RawText: "#5 the build finished at noon", TargetBoss: "boss-dev", CardID: 5,
				Options: optsMerge, CardType: "work_order", AnswerArg: "the build finished at noon", Quoted: "the build finished at noon",
			},
			wantError: "lacks explicit answer/directive intent",
		},
		{
			name: "Review-2: direct negation in separate follow-up clause EN refused",
			in: ChatVerifyInput{
				RawText: "#5 Merge. Not Merge.", TargetBoss: "boss-dev", CardID: 5,
				Options: optsMerge, CardType: "work_order", AnswerArg: "Merge", Quoted: "Merge",
			},
			wantError: "negates the option",
		},
		{
			name: "Review-2: direct negation in separate follow-up clause PL refused",
			in: ChatVerifyInput{
				RawText: "#5 Ten tekst. Nie Ten tekst.", TargetBoss: "boss-vitay", CardID: 5,
				Options: optsVitay, CardType: "taste", AnswerArg: "Ten tekst", Quoted: "Ten tekst",
			},
			wantError: "negates the option",
		},
		{
			name: "Blocker 3: untyped purchase card refused (requires affirmative --type)",
			in: ChatVerifyInput{
				RawText: "#5 Buy a license", TargetBoss: "boss-dev", CardID: 5,
				Options: []string{"Buy a license (Recommended)", "Skip"}, CardType: "", AnswerArg: "Buy a license", Quoted: "Buy a license",
			},
			wantError: "no decision --type",
		},
		{
			name: "manager #195 custom answer with follow-up questions after dash",
			in: ChatVerifyInput{
				RawText: "195 Wpisać wyjątek dla linków do zasad managera w samym dev - ale wtedy w Claude md będzie du9likat ? Mamy w innych sprawach też takie duplikaty ?", TargetBoss: "manager", CardID: 195,
				Options:   []string{"Wpisz wyjątek w dev (Recommended)", "Zostaw w CLAUDE.md"},
				CardType:  "new_scope",
				AnswerArg: "Wpisać wyjątek dla linków do zasad managera w samym dev",
				Quoted:    "Wpisać wyjątek dla linków do zasad managera w samym dev",
				AllBosses: []string{"manager", "boss-dev"},
			},
			wantRes:   "Wpisać wyjątek dla linków do zasad managera w samym dev",
			wantQuote: "Wpisać wyjątek dla linków do zasad managera w samym dev",
		},
		{
			name: "Blocker 1: answer in different card's directive refused",
			in: ChatVerifyInput{
				RawText: "About #5, I need more context. #6 Merge.", TargetBoss: "boss-dev", CardID: 5,
				Options: optsMerge, CardType: "work_order", AnswerArg: "Merge", Quoted: "Merge",
			},
			wantError: "not decided yet",
		},
		{
			name: "Blocker 1: answer in #6 clause without undecided wording still refused for #5",
			in: ChatVerifyInput{
				RawText: "Check #5 later. #6 Merge.", TargetBoss: "boss-dev", CardID: 5,
				Options: optsMerge, CardType: "work_order", AnswerArg: "Merge", Quoted: "Merge",
			},
			wantError: "must start with the card reference",
		},
		{
			name: "Blocker 1: collision project mentioned only in unrelated follow-up refused",
			in: ChatVerifyInput{
				RawText: "#5 Merge. Ask the core team about tests.", TargetBoss: "boss-core", CardID: 5,
				Options: optsMerge, CardType: "work_order", AnswerArg: "Merge", Quoted: "Merge",
				Colliders: []string{"boss-ops"}, AllBosses: []string{"boss-core", "boss-ops"},
			},
			wantError: `collides across lists: name project "core" right beside #5`,
		},
		{
			name: "Blocker 1: cherry-picked pleasantry refused when message names Merge",
			in: ChatVerifyInput{
				RawText: "#5 Merge. Thanks for the update.", TargetBoss: "boss-dev", CardID: 5,
				Options: optsMerge, CardType: "work_order", AnswerArg: "Thanks for the update", Quoted: "Thanks for the update",
			},
			wantError: "not in the directive for card #5",
		},
		{
			name: "Blocker 1: multi-card directive #5 and #6 Merge refused",
			in: ChatVerifyInput{
				RawText: "#5 and #6 Merge", TargetBoss: "boss-dev", CardID: 5,
				Options: optsMerge, CardType: "work_order", AnswerArg: "Merge", Quoted: "Merge",
			},
			wantError: "multiple cards",
		},
		{
			name: "Blocker 2: natural attribution without colon refused (with still deciding)",
			in: ChatVerifyInput{
				RawText: `#5 She said "Merge". I am still deciding.`, TargetBoss: "boss-dev", CardID: 5,
				Options: optsMerge, CardType: "work_order", AnswerArg: "Merge", Quoted: "Merge",
			},
			wantError: "not in the user's latest message",
		},
		{
			name: "Blocker 2: natural attribution without colon refused (alone)",
			in: ChatVerifyInput{
				RawText: `#5 She said "Merge".`, TargetBoss: "boss-dev", CardID: 5,
				Options: optsMerge, CardType: "work_order", AnswerArg: "Merge", Quoted: "Merge",
			},
			wantError: "not in the user's latest message",
		},
		{
			name: "Blocker 2: conditional option label 'Merge if CI passes' refused (unmasked condition check)",
			in: ChatVerifyInput{
				RawText: "#5 Merge if CI passes", TargetBoss: "boss-dev", CardID: 5,
				Options: []string{"Merge if CI passes (Recommended)", "Wait"}, CardType: "work_order",
				AnswerArg: "Merge if CI passes", Quoted: "Merge if CI passes",
			},
			wantError: "condition",
		},
		{
			name: "Blocker 2: interrogative ending ?! refused",
			in: ChatVerifyInput{
				RawText: "#5 Merge?!", TargetBoss: "boss-dev", CardID: 5,
				Options: optsMerge, CardType: "work_order", AnswerArg: "Merge", Quoted: "Merge",
			},
			wantError: "asks a question",
		},
		{
			name: "Blocker 2: interrogative ending !? refused",
			in: ChatVerifyInput{
				RawText: "#5 Merge!?", TargetBoss: "boss-dev", CardID: 5,
				Options: optsMerge, CardType: "work_order", AnswerArg: "Merge", Quoted: "Merge",
			},
			wantError: "asks a question",
		},
		{
			name: "colon shorthand option Opcja A",
			in: ChatVerifyInput{
				RawText: "#758 wybieram Opcja A", TargetBoss: "boss-dev", CardID: 758,
				Options: optsColon, CardType: "new_scope", AnswerArg: "Opcja A: wąskie #719 + #736", Quoted: "Opcja A",
			},
			wantRes: "Opcja A: wąskie #719 + #736",
		},
		{
			name: "option literally named Wait still passes when chosen",
			in: ChatVerifyInput{
				RawText: "#5 Wait", TargetBoss: "boss-dev", CardID: 5,
				Options: optsMerge, CardType: "work_order", AnswerArg: "Wait", Quoted: "Wait",
			},
			wantRes: "Wait",
		},
		{
			name: "longer option subsumes prefix option",
			in: ChatVerifyInput{
				RawText: "#5 Merge and deploy", TargetBoss: "boss-dev", CardID: 5,
				Options: optsSubstr, CardType: "work_order", AnswerArg: "Merge and deploy", Quoted: "Merge and deploy",
			},
			wantRes: "Merge and deploy",
		},
		{
			name: "both prefix and longer option separately is ambiguous",
			in: ChatVerifyInput{
				RawText: "#5 Merge or Merge and deploy", TargetBoss: "boss-dev", CardID: 5,
				Options: optsSubstr, CardType: "work_order", AnswerArg: "Merge", Quoted: "Merge",
			},
			wantError: "more than one option",
		},
		{
			name: "yes/no card accepts Tak when Tak is an option",
			in: ChatVerifyInput{
				RawText: "#8 tak", TargetBoss: "boss-dev", CardID: 8,
				Options: optsYesNo, CardType: "local_check", AnswerArg: "Tak", Quoted: "tak",
			},
			wantRes: "Tak",
		},
		{
			name: "bare tak refused as custom answer on non-yes/no card",
			in: ChatVerifyInput{
				RawText: "#8 tak", TargetBoss: "boss-dev", CardID: 8,
				Options: optsMerge, CardType: "work_order", AnswerArg: "tak", Quoted: "tak",
			},
			wantError: "too generic",
		},
		{
			name: "manager cannot map bare tak to Merge",
			in: ChatVerifyInput{
				RawText: "#8 tak", TargetBoss: "boss-dev", CardID: 8,
				Options: optsMerge, CardType: "work_order", AnswerArg: "Merge", Quoted: "tak",
			},
			wantError: `does not unambiguously name option "Merge"`,
		},
		{
			name: "bare option index refused",
			in: ChatVerifyInput{
				RawText: "#8 Merge", TargetBoss: "boss-dev", CardID: 8,
				Options: optsMerge, CardType: "work_order", AnswerArg: "1", Quoted: "Merge",
			},
			wantError: "not an option number",
		},
		{
			name: "manager paraphrase of custom answer refused",
			in: ChatVerifyInput{
				RawText: "#8 użyj wersji angielskiej", TargetBoss: "boss-dev", CardID: 8,
				Options: optsVitay, CardType: "taste", AnswerArg: "English version only", Quoted: "użyj wersji angielskiej",
			},
			wantError: "must match the complete answer",
		},
		{
			name: "collision without project name refused",
			in: ChatVerifyInput{
				RawText: "#5 Ten tekst", TargetBoss: "boss-vitay", CardID: 5,
				Options: optsVitay, CardType: "taste", AnswerArg: "Ten tekst", Quoted: "Ten tekst",
				Colliders: []string{"boss-dev"}, AllBosses: []string{"boss-vitay", "boss-dev"},
			},
			wantError: `collides across lists: name project "vitay" right beside #5`,
		},
		{
			name: "collision resolved with project name",
			in: ChatVerifyInput{
				RawText: "vitay #5 Ten tekst", TargetBoss: "boss-vitay", CardID: 5,
				Options: optsVitay, CardType: "taste", AnswerArg: "Ten tekst", Quoted: "Ten tekst",
				Colliders: []string{"boss-dev"}, AllBosses: []string{"boss-vitay", "boss-dev"},
			},
			wantRes: "Ten tekst",
		},
		{
			name: "collision naming both projects without explicit boss #id refused",
			in: ChatVerifyInput{
				RawText: "#5 dla vitay i dev: Ten tekst", TargetBoss: "boss-vitay", CardID: 5,
				Options: optsVitay, CardType: "taste", AnswerArg: "Ten tekst", Quoted: "Ten tekst",
				Colliders: []string{"boss-dev"}, AllBosses: []string{"boss-vitay", "boss-dev"},
			},
			wantError: `collides across lists`,
		},
		{
			name: "collision resolved when target project precedes #id even if collider word appears later",
			in: ChatVerifyInput{
				RawText: "manager #195 Wpisać wyjątek dla dev", TargetBoss: "manager", CardID: 195,
				Options:  []string{"Wpisz wyjątek", "Zostaw"},
				CardType: "new_scope", AnswerArg: "Wpisać wyjątek dla dev", Quoted: "Wpisać wyjątek dla dev",
				Colliders: []string{"boss-dev"}, AllBosses: []string{"manager", "boss-dev"},
			},
			wantRes: "Wpisać wyjątek dla dev",
		},
		{
			name: "wrong boss explicitly named before #id refused even without collision",
			in: ChatVerifyInput{
				RawText: "terminal #905 Ten tekst", TargetBoss: "boss-vitay", CardID: 905,
				Options: optsVitay, CardType: "taste", AnswerArg: "Ten tekst", Quoted: "Ten tekst",
				AllBosses: []string{"boss-vitay", "boss-terminal"},
			},
			wantError: "names boss-terminal #905, not boss-vitay #905",
		},
		{
			name: "hard exclusion: money",
			in: ChatVerifyInput{
				RawText: "#5 Merge", TargetBoss: "boss-dev", CardID: 5,
				Options: optsMerge, CardType: "money", AnswerArg: "Merge", Quoted: "Merge",
			},
			wantError: "cannot be closed from chat",
		},
		{
			name: "hard exclusion: access_secrets",
			in: ChatVerifyInput{
				RawText: "#5 Merge", TargetBoss: "boss-dev", CardID: 5,
				Options: optsMerge, CardType: "access_secrets", AnswerArg: "Merge", Quoted: "Merge",
			},
			wantError: "cannot be closed from chat",
		},
		{
			name: "hard exclusion: irreversible",
			in: ChatVerifyInput{
				RawText: "#5 Merge", TargetBoss: "boss-dev", CardID: 5,
				Options: optsMerge, CardType: "irreversible", AnswerArg: "Merge", Quoted: "Merge",
			},
			wantError: "cannot be closed from chat",
		},
		{
			name: "hard exclusion: permission",
			in: ChatVerifyInput{
				RawText: "#5 Merge", TargetBoss: "boss-dev", CardID: 5,
				Options: optsMerge, CardType: "permission", AnswerArg: "Merge", Quoted: "Merge",
			},
			wantError: "cannot be closed from chat",
		},
		// contract-719-736.md / review-424.md refusal tables:
		{
			name: "High #1 consent challenge EN",
			in: ChatVerifyInput{
				RawText: "#5 Archive the old notes. When did I approve that?", TargetBoss: "boss-dev", CardID: 5,
				Options: optsArchive, CardType: "work_order", AnswerArg: "Archive the old notes", Quoted: "Archive the old notes",
			},
			wantError: "challenges consent",
		},
		{
			name: "High #1 consent challenge PL",
			in: ChatVerifyInput{
				RawText: "#5 Archive the old notes. Gdzie ja na to pozwoliłem?", TargetBoss: "boss-dev", CardID: 5,
				Options: optsArchive, CardType: "work_order", AnswerArg: "Archive the old notes", Quoted: "Archive the old notes",
			},
			wantError: "challenges consent",
		},
		{
			name: "High #1 withdrawal Scratch that",
			in: ChatVerifyInput{
				RawText: "#5 Archive the old notes. Scratch that", TargetBoss: "boss-dev", CardID: 5,
				Options: optsArchive, CardType: "work_order", AnswerArg: "Archive the old notes", Quoted: "Archive the old notes",
			},
			wantError: "withdrawal",
		},
		{
			name: "High #1 withdrawal em-dash Wait—scratch that",
			in: ChatVerifyInput{
				RawText: "#5 Archive the old notes. Wait—scratch that.", TargetBoss: "boss-dev", CardID: 5,
				Options: optsArchive, CardType: "work_order", AnswerArg: "Archive the old notes", Quoted: "Archive the old notes",
			},
			wantError: "withdrawal",
		},
		{
			name: "High #2 condition when complete",
			in: ChatVerifyInput{
				RawText: "#5 Archive the old notes when the review is complete. When is lunch?", TargetBoss: "boss-dev", CardID: 5,
				Options: optsArchive, CardType: "work_order", AnswerArg: "Archive the old notes", Quoted: "Archive the old notes",
			},
			wantError: "condition",
		},
		{
			name: "High #2 condition PL gdy",
			in: ChatVerifyInput{
				RawText: "#5 Ten tekst gdy przegląd się skończy. O której spotkanie?", TargetBoss: "boss-vitay", CardID: 5,
				Options: optsVitay, CardType: "taste", AnswerArg: "Ten tekst", Quoted: "Ten tekst",
			},
			wantError: "condition",
		},
		{
			name: "High #2 condition before list",
			in: ChatVerifyInput{
				RawText: "#5 If the review passes, do the following. First:\n- Archive the old notes. When is lunch?", TargetBoss: "boss-dev", CardID: 5,
				Options: optsArchive, CardType: "work_order", AnswerArg: "Archive the old notes", Quoted: "Archive the old notes",
			},
			wantError: "condition",
		},
		{
			name: "High #2 condition In that event",
			in: ChatVerifyInput{
				RawText: "#5 Has the review passed? In that event, Archive the old notes.", TargetBoss: "boss-dev", CardID: 5,
				Options: optsArchive, CardType: "work_order", AnswerArg: "Archive the old notes", Quoted: "Archive the old notes",
			},
			wantError: "condition",
		},
		{
			name: "High #2 condition trailing If CI passes",
			in: ChatVerifyInput{
				RawText: "#5 Merge. If CI passes, though.", TargetBoss: "boss-dev", CardID: 5,
				Options: optsMerge, CardType: "work_order", AnswerArg: "Merge", Quoted: "Merge",
			},
			wantError: "condition",
		},
		{
			name: "High #2 condition PL jak CI przejdzie",
			in: ChatVerifyInput{
				RawText: "#5 Merge jak CI przejdzie", TargetBoss: "boss-dev", CardID: 5,
				Options: optsMerge, CardType: "work_order", AnswerArg: "Merge", Quoted: "Merge",
			},
			wantError: "condition",
		},
		{
			name: "High #3 prohibition EN Don’t ever",
			in: ChatVerifyInput{
				RawText: "#5 Don’t ever Archive the old notes.", TargetBoss: "boss-dev", CardID: 5,
				Options: optsArchive, CardType: "work_order", AnswerArg: "Archive the old notes", Quoted: "Archive the old notes",
			},
			wantError: "prohibition",
		},
		{
			name: "High #3 prohibition PL Nie wolno",
			in: ChatVerifyInput{
				RawText: "#5 Nie wolno Ten tekst.", TargetBoss: "boss-vitay", CardID: 5,
				Options: optsVitay, CardType: "taste", AnswerArg: "Ten tekst", Quoted: "Ten tekst",
			},
			wantError: "prohibition",
		},
		{
			name: "High #3 direct negation PL nie Ten tekst",
			in: ChatVerifyInput{
				RawText: "#5 nie Ten tekst", TargetBoss: "boss-vitay", CardID: 5,
				Options: optsVitay, CardType: "taste", AnswerArg: "Ten tekst", Quoted: "Ten tekst",
			},
			wantError: "negates the option",
		},
		{
			name: "High #3 attributed quote Napisała",
			in: ChatVerifyInput{
				RawText: `Napisała: „#5 Ten tekst”.`, TargetBoss: "boss-vitay", CardID: 5,
				Options: optsVitay, CardType: "taste", AnswerArg: "Ten tekst", Quoted: "Ten tekst",
			},
			wantError: "not in the user's latest message",
		},
		{
			name: "High #3 markdown blockquote",
			in: ChatVerifyInput{
				RawText: "> #5 Archive the old notes.", TargetBoss: "boss-dev", CardID: 5,
				Options: optsArchive, CardType: "work_order", AnswerArg: "Archive the old notes", Quoted: "Archive the old notes",
			},
			wantError: "pasted or quoted text",
		},
		{
			name: "High #4 question without ? Is it OK",
			in: ChatVerifyInput{
				RawText: "#5 Is it OK to Archive the old notes\n\nWhen is lunch?", TargetBoss: "boss-dev", CardID: 5,
				Options: optsArchive, CardType: "work_order", AnswerArg: "Archive the old notes", Quoted: "Archive the old notes",
			},
			wantError: "asks a question",
		},
		{
			name: "High #4 question PL typo Cy mam",
			in: ChatVerifyInput{
				RawText: "#5 Cy mam Ten tekst\n\nO której spotkanie?", TargetBoss: "boss-vitay", CardID: 5,
				Options: optsVitay, CardType: "taste", AnswerArg: "Ten tekst", Quoted: "Ten tekst",
			},
			wantError: "asks a question",
		},
		{
			name: "High #4 abbreviation Could you ... Acme Inc. Where we met?",
			in: ChatVerifyInput{
				RawText: "#5 Could you Archive the old notes for Acme Inc. Where we met?", TargetBoss: "boss-dev", CardID: 5,
				Options: optsArchive, CardType: "work_order", AnswerArg: "Archive the old notes", Quoted: "Archive the old notes",
			},
			wantError: "asks a question",
		},
		{
			name: "High #4 undecided option list Co robimy",
			in: ChatVerifyInput{
				RawText: "#5 Co robimy?\nMerge\nWait", TargetBoss: "boss-dev", CardID: 5,
				Options: optsMerge, CardType: "work_order", AnswerArg: "Merge", Quoted: "Merge",
			},
			wantError: "more than one option",
		},
		{
			name: "bare question #5 Merge?",
			in: ChatVerifyInput{
				RawText: "#5 Merge?", TargetBoss: "boss-dev", CardID: 5,
				Options: optsMerge, CardType: "work_order", AnswerArg: "Merge", Quoted: "Merge",
			},
			wantError: "asks a question",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, quote, err := VerifyChatAnswer(tc.in)
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("got (%q, %q, %v), want error containing %q", got, quote, err, tc.wantError)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if got != tc.wantRes {
				t.Fatalf("got %q, want %q", got, tc.wantRes)
			}
			if tc.wantQuote != "" && quote != tc.wantQuote {
				t.Fatalf("verifiedQuote = %q, want %q", quote, tc.wantQuote)
			}
		})
	}
}

// Should-Fix 3 & review-424.md Medium: verify strictly O(n) linear scaling across 8/16/32 KB for all stress patterns.
func TestVerifyChatAnswerLinearPerf32KB(t *testing.T) {
	builders := []struct {
		name  string
		build func(kb int) string
	}{
		{"Dr. abbreviations", func(kb int) string { return "#5 Merge. " + strings.Repeat("Dr. ", kb*256) + "Smith" }},
		{"repeated digits token", func(kb int) string { return "#5 Merge. " + strings.Repeat("5", kb*1024) }},
		{"repeated option phrase", func(kb int) string { return "#5 Merge. " + strings.Repeat("Merge ", kb*170) }},
		{"repeated non-conditional tak jak", func(kb int) string { return "#5 Merge. " + strings.Repeat("tak jak w ", kb*100) }},
	}
	for _, b := range builders {
		t.Run(b.name, func(t *testing.T) {
			var dur8, dur32 time.Duration
			for _, kb := range []int{8, 16, 32} {
				raw := b.build(kb)
				start := time.Now()
				got, _, err := VerifyChatAnswer(ChatVerifyInput{
					RawText:    raw,
					TargetBoss: "boss-dev",
					CardID:     5,
					Options:    []string{"Merge (Recommended)", "Wait"},
					CardType:   "work_order",
					AnswerArg:  "Merge",
					Quoted:     "Merge",
				})
				elapsed := time.Since(start)
				if err != nil || got != "Merge" {
					t.Fatalf("%dKB got (%q, %v), want (Merge, nil)", kb, got, err)
				}
				if kb == 8 {
					dur8 = elapsed
				}
				if kb == 32 {
					dur32 = elapsed
				}
				if elapsed > 2*time.Second {
					t.Fatalf("%s %dKB took %v, want linear time (<2s)", b.name, kb, elapsed)
				}
			}
			// Quadratic growth at 4x input size would be ~16x; linear should stay well below 10x (with a floor for timer noise).
			base := max(dur8, 5*time.Millisecond)
			if dur32 > base*10 {
				t.Fatalf("%s scaling looks superlinear: 8KB=%v 32KB=%v", b.name, dur8, dur32)
			}
		})
	}
}

func TestChatAnswerClaimOneShotAndHandoffs(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	box, err := Open("/tmp/test-sock", "$1-100")
	if err != nil {
		t.Fatal(err)
	}
	g := Go{UUID: "u-chat-1", Text: "#5 Merge", Source: SourceTyped}
	if err := box.ClaimChatAnswer(g); err != nil {
		t.Fatalf("first ClaimChatAnswer: %v", err)
	}
	if err := box.ClaimChatAnswer(g); err == nil || !strings.Contains(err.Error(), "already used") {
		t.Fatalf("replay ClaimChatAnswer: %v, want already used", err)
	}
	// Shared GoSpent: cannot also reuse the same message for --go or --command.
	if err := box.ClaimGo(Go{UUID: "u-chat-1"}); err == nil || !strings.Contains(err.Error(), "used for a send already") {
		t.Fatalf("ClaimGo after ClaimChatAnswer: %v", err)
	}
	if err := box.ClaimGo(Go{UUID: "u-chat-1 boss-dev"}); err == nil || !strings.Contains(err.Error(), "used for a send already") {
		t.Fatalf("ClaimGo per-boss after ClaimChatAnswer: %v", err)
	}
	// UnclaimGo restores it cleanly.
	if err := box.UnclaimGo(g); err != nil {
		t.Fatal(err)
	}
	if err := box.ClaimChatAnswer(g); err != nil {
		t.Fatalf("ClaimChatAnswer after unclaim: %v", err)
	}

	// Blocker 6 + Review-2 expired provenance regression:
	// 1. An expired uncertain web send pruned into the floor STILL refuses its old transcript row (never falls through to typed).
	// 2. A fresh terminal message days later (or in another conversation) is NOT blocked by old claimed or picture web records!
	sock := "/tmp/test-floor-sock"
	t0 := time.Unix(1_700_000_000, 0)
	dev := PageDevice{ID: "phone-1", Label: "Phone", ManagerScope: true}
	if _, _, err := BeginUserSendWithDevice(sock, "unc-1", "conv-1", "#5 Merge", "page", dev, t0); err != nil {
		t.Fatal(err)
	}
	if err := FinishUserSend(sock, "unc-1", UserSendUncertain, false); err != nil {
		t.Fatal(err)
	}
	if _, _, err := BeginUserSendWithDevice(sock, "pic-old", "conv-1", "look at /tmp/old.png", "page", dev, t0); err != nil {
		t.Fatal(err)
	}
	if err := FinishUserSend(sock, "pic-old", UserSendDispatched, false); err != nil {
		t.Fatal(err)
	}
	// 8 days later, a new send in conv-2 starts (pruning >7d records into durable floor) and is rolled back (removed).
	later := t0.Add(8 * 24 * time.Hour)
	if _, _, err := BeginUserSendWithDevice(sock, "draft-1", "conv-2", "unsent draft", "page", dev, later); err != nil {
		t.Fatal(err)
	}
	if err := FinishUserSend(sock, "draft-1", "", true); err != nil {
		t.Fatal(err)
	}
	// Old transcript row from t0 MUST STILL fail closed on the durable floor (never falls through to typed).
	if _, _, err := ClaimPageUserSend(sock, PageMatchInput{
		ConversationID: "conv-1", RawText: "#5 Merge", CleanedText: "#5 Merge", BaseUUID: "u-unc", MsgAt: t0.Add(2 * time.Second),
	}); err == nil || !strings.Contains(err.Error(), "pruned") {
		t.Fatalf("expired uncertain web send err = %v, want pruned floor refusal", err)
	}
	// Fresh genuine terminal text 8 days later in conv-1 (after the floor + skew) PASSES as terminal!
	if rec, _, err := ClaimPageUserSend(sock, PageMatchInput{
		ConversationID: "conv-1", RawText: "#5 Merge", CleanedText: "#5 Merge", BaseUUID: "u-fresh-term", MsgAt: later.Add(time.Hour),
	}); err != nil || rec != nil {
		t.Fatalf("fresh terminal text after floor got (%+v, %v), want (nil, nil)", rec, err)
	}
	// Under #651/#652/#765 durable web-picture provenance, conv-1 stays tombstoned for pictures after pruning,
	// while a clean conversation (conv-clean) is NOT affected by conv-1's expired web picture!
	if hasPic, err := sentPicture(sock, "conv-1"); err != nil || !hasPic {
		t.Fatalf("sentPicture(conv-1) after pruning expired web picture = (%v, %v), want (true, nil)", hasPic, err)
	}
	if hasPic, err := sentPicture(sock, "conv-clean"); err != nil || hasPic {
		t.Fatalf("sentPicture(conv-clean) after conv-1 web picture = (%v, %v), want (false, nil)", hasPic, err)
	}
	if _, _, err := ClaimPageUserSend(sock, PageMatchInput{
		ConversationID: "conv-1", RawText: "terminal shot", CleanedText: "terminal shot", BaseUUID: "u-fresh-pic", MsgAt: later.Add(time.Hour), HasImage: true,
	}); err == nil {
		t.Fatal("ClaimPageUserSend allowed HasImage on web-picture tombstoned conv-1")
	}
	// Review-8 regression: an unfinished web picture send (BeginUserSendFull without FinishUserSend, so no
	// webPictureStore tombstone yet) MUST STILL refuse a same-conversation HasImage row 2h later (> 30m skew).
	sockUnfinished := "/tmp/test-unfinished-pic-sock"
	if _, _, err := BeginUserSendFull(sockUnfinished, "pic-unfinished", "conv-unfinished", "", "/tmp/unfinished.png", []string{"deadbeef"}, "page", dev, t0); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ClaimPageUserSend(sockUnfinished, PageMatchInput{
		ConversationID: "conv-unfinished", RawText: "[Image #1]", CleanedText: "", BaseUUID: "u-unfinished-img",
		MsgAt: t0.Add(2 * time.Hour), HasImage: true, Offset: 200, PrevHumanOffset: -1,
	}); err == nil || !strings.Contains(err.Error(), "a web image/picture was sent from /manager") {
		t.Fatalf("HasImage 2h after unfinished web picture send err = %v, want web image refusal", err)
	}
	if rec, _, err := ClaimPageUserSend(sock, PageMatchInput{
		ConversationID: "conv-clean", RawText: "terminal shot", CleanedText: "terminal shot", BaseUUID: "u-clean-pic", MsgAt: later.Add(time.Hour), HasImage: true,
	}); err != nil || rec != nil {
		t.Fatalf("fresh terminal image in clean conv got (%+v, %v), want (nil, nil)", rec, err)
	}

	// Review-3 Finding 5 + #651 durable picture provenance:
	// BEFORE any newer web send triggers pruning, an old unclaimed web record (>7d) MUST NOT reject identical fresh
	// plain-text terminal input, and an old web picture in conv-u MUST NOT block screenshots in clean conversations
	// while conv-u itself remains fail-closed for pictures both before and after pruning.
	sockUnpruned := "/tmp/test-unpruned-stale-sock"
	if _, _, err := BeginUserSendWithDevice(sockUnpruned, "old-unclaimed", "conv-u", "#5 Merge", "page", dev, t0); err != nil {
		t.Fatal(err)
	}
	if err := FinishUserSend(sockUnpruned, "old-unclaimed", UserSendDispatched, false); err != nil {
		t.Fatal(err)
	}
	if _, _, err := BeginUserSendWithDevice(sockUnpruned, "old-pic", "conv-u", "/tmp/old-shot.png", "page", dev, t0); err != nil {
		t.Fatal(err)
	}
	if err := FinishUserSend(sockUnpruned, "old-pic", UserSendDispatched, false); err != nil {
		t.Fatal(err)
	}
	// No second web send has triggered pruning yet!
	// 1. Fresh terminal text 8 days later with identical text PASSES as terminal.
	if rec, _, err := ClaimPageUserSend(sockUnpruned, PageMatchInput{
		ConversationID: "conv-u", RawText: "#5 Merge", CleanedText: "#5 Merge", BaseUUID: "u-fresh-unpruned", MsgAt: later.Add(time.Hour),
	}); err != nil || rec != nil {
		t.Fatalf("unpruned old unclaimed web send blocked fresh terminal text: rec=%+v err=%v", rec, err)
	}
	// 2. Identical text in a DIFFERENT conversation outside skew PASSES as terminal.
	if rec, _, err := ClaimPageUserSend(sockUnpruned, PageMatchInput{
		ConversationID: "conv-other", RawText: "#5 Merge", CleanedText: "#5 Merge", BaseUUID: "u-other-conv", MsgAt: t0.Add(2 * time.Hour),
	}); err != nil || rec != nil {
		t.Fatalf("old unclaimed web send in conv-u blocked fresh terminal text in conv-other: rec=%+v err=%v", rec, err)
	}
	// 3. Fresh terminal screenshot in clean conversation conv-other PASSES LatestScreenshot, while conv-u stays refused.
	picRow := func(conv string, at time.Time) string {
		m := map[string]any{
			"type": "user", "uuid": "u-shot", "sessionId": conv, "origin": map[string]string{"kind": "human"}, "promptSource": "typed",
			"message": map[string]any{"content": []any{
				map[string]any{"type": "text", "text": "[Image #1]"},
				map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": "iVBORw0KGgoAAAANSUhEUgAAAAQAAAAECAIAAAAmkwkpAAAAEElEQVR4nGP4z8AARwzEcQCukw/x0F8jngAAAABJRU5ErkJggg=="}},
			}},
		}
		if !at.IsZero() {
			m["timestamp"] = at.UTC().Format(time.RFC3339Nano)
		}
		b, _ := json.Marshal(m)
		return string(b)
	}
	if _, pics, err := LatestScreenshot(transcript(t, picRow("conv-other", later.Add(time.Hour))), sockUnpruned, "conv-other"); err != nil || len(pics) != 1 {
		t.Fatalf("fresh terminal screenshot in clean conv failed: pics=%d err=%v", len(pics), err)
	}
	// 4. Now trigger pruning via a newer web send; conv-u's OLD web screenshot MUST STILL FAIL CLOSED!
	if _, _, err := BeginUserSendWithDevice(sockUnpruned, "prune-trigger", "conv-z", "hello", "page", dev, later); err != nil {
		t.Fatal(err)
	}
	if _, _, err := LatestScreenshot(transcript(t, picRow("conv-u", t0.Add(5*time.Second))), sockUnpruned, "conv-u"); err == nil || !strings.Contains(err.Error(), "/manager web composer") {
		t.Fatalf("old web screenshot after pruning failed open: err=%v, want web composer refusal", err)
	}
	if _, _, err := LatestScreenshot(transcript(t, picRow("conv-u", time.Time{})), sockUnpruned, "conv-u"); err == nil || !strings.Contains(err.Error(), "/manager web composer") {
		t.Fatalf("timestamp-less screenshot after pruned web picture failed open: err=%v, want web composer refusal", err)
	}
	// 5. Pruned text-only web send does NOT block a timestamp-less terminal screenshot in its conversation.
	sockTextOnly := "/tmp/test-text-only-floor-sock"
	if _, _, err := BeginUserSendWithDevice(sockTextOnly, "text-old", "conv-t", "just words", "page", dev, t0); err != nil {
		t.Fatal(err)
	}
	if _, _, err := BeginUserSendWithDevice(sockTextOnly, "text-new", "conv-t2", "trigger prune", "page", dev, later); err != nil {
		t.Fatal(err)
	}
	if _, pics, err := LatestScreenshot(transcript(t, picRow("conv-t", time.Time{})), sockTextOnly, "conv-t"); err != nil || len(pics) != 1 {
		t.Fatalf("pruned text-only web send wrongly blocked terminal screenshot: pics=%d err=%v", len(pics), err)
	}
	// 6. Review-4 Finding 3: a failed provenance-floor read (e.g. I/O or directory/permission error returning 0 bytes)
	// MUST FAIL CLOSED for BOTH LatestScreenshot (on a clean conversation with no web-picture tombstone) and ClaimPageUserSend!
	fpTextOnly, err := userSendsFloorPath(sockTextOnly)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(fpTextOnly); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(fpTextOnly, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, _, err := LatestScreenshot(transcript(t, picRow("conv-t", t0.Add(5*time.Second))), sockTextOnly, "conv-t"); err == nil {
		t.Fatal("LatestScreenshot failed open on unreadable floor file")
	}
	if _, _, err := ClaimPageUserSend(sockTextOnly, PageMatchInput{
		ConversationID: "conv-t", RawText: "#5 Merge", CleanedText: "#5 Merge", BaseUUID: "u-err-floor", MsgAt: later.Add(time.Hour),
	}); err == nil {
		t.Fatal("ClaimPageUserSend failed open on unreadable floor file")
	}
	// Also verify DeliverOnce fails closed on an unreadable delivery ledger without invoking send.
	delivPath, err := deliveriesPath(sockUnpruned, "boss-dev")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(delivPath, 0o700); err != nil {
		t.Fatal(err)
	}
	called := false
	if fate, _, err := DeliverOnce(sockUnpruned, "boss-dev", "$3-1700000000", "d-1", func() (Fate, error) {
		called = true
		return Fate{Queued: true}, nil
	}); err == nil || fate.Queued || called {
		t.Fatalf("DeliverOnce on unreadable ledger = (%+v, err=%v, called=%v), want error with called=false", fate, err, called)
	}
	// Unexpired claimed web send in conv-a MUST NOT block identical fresh terminal text in conv-b!
	sockClaim := "/tmp/test-claim-scope-sock"
	if _, _, err := BeginUserSendWithDevice(sockClaim, "p-claimed", "conv-a", "#5 Merge", "page", dev, later); err != nil {
		t.Fatal(err)
	}
	if err := FinishUserSend(sockClaim, "p-claimed", UserSendDispatched, false); err != nil {
		t.Fatal(err)
	}
	if rec, _, err := ClaimPageUserSend(sockClaim, PageMatchInput{
		ConversationID: "conv-a", RawText: "#5 Merge", CleanedText: "#5 Merge", BaseUUID: "u-a", MsgAt: later.Add(5 * time.Second),
	}); err != nil || rec == nil {
		t.Fatalf("claim in conv-a got (%+v, %v)", rec, err)
	}
	// Same text typed fresh in terminal in conv-b passes as terminal (not falsely flagged as replay of conv-a)!
	if rec, _, err := ClaimPageUserSend(sockClaim, PageMatchInput{
		ConversationID: "conv-b", RawText: "#5 Merge", CleanedText: "#5 Merge", BaseUUID: "u-b", MsgAt: later.Add(10 * time.Second),
	}); err != nil || rec != nil {
		t.Fatalf("fresh terminal text in conv-b got (%+v, %v), want (nil, nil)", rec, err)
	}

	// Tally and Reserve behavior with ChatAnswer.
	hs := []Handoff{
		{Kind: ChatAnswer, At: 100, Boss: "boss-vitay", Line: "#905 Send?: Ten tekst", Go: "ten tekst", Source: SourcePage},
	}
	if tally := Tally(hs); !strings.Contains(tally, "chat answer 1") {
		t.Fatalf("Tally = %q, want chat answer 1", tally)
	}
	if hs[0].IsNoCardWork() {
		t.Fatal("ChatAnswer must not count as IsNoCardWork")
	}
}

// Review-5 regression (review-439-fixes4.md):
// Verify two-phase DeliverOnce ("pending" -> "delivered") handles EVERY interrupted-delivery fault without
// silent loss OR cross-session duplication:
//  1. Queueing fails AND rollback write fails -> retry verifies $3 has no delivery and ACTUALLY invokes send().
//  2. Queueing succeeds into $3 AND promotion write fails -> retry on $4 verifies $3 has the delivery, promotes to
//     "delivered", and returns (Queued=true, already=true) WITHOUT duplicating into $4.
//  3. Leftover "pending" record with unreadable $3 inbox -> retry fails closed without calling send() or claiming Queued.
//  4. Leftover "pending" closed-boss record -> retries cleanly while still closed; fails closed if boss started without draining.
func TestDeliverOnceTwoPhaseFaultRecovery(t *testing.T) {
	t.Run("queueing fails and rollback write fails; retry must invoke send rather than silently skipping", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		sock := "/tmp/test-deliver-rollback-fault"
		delivPath, err := deliveriesPath(sock, "boss-dev")
		if err != nil {
			t.Fatal(err)
		}
		dir := filepath.Dir(delivPath)
		t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

		// First attempt: reserve "pending" succeeds, then inside send() make inbox dir read-only so rollback fails too!
		fate, already, err := DeliverOnce(sock, "boss-dev", "$3-1700000000", "d-rollback", func() (Fate, error) {
			if cerr := os.Chmod(dir, 0o500); cerr != nil {
				t.Fatalf("chmod dir read-only: %v", cerr)
			}
			return Fate{}, errors.New("queue failed")
		})
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err == nil || fate.Queued || already {
			t.Fatalf("faulted attempt = (%+v, already=%v, err=%v), want failure", fate, already, err)
		}
		// Verify leftover "pending" reservation is on disk.
		recs, err := readDeliveries(delivPath)
		if err != nil || len(recs) != 1 || recs[0].ID != "d-rollback" || recs[0].State != deliveryPending {
			t.Fatalf("ledger after failed rollback = (%+v, %v), want 1 pending record", recs, err)
		}

		// Retry after storage recovers: $3 never queued "d-rollback", so send() MUST be invoked!
		box3, err := Open(sock, "$3-1700000000")
		if err != nil {
			t.Fatal(err)
		}
		sent := false
		fate, already, err = DeliverOnce(sock, "boss-dev", "$3-1700000000", "d-rollback", func() (Fate, error) {
			sent = true
			if _, aerr := box3.Add(AnswerChatDelivery(1, "Merge?", "Merge", "Merge", SourceTyped, "d-rollback"), time.Now()); aerr != nil {
				return Fate{}, aerr
			}
			return Fate{Queued: true}, nil
		})
		if err != nil || !fate.Queued || already || !sent {
			t.Fatalf("retry after failed rollback = (%+v, already=%v, sent=%v, err=%v), want Queued=true already=false sent=true", fate, already, sent, err)
		}
		recs, err = readDeliveries(delivPath)
		if err != nil || len(recs) != 1 || recs[0].State != deliveryDelivered {
			t.Fatalf("ledger after successful retry = (%+v, %v), want 1 delivered record", recs, err)
		}
		if bt, err := box3.Take(); err != nil || len(bt.Notes) != 1 {
			t.Fatalf("$3 notes = (%+v, %v), want 1 delivered note", bt.Notes, err)
		}
	})

	t.Run("queueing succeeds in $3 and promotion write fails; retry on $4 verifies $3 and skips duplicate", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		sock := "/tmp/test-deliver-promote-fault"
		delivPath, err := deliveriesPath(sock, "boss-dev")
		if err != nil {
			t.Fatal(err)
		}
		dir := filepath.Dir(delivPath)
		t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

		box3, err := Open(sock, "$3-1700000000")
		if err != nil {
			t.Fatal(err)
		}
		fate, already, err := DeliverOnce(sock, "boss-dev", "$3-1700000000", "d-promote", func() (Fate, error) {
			if _, aerr := box3.Add(AnswerChatDelivery(1, "Merge?", "Merge", "Merge", SourceTyped, "d-promote"), time.Now()); aerr != nil {
				return Fate{}, aerr
			}
			if cerr := os.Chmod(dir, 0o500); cerr != nil {
				t.Fatalf("chmod dir read-only: %v", cerr)
			}
			return Fate{Queued: true}, nil
		})
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err == nil || !fate.Queued || already {
			t.Fatalf("promotion-faulted attempt = (%+v, already=%v, err=%v), want Queued=true with promotion error", fate, already, err)
		}
		// Ledger still has "pending" pointing at $3-1700000000.
		recs, err := readDeliveries(delivPath)
		if err != nil || len(recs) != 1 || recs[0].State != deliveryPending || recs[0].TargetSession != "$3-1700000000" {
			t.Fatalf("ledger after failed promotion = (%+v, %v), want 1 pending record for $3", recs, err)
		}
		// Even if $3 already drained its note (Take), s.Delivered retains "d-promote"!
		if bt, err := box3.Take(); err != nil || len(bt.Notes) != 1 {
			t.Fatalf("$3 notes = (%+v, %v), want 1 note", bt.Notes, err)
		}

		// Retry targeting a DIFFERENT session $4: must verify $3 has "d-promote", promote to delivered, and NOT send to $4!
		sentTo4 := false
		fate, already, err = DeliverOnce(sock, "boss-dev", "$4-1700000050", "d-promote", func() (Fate, error) {
			sentTo4 = true
			return Fate{Queued: true}, nil
		})
		if err != nil || !fate.Queued || !already || sentTo4 {
			t.Fatalf("retry on $4 = (%+v, already=%v, sentTo4=%v, err=%v), want Queued=true already=true sentTo4=false", fate, already, sentTo4, err)
		}
		recs, err = readDeliveries(delivPath)
		if err != nil || len(recs) != 1 || recs[0].State != deliveryDelivered {
			t.Fatalf("ledger after promotion recovery = (%+v, %v), want 1 delivered record", recs, err)
		}
	})

	t.Run("leftover pending with unreadable prior target inbox fails closed", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		sock := "/tmp/test-deliver-unreadable-target"
		delivPath, err := deliveriesPath(sock, "boss-dev")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(delivPath), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := writeJSON(delivPath, []deliveryRecord{{ID: "d-uncertain", State: deliveryPending, TargetSession: "$3-1700000000"}}); err != nil {
			t.Fatal(err)
		}
		box3, err := Open(sock, "$3-1700000000")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(box3.path, []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
		sent := false
		fate, already, err := DeliverOnce(sock, "boss-dev", "$4-1700000050", "d-uncertain", func() (Fate, error) {
			sent = true
			return Fate{Queued: true}, nil
		})
		if err == nil || fate.Queued || already || sent {
			t.Fatalf("retry with corrupt prior inbox = (%+v, already=%v, sent=%v, err=%v), want error with Queued=false sent=false", fate, already, sent, err)
		}
	})

	t.Run("closed-boss queue write fails with storage outage; retry after recovery still queues", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		sock := "/tmp/test-deliver-closed-write-fail"
		delivPath, err := deliveriesPath(sock, "boss-dev")
		if err != nil {
			t.Fatal(err)
		}
		dir := filepath.Dir(delivPath)
		t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

		// Storage fails during closed-boss send (no pre-send pending reservation blocks recovery!).
		fate, already, err := DeliverOnce(sock, "boss-dev", "", "d-closed-fail", func() (Fate, error) {
			if cerr := os.Chmod(dir, 0o500); cerr != nil {
				t.Fatalf("chmod dir read-only: %v", cerr)
			}
			return Fate{}, errors.New("closed queue write failed")
		})
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err == nil || fate.Queued || already {
			t.Fatalf("failed closed-boss attempt = (%+v, already=%v, err=%v), want failure", fate, already, err)
		}

		// Once storage recovers, retry MUST invoke send() and queue the answer!
		sent := false
		fate, already, err = DeliverOnce(sock, "boss-dev", "", "d-closed-fail", func() (Fate, error) {
			sent = true
			if aerr := AddPendingNote(sock, "boss-dev", AnswerChatDelivery(1, "Merge?", "Merge", "Merge", SourceTyped, "d-closed-fail")); aerr != nil {
				return Fate{}, aerr
			}
			return Fate{Queued: true}, nil
		})
		if err != nil || !fate.Queued || already || !sent {
			t.Fatalf("retry after closed-boss write failure = (%+v, already=%v, sent=%v, err=%v), want Queued=true already=false sent=true", fate, already, sent, err)
		}
		if inPend, perr := hasPendingDelivery(sock, "boss-dev", "d-closed-fail"); perr != nil || !inPend {
			t.Fatalf("pending queue missing retried note: inPend=%v err=%v", inPend, perr)
		}
	})

	t.Run("closed-boss queue write succeeds + ledger write fails + intervening boss drains + retry while closed never duplicates", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		sock := "/tmp/test-deliver-closed-drain-exit"
		delivPath, err := deliveriesPath(sock, "boss-dev")
		if err != nil {
			t.Fatal(err)
		}
		dir := filepath.Dir(delivPath)
		t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

		// Step 1: Closed-boss queue write succeeds, then ledger write fails.
		fate, already, err := DeliverOnce(sock, "boss-dev", "", "d-closed-drain", func() (Fate, error) {
			if aerr := AddPendingNote(sock, "boss-dev", AnswerChatDelivery(1, "Merge?", "Merge", "Merge", SourceTyped, "d-closed-drain")); aerr != nil {
				return Fate{}, aerr
			}
			if cerr := os.Chmod(dir, 0o500); cerr != nil {
				t.Fatalf("chmod dir read-only: %v", cerr)
			}
			return Fate{Queued: true}, nil
		})
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err == nil || !fate.Queued || already {
			t.Fatalf("closed-boss ledger-faulted attempt = (%+v, already=%v, err=%v), want Queued=true with ledger error", fate, already, err)
		}

		// Step 2: Intervening boss session starts, drains pending via DrainPending (which promotes the ledger
		// BEFORE removing the pending file), and exits!
		var drained []Note
		if err := DrainPending(sock, "boss-dev", func(notes []Note) error {
			drained = append(drained, notes...)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if len(drained) != 1 || drained[0].DeliveryID != "d-closed-drain" {
			t.Fatalf("drained notes = %+v, want 1 note with d-closed-drain", drained)
		}

		// Step 3: Boss is closed again; retry while closed sees "delivered" and NEVER invokes send() or queues a duplicate!
		sentAgain := false
		fate, already, err = DeliverOnce(sock, "boss-dev", "", "d-closed-drain", func() (Fate, error) {
			sentAgain = true
			return Fate{Queued: true}, nil
		})
		if err != nil || !fate.Queued || !already || sentAgain {
			t.Fatalf("retry while closed after drain+exit = (%+v, already=%v, sentAgain=%v, err=%v), want Queued=true already=true sentAgain=false", fate, already, sentAgain, err)
		}
		if inPend, perr := hasPendingDelivery(sock, "boss-dev", "d-closed-drain"); perr != nil || inPend {
			t.Fatalf("pending queue must stay empty after deduplicated retry: inPend=%v err=%v", inPend, perr)
		}
	})

	t.Run("failed drain-time ledger promotion keeps pending queue intact so next drain succeeds and boss-closed retry sees delivered", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		sock := "/tmp/test-deliver-drain-promote-fail"
		delivPath, err := deliveriesPath(sock, "boss-dev")
		if err != nil {
			t.Fatal(err)
		}
		dir := filepath.Dir(delivPath)
		t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

		// Step 1: Closed-boss queue write succeeds, ledger write fails.
		fate, _, err := DeliverOnce(sock, "boss-dev", "", "d-drain-retry", func() (Fate, error) {
			if aerr := AddPendingNote(sock, "boss-dev", AnswerChatDelivery(2, "Merge?", "Merge", "Merge", SourceTyped, "d-drain-retry")); aerr != nil {
				return Fate{}, aerr
			}
			if cerr := os.Chmod(dir, 0o500); cerr != nil {
				t.Fatalf("chmod dir read-only: %v", cerr)
			}
			return Fate{Queued: true}, nil
		})
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err == nil || !fate.Queued {
			t.Fatalf("initial closed-boss attempt = (%+v, err=%v), want Queued=true with ledger error", fate, err)
		}

		// Step 2: Block ledger promotion during Box.drainPending (corrupt deliveries file -> read/write fails!).
		if err := os.WriteFile(delivPath, []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
		box4, err := Open(sock, "$4-1700000050")
		if err != nil {
			t.Fatal(err)
		}
		if err := box4.drainPending(sock, "boss-dev", time.Now()); err == nil {
			t.Fatal("box4.drainPending succeeded despite corrupt deliveries ledger")
		}
		// Pending queue MUST STILL retain "d-drain-retry" (NOT removed before promotion succeeded!).
		if inPend, perr := hasPendingDelivery(sock, "boss-dev", "d-drain-retry"); perr != nil || !inPend {
			t.Fatalf("pending queue dropped note when ledger promotion failed: inPend=%v err=%v", inPend, perr)
		}

		// Step 3: Restore ledger and drain again: must promote ledger, deliver note once to box4, and clear pending queue!
		if err := os.Remove(delivPath); err != nil {
			t.Fatal(err)
		}
		if err := box4.drainPending(sock, "boss-dev", time.Now()); err != nil {
			t.Fatalf("second box4.drainPending after ledger recovery failed: %v", err)
		}
		if inPend, perr := hasPendingDelivery(sock, "boss-dev", "d-drain-retry"); perr != nil || inPend {
			t.Fatalf("pending queue should be empty after successful second drain: inPend=%v err=%v", inPend, perr)
		}
		if bt4, err := box4.Take(); err != nil || len(bt4.Notes) != 1 || bt4.Notes[0].DeliveryID != "d-drain-retry" {
			t.Fatalf("box4 notes after second drain = (%+v, %v), want 1 note", bt4.Notes, err)
		}

		// Step 4: Boss exits (closed again); retry while closed sees "delivered" cleanly (no error, no duplicate!).
		sentAgain := false
		fate, already, err := DeliverOnce(sock, "boss-dev", "", "d-drain-retry", func() (Fate, error) {
			sentAgain = true
			return Fate{Queued: true}, nil
		})
		if err != nil || !fate.Queued || !already || sentAgain {
			t.Fatalf("retry while closed after recovered drain = (%+v, already=%v, sentAgain=%v, err=%v), want Queued=true already=true sentAgain=false", fate, already, sentAgain, err)
		}
	})

	t.Run("legacy leftover pending closed-boss reservation with empty queue still fails closed", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		sock := "/tmp/test-deliver-legacy-closed-pending"
		delivPath, err := deliveriesPath(sock, "boss-dev")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(delivPath), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := writeJSON(delivPath, []deliveryRecord{{ID: "d-legacy-closed", State: deliveryPending, TargetSession: ""}}); err != nil {
			t.Fatal(err)
		}
		sent := false
		if fate, already, err := DeliverOnce(sock, "boss-dev", "", "d-legacy-closed", func() (Fate, error) {
			sent = true
			return Fate{Queued: true}, nil
		}); err == nil || fate.Queued || already || sent {
			t.Fatalf("legacy closed-pending retry = (%+v, already=%v, sent=%v, err=%v), want fail closed", fate, already, sent, err)
		}
	})

	t.Run("closed queue write succeeds + ledger write fails + boss starts before drain + live retry does not duplicate across sessions", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		sock := "/tmp/test-deliver-closed-to-live-retry"
		delivPath, err := deliveriesPath(sock, "boss-dev")
		if err != nil {
			t.Fatal(err)
		}
		dir := filepath.Dir(delivPath)
		t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

		// Step 1: Closed-boss queue write succeeds, then ledger write fails (leaving only the pending note on disk).
		fate, already, err := DeliverOnce(sock, "boss-dev", "", "d-closed-to-live", func() (Fate, error) {
			if aerr := AddPendingNote(sock, "boss-dev", AnswerChatDelivery(3, "Merge?", "Merge", "Merge", SourceTyped, "d-closed-to-live")); aerr != nil {
				return Fate{}, aerr
			}
			if cerr := os.Chmod(dir, 0o500); cerr != nil {
				t.Fatalf("chmod dir read-only: %v", cerr)
			}
			return Fate{Queued: true}, nil
		})
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err == nil || !fate.Queued || already {
			t.Fatalf("closed-boss ledger-faulted attempt = (%+v, already=%v, err=%v), want Queued=true with ledger error", fate, already, err)
		}

		// Step 2: Boss starts as live session $4 (BEFORE draining pending), and a retry runs against live $4.
		// DeliverOnce MUST find the note in the pending queue, promote the ledger, and NOT send directly to $4!
		box4, err := Open(sock, "$4-1700000050")
		if err != nil {
			t.Fatal(err)
		}
		sentLive := false
		fate, already, err = DeliverOnce(sock, "boss-dev", "$4-1700000050", "d-closed-to-live", func() (Fate, error) {
			sentLive = true
			if _, aerr := box4.Add(AnswerChatDelivery(3, "Merge?", "Merge", "Merge", SourceTyped, "d-closed-to-live"), time.Now()); aerr != nil {
				return Fate{}, aerr
			}
			return Fate{Queued: true}, nil
		})
		if err != nil || !fate.Queued || !already || sentLive {
			t.Fatalf("live retry before drain = (%+v, already=%v, sentLive=%v, err=%v), want Queued=true already=true sentLive=false", fate, already, sentLive, err)
		}
		if bt4, err := box4.Take(); err != nil || len(bt4.Notes) != 0 {
			t.Fatalf("$4 must have 0 direct notes when pending already holds the answer: notes=%+v err=%v", bt4.Notes, err)
		}

		// Step 3: Even if $4 exits before draining and replacement $5 drains pending, total deliveries across $4 + $5 is EXACTLY 1!
		box5, err := Open(sock, "$5-1700000100")
		if err != nil {
			t.Fatal(err)
		}
		if err := box5.drainPending(sock, "boss-dev", time.Now()); err != nil {
			t.Fatalf("box5.drainPending: %v", err)
		}
		if bt5, err := box5.Take(); err != nil || len(bt5.Notes) != 1 || bt5.Notes[0].DeliveryID != "d-closed-to-live" {
			t.Fatalf("$5 drained notes = (%+v, %v), want exactly 1 note", bt5.Notes, err)
		}
	})
}
