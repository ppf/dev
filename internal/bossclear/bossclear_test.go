package bossclear

import (
	"strconv"
	"strings"
	"testing"

	"github.com/ppf/dev/internal/agent"
)

func pct(n int) *int { return &n }

// idleBoss passes every check.
func idleBoss() Boss {
	return Boss{Pane: Pane{Session: "boss-app", State: agent.Idle}, IsBoss: true, Conversation: "s1", InputEmpty: true, Context: pct(35)}
}

// Every refusal names its check; an idle boss sitting in Claude's idle reminder, idle workers and open asks don't
// refuse; --force skips only the context check.
func TestCheck(t *testing.T) {
	idleWorker := Pane{Session: "app-fix", State: agent.Idle}
	for _, tt := range []struct {
		name    string
		boss    func(*Boss)
		workers []Pane
		force   bool
		want    string // "" passes
	}{
		{"idle boss, idle worker", nil, []Pane{idleWorker}, false, ""},
		{"boss resting at Claude's idle reminder", func(b *Boss) { b.State, b.WaitingFor = agent.Waiting, agent.IdlePrompt }, nil, false, ""},
		{"not a boss", func(b *Boss) { b.IsBoss = false }, nil, false, "boss-app isn't a boss (dev boss)"},
		{"agy boss refused", func(b *Boss) { b.Agent = "Agy" }, nil, true, "dev agent clear only supports Claude bosses"},
		{"no session recorded", func(b *Boss) { b.Conversation = "" }, nil, false, "hook records no session"},
		{"boss working", func(b *Boss) { b.State = agent.Working }, nil, false, "not cleared: is working"},
		{"boss without hook state", func(b *Boss) { b.State = "" }, nil, false, "has no hook state, so it may be working"},
		{"boss on a permission prompt", func(b *Boss) { b.State, b.WaitingFor = agent.Waiting, agent.PermissionPrompt }, nil, false, "waits on a decision (permission_prompt)"},
		{"draft in its input box", func(b *Boss) { b.InputEmpty = false }, nil, false, "its input box holds text, maybe the user's draft"},
		{"worker working", nil, []Pane{{Session: "app-fix", State: agent.Working}}, false, "worker app-fix is working"},
		{"worker without hook state", nil, []Pane{{Session: "app-fix"}}, false, "worker app-fix has no hook state"},
		{"worker on a decision", nil, []Pane{{Session: "app-fix", State: agent.Waiting, WaitingFor: agent.PermissionPrompt}}, false, "worker app-fix waits on a decision"},
		{"inbox notes queued", func(b *Boss) { b.Queued = true }, nil, false, "inbox notes wait for it"},
		{"boss planned wait", func(b *Boss) { b.Wait = "until 16:30 · CI" }, nil, false, "it has a planned wait (until 16:30 · CI)"},
		{"worker planned wait", nil, []Pane{{Session: "app-fix", State: agent.Idle, Wait: "until 16:30 · CI"}}, false, "worker app-fix has a planned wait"},
		{"boss resume ahead", func(b *Boss) { b.Resume = true }, nil, false, "it has a resume ahead (rate limit or model outage)"},
		{"worker resume ahead", nil, []Pane{{Session: "app-fix", State: agent.Idle, Resume: true}}, false, "worker app-fix has a resume ahead (rate limit or model outage)"},
		{"small context", func(b *Boss) { b.Context = pct(12) }, nil, false, "its context is 12%, under 20%"},
		{"unknown context", func(b *Boss) { b.Context = nil }, nil, false, "its context share is unknown"},
		{"small context forced", func(b *Boss) { b.Context = pct(12) }, nil, true, ""},
		{"unknown context forced", func(b *Boss) { b.Context = nil }, nil, true, ""},
		{"force skips no other check", func(b *Boss) { b.Context, b.Queued = pct(5), true }, nil, true, "inbox notes wait for it"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			b := idleBoss()
			if tt.boss != nil {
				tt.boss(&b)
			}
			err := Check(b, tt.workers, tt.force)
			switch {
			case tt.want == "" && err != nil:
				t.Errorf("Check = %v, want it to pass", err)
			case tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)):
				t.Errorf("Check = %v, want an error with %q", err, tt.want)
			}
		})
	}
}

// The manager is cleared while its bosses work, wait or have a resume ahead; its own state and a boss on a decision refuse it.
func TestCheckManager(t *testing.T) {
	asks := Pane{Session: "boss-b", State: agent.Waiting, WaitingFor: agent.PermissionPrompt, Wait: "until 16:30 · CI", Resume: true}
	for _, tt := range []struct {
		name   string
		boss   func(*Boss)
		bosses []Pane
		want   string // after "not cleared: "; "" passes
	}{
		{"bosses at work", nil, []Pane{{Session: "a", State: agent.Working}, {Session: "b"}, {Session: "c", State: agent.Idle, Wait: "until 16:30 · CI"}, {Session: "d", State: agent.Idle, Resume: true}}, ""},
		{"a boss on a decision", nil, []Pane{{Session: "a", State: agent.Working}, asks}, "worker boss-b waits on a decision (permission_prompt)"},
		{"working", func(b *Boss) { b.State = agent.Working }, nil, "is working"},
		{"on a decision", func(b *Boss) { b.State, b.WaitingFor = agent.Waiting, agent.PermissionPrompt }, nil, "waits on a decision (permission_prompt)"},
		{"draft", func(b *Boss) { b.InputEmpty = false }, nil, "its input box holds text, maybe the user's draft"},
		{"unread notes", func(b *Boss) { b.Queued = true }, nil, "inbox notes wait for it: let it read them first"},
		{"planned wait", func(b *Boss) { b.Wait = "until 16:30 · CI" }, nil, "it has a planned wait (until 16:30 · CI)"},
		{"resume ahead", func(b *Boss) { b.Resume = true }, nil, "it has a resume ahead (rate limit or model outage)"},
		{"small context", func(b *Boss) { b.Context = pct(12) }, nil, "its context is 12%, under 20% (about 200k tokens of a 1M window): --force clears it anyway"},
	} {
		b := idleBoss()
		b.Session = "manager"
		if tt.boss != nil {
			tt.boss(&b)
		}
		got := ""
		if err := Check(b, tt.bosses, false); err != nil {
			got = strings.TrimPrefix(err.Error(), "manager not cleared: ")
		}
		if got != tt.want {
			t.Errorf("%s: %q, want %q", tt.name, got, tt.want)
		}
	}
}

// Every failed check is named at once, not only the first.
func TestCheckNamesAll(t *testing.T) {
	b := idleBoss()
	b.Queued, b.Context = true, pct(3)
	err := Check(b, []Pane{{Session: "w", State: agent.Working}}, false)
	if err == nil {
		t.Fatal("Check passed")
	}
	for _, want := range []string{"worker w is working", "inbox notes wait", "its context is 3%"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("Check = %v, want %q in it", err, want)
		}
	}
}

const transcript = "/home/u/.claude/projects/p/s1.jsonl"

// goodHandoff names items #3 and #12 and the transcript, with three marked facts.
const goodHandoff = `# Handoff boss-app

## Key facts
1. PR #40 merged, v1.2 released. confirmed: PR #40
2. The user wants the mail sent Friday,
   not before. **confirmed: #3**
3. Staging deploy works (unconfirmed)

## Open asks
- #12: "Ship now" starts the release; "Wait" parks it.

## Work in flight
None.

## The user's standing words
Merge only after CI is green.

## Roles
The manager answers my workers' permission prompts and dialogs and relays my asks.

## Open risks
Flaky test in CI.

## Old transcript
` + transcript + `
`

// A handoff passes with every section, 1-15 marked facts, every open item and the transcript; each miss is named.
func TestVerifyHandoff(t *testing.T) {
	h, miss := VerifyHandoff(goodHandoff, []int{3, 12}, transcript, nil)
	if len(miss) > 0 {
		t.Fatalf("misses %q", miss)
	}
	marks := []string{}
	for _, f := range h.Facts {
		marks = append(marks, f.Mark)
	}
	if got := strings.Join(marks, " "); got != "confirmed confirmed unconfirmed" {
		t.Errorf("marks = %s", got)
	}
	if !strings.Contains(h.Facts[1].Text, "not before") {
		t.Errorf("fact 2 = %q, want its second line joined", h.Facts[1].Text)
	}

	// extra is goodHandoff with n more facts, numbered on from its 3
	extra := func(n int) string {
		var b strings.Builder
		for i := range n {
			b.WriteString(strconv.Itoa(4+i) + ". fact unconfirmed\n")
		}
		return strings.Replace(goodHandoff, "## Open asks", b.String()+"## Open asks", 1)
	}
	fact3 := "3. Staging deploy works (unconfirmed)"
	for _, tt := range []struct {
		name, text string
		open       []int
		want       string
	}{
		{"section missing", strings.Replace(goodHandoff, "## Open risks", "## Risks", 1), []int{3, 12}, "sections missing: ## Open risks"},
		{"no numbered facts", "## Key facts\nnone\n## Open asks\n## Work in flight\n## The user's standing words\n## Open risks\n## Old transcript\n" + transcript, nil, "no numbered key facts"},
		{"15 facts pass", extra(12), []int{3, 12}, ""},
		{"over 15 facts", extra(13), []int{3, 12}, "16 key facts, at most 15"},
		{"number used twice", strings.Replace(goodHandoff, "3. Staging", "2. Staging", 1), []int{3, 12}, "key fact numbers used twice: 2"},
		{"unmarked fact", strings.Replace(goodHandoff, " (unconfirmed)", "", 1), []int{3, 12}, "key facts 3 end in neither"},
		{"confirmed: mid-sentence is no mark", strings.Replace(goodHandoff, fact3, "3. Deploy confirmed: no, still pending", 1), []int{3, 12}, "key facts 3 end in neither"},
		{"confirmed: with nothing after", strings.Replace(goodHandoff, fact3, "3. Deploy done. confirmed:", 1), []int{3, 12}, "key facts 3 end in neither"},
		{"confirmed: after a dash", strings.Replace(goodHandoff, fact3, "3. Deploy done - confirmed: #3", 1), []int{3, 12}, ""},
		{"indented sub-list stays in its fact", strings.Replace(goodHandoff, fact3, "3. Staging works:\n   1. api\n   2. web\n   unconfirmed", 1), []int{3, 12}, ""},
		{"open item not named", goodHandoff, []int{3, 12, 7}, "open items not named: #7"},
		{"#12 doesn't name #1", goodHandoff, []int{1}, "open items not named: #1"},
		{"PR #40 names no item #40", goodHandoff, []int{3, 40}, "open items not named: #40"},
		{"bold and bulleted numbers", strings.Replace(strings.Replace(goodHandoff, "1. PR", "**1.** PR", 1), "2. The user", "- 2. The user", 1), []int{3, 12}, ""},
		{"transcript missing", strings.Replace(goodHandoff, transcript, "lost", 1), []int{3, 12}, "the old transcript's path " + transcript},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, miss := VerifyHandoff(tt.text, tt.open, transcript, nil)
			got := strings.Join(miss, "; ")
			if tt.want == "" && got != "" || !strings.Contains(got, tt.want) {
				t.Errorf("misses = %q, want %q", got, tt.want)
			}
		})
	}
}

const goodProof = `## Key facts
1. PR #40 merged and released. confirmed: PR #40
2. Mail goes Friday. confirmed: #3
3. Staging deploy works. unconfirmed

## Open asks
#12: Ship now → I start the release worker; Wait → I park it.

## Roles
The manager answers my workers' permission prompts and dialogs and relays my asks.
`

// A proof passes with each fact restated under its number and mark, each open ask, and roles; each miss is named,
// a missing fact quoted.
func TestVerifyProof(t *testing.T) {
	h, miss := VerifyHandoff(goodHandoff, []int{3, 12}, transcript, nil)
	if len(miss) > 0 {
		t.Fatal(miss)
	}
	if miss := VerifyProof(goodProof, h, []int{12}); len(miss) > 0 {
		t.Fatalf("misses %q", miss)
	}
	for _, tt := range []struct {
		name, proof string
		asks        []int
		want        string
	}{
		{"fact dropped", strings.Replace(goodProof, "2. Mail goes Friday. confirmed: #3\n", "", 1), []int{12}, "key fact 2 not restated: The user wants the mail sent Friday, not before."},
		{"mark changed", strings.Replace(goodProof, "works. unconfirmed", "works. confirmed: staging", 1), []int{12}, "key fact 3 is marked unconfirmed in the handoff, confirmed in the proof"},
		{"mark dropped", strings.Replace(goodProof, "works. unconfirmed", "works.", 1), []int{12}, "key fact 3 is marked unconfirmed in the handoff, neither in the proof"},
		{"number used twice", strings.Replace(goodProof, "2. Mail goes Friday. confirmed: #3", "1. Mail goes Friday. confirmed: #3", 1), []int{12}, "key fact numbers used twice: 1"},
		{"extra fact", strings.Replace(goodProof, "## Open asks", "4. Something new. unconfirmed\n\n## Open asks", 1), []int{12}, "1 more key facts than the handoff's 3"},
		{"ask missing", goodProof, []int{12, 14}, "open asks not under ## Open asks: #14"},
		{"ask only elsewhere", strings.Replace(goodProof, "#12: ", "", 1), []int{12}, "open asks not under ## Open asks: #12"},
		{"roles empty", strings.Replace(goodProof, "The manager answers my workers' permission prompts and dialogs and relays my asks.\n", "", 1), []int{12}, "nothing under ## Roles"},
		{"section missing", strings.Replace(goodProof, "## Roles", "## Who", 1), []int{12}, "sections missing: ## Roles"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := strings.Join(VerifyProof(tt.proof, h, tt.asks), "; ")
			if !strings.Contains(got, tt.want) {
				t.Errorf("misses = %q, want %q", got, tt.want)
			}
		})
	}
}

// The save prompt names the file, every section, the transcript and the facts file; all prompts are one line, as a
// paste.
func TestPrompts(t *testing.T) {
	save := SavePrompt("/s/h.md", transcript, "/s/h-facts.md")
	for _, want := range append([]string{"/s/h.md", transcript, "/s/h-facts.md", "--details", "dev todo ask --replaces", "dev todo note", "at most 15", "never worded as done"}, Sections...) {
		if !strings.Contains(save, want) {
			t.Errorf("save prompt lacks %q", want)
		}
	}
	if strings.Contains(SavePrompt("/s/h.md", transcript, ""), "Merge in") {
		t.Error("save prompt without --facts asks to merge facts")
	}
	proof := ProofPrompt("/s/h.md", "/s/h-proof.md")
	for _, want := range append([]string{"/s/h.md", "/s/h-proof.md", "Before touching any worker", "permission prompts and dialogs"}, ProofSections...) {
		if !strings.Contains(proof, want) {
			t.Errorf("proof prompt lacks %q", want)
		}
	}
	for _, p := range []string{save, proof, FixPrompt("/s/h.md", []string{"a", "b"}), ProofFixPrompt("/s/h.md", "/s/p.md", []string{"a"})} {
		if strings.Contains(p, "\n") {
			t.Errorf("prompt has a newline: %q", p)
		}
	}
}

// A --facts file's facts pass only when each is copied word for word (line breaks and emphasis aside) into a key fact.
func TestVerifyHandoffCarried(t *testing.T) {
	carried := readFacts("1. The user is away until Monday. confirmed: said\n\n2. Staging deploy works (unconfirmed)\n")
	if len(carried) != 2 {
		t.Fatalf("readFacts = %+v", carried)
	}
	copied := strings.Replace(goodHandoff, "## Open asks", "4. The user is away\n   until **Monday**. confirmed: said\n\n## Open asks", 1)
	if _, miss := VerifyHandoff(copied, []int{3, 12}, transcript, carried); len(miss) > 0 {
		t.Errorf("copied: misses %q", miss)
	}
	reworded := strings.Replace(goodHandoff, "## Open asks", "4. The user is out until Monday. confirmed: said\n\n## Open asks", 1)
	_, miss := VerifyHandoff(reworded, []int{3, 12}, transcript, carried)
	if got := strings.Join(miss, "; "); got != "the caller's fact not copied into a key fact word for word: The user is away until Monday. confirmed: said" {
		t.Errorf("reworded: misses %q", got)
	}
}

// An unconfirmed key fact worded as done (merged, released, fixed, …) is a miss, in the handoff and in --facts; one
// that says it was only reported, not checked, passes, as does a confirmed one.
func TestVerifyHandoffUnconfirmedDone(t *testing.T) {
	fact3 := "3. Staging deploy works (unconfirmed)"
	for _, tt := range []struct{ fact, want string }{
		{"3. PR #41 is merged. unconfirmed", `key facts 3 state as done what is unconfirmed ("merged")`},
		{"3. v2 released and live (unconfirmed)", `key facts 3 state as done what is unconfirmed ("released")`},
		{"3. **The flaky test is fixed.** unconfirmed", `("fixed")`},
		{"3. PR #41 reported merged, not checked. unconfirmed", ""},
		{"3. PR #41 may be merged by now. unconfirmed", ""},
		{"3. Is PR #41 merged? unconfirmed", ""},
		{"3. PR #41 isn’t merged. unconfirmed", ""},
		{"3. PR #41 merged. confirmed: PR #41", ""},
		// A wish, a plan or a rule is no claim of done
		{"3. The user wants the flaky test fixed. unconfirmed", ""},
		{"3. Keep PR #41 open until released. unconfirmed", ""},
		{"3. Retry once CI is green. unconfirmed", ""},
		{"3. Nothing is pushed to main directly. unconfirmed", ""},
		{"3. The batch must be done tonight. unconfirmed", ""},
		// Known limit: a hedge elsewhere in the fact passes it
		{"3. PR #41 merged, no conflicts. unconfirmed", ""},
	} {
		_, miss := VerifyHandoff(strings.Replace(goodHandoff, fact3, tt.fact, 1), []int{3, 12}, transcript, nil)
		if got := strings.Join(miss, "; "); tt.want == "" && got != "" || !strings.Contains(got, tt.want) {
			t.Errorf("%q: misses = %q, want %q", tt.fact, got, tt.want)
		}
	}
	if got := StatedDone(readFacts("1. The user is away. confirmed: said\n2. PR #41 is merged. unconfirmed\n")); got != `key facts 2 state as done what is unconfirmed ("merged"): word each as not checked ("reported merged, not checked") or as what is wanted ("wants it merged")` {
		t.Errorf("StatedDone = %q", got)
	}
}

// The handoff holds a ## Roles section with something under it.
func TestVerifyHandoffRoles(t *testing.T) {
	roles := "## Roles\nThe manager answers my workers' permission prompts and dialogs and relays my asks.\n\n"
	for _, tt := range []struct{ name, text, want string }{
		{"no roles section", strings.Replace(goodHandoff, roles, "", 1), "sections missing: ## Roles"},
		{"empty roles", strings.Replace(goodHandoff, roles, "## Roles\n\n", 1), "nothing under ## Roles"},
	} {
		_, miss := VerifyHandoff(tt.text, []int{3, 12}, transcript, nil)
		if got := strings.Join(miss, "; "); !strings.Contains(got, tt.want) {
			t.Errorf("%s: misses = %q, want %q", tt.name, got, tt.want)
		}
	}
	if !strings.Contains(SavePrompt("/s/h.md", transcript, ""), "every decision the user only spoke and every reminder you owe, with its time") {
		t.Error("the save prompt lacks the spoken decisions and reminders")
	}
	if !strings.Contains(SavePrompt("/s/h.md", transcript, ""), "Under ## Roles: who answers your workers' permission prompts and dialogs") {
		t.Error("save prompt doesn't say what goes under ## Roles")
	}
}

// "1.fact" with no space is read as fact 1; a wrapped line starting "2.5x" or "0.82.0" stays in the fact above.
func TestFactsNoSpace(t *testing.T) {
	fs := readFacts("1.The user is away. confirmed: said\n2)Deploy pending unconfirmed\n3. Build got\n2.5x faster since 0.81.\n0.82.0 is out. unconfirmed\n")
	var got []string
	for _, f := range fs {
		got = append(got, strconv.Itoa(f.N)+":"+f.Text+":"+f.Mark)
	}
	want := []string{"1:The user is away. confirmed: said:confirmed", "2:Deploy pending unconfirmed:unconfirmed", "3:Build got 2.5x faster since 0.81. 0.82.0 is out. unconfirmed:unconfirmed"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("facts = %q, want %q", got, want)
	}
}

// The caller's facts the boss can't fix are refused up front: unmarked, worded as done, a number twice, too many.
func TestCarriedMisses(t *testing.T) {
	if got := carriedMisses(readFacts("1. The user is away. confirmed: said\n2. Deploy pending unconfirmed\n")); len(got) > 0 {
		t.Errorf("good facts: %q", got)
	}
	var many strings.Builder
	for i := range MaxFacts + 1 {
		many.WriteString(strconv.Itoa(i+1) + ". fact unconfirmed\n")
	}
	for _, tt := range []struct{ text, want string }{
		{"1. The user is away.\n", `fact 1 ends in neither`},
		{"1. PR #41 is merged. unconfirmed\n", `key facts 1 state as done`},
		{"1. a unconfirmed\n1. b unconfirmed\n", "fact numbers used twice: 1"},
		{many.String(), "16 facts, at most 15"},
	} {
		if got := strings.Join(carriedMisses(readFacts(tt.text)), "; "); !strings.Contains(got, tt.want) {
			t.Errorf("%q: %q, want %q", tt.text, got, tt.want)
		}
	}
}
