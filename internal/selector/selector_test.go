package selector

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ppf/dev/internal/agent"
)

var (
	opusMedium   = Option{"claude", "opus", "medium"}
	opusHigh     = Option{"claude", "opus", "high"}
	sonnetMedium = Option{"claude", "sonnet", "medium"}
	haiku        = Option{"claude", "haiku", ""}
	codexSol     = Option{"codex", "gpt-6.2-sol", "medium"}
	codexAstra   = Option{"codex", "gpt-6.2-astra", "high"}
	agyMedium    = Option{"agy", "gemini-4-hydrogen-medium", ""}
)

// TestResolvePick is each kind's pick on a project with no agents entry (Claude only) and on one allowing codex and agy.
func TestResolvePick(t *testing.T) {
	both := []string{"codex", "agy"}
	tests := []struct {
		kind   string
		agents []string
		want   Option
	}{
		{PeopleText, nil, opusMedium},
		{PeopleText, both, opusMedium},
		{Feature, nil, opusMedium},
		{Feature, both, opusMedium},
		{Hardest, nil, opusHigh},
		{Hardest, both, opusHigh},
		{ScopedCode, nil, sonnetMedium},
		{ScopedCode, both, codexSol},
		{ScopedCode, []string{"agy"}, sonnetMedium},
		{Notes, nil, sonnetMedium},
		{Notes, both, sonnetMedium},
		{Easy, nil, haiku},
		{Easy, both, haiku},
		{SkillRun, nil, sonnetMedium},
		{SkillRun, both, sonnetMedium},
	}
	for _, tt := range tests {
		got, err := Resolve(Request{Kind: tt.kind, Agents: tt.agents})
		if err != nil {
			t.Errorf("%s with %v: %v", tt.kind, tt.agents, err)
			continue
		}
		if got.Pick != tt.want || got.Start != tt.want {
			t.Errorf("%s with %v: pick %v, start %v; want %v", tt.kind, tt.agents, got.Pick, got.Start, tt.want)
		}
		for _, alt := range got.Alternatives {
			if alt.Agent != "claude" && !slices.Contains(tt.agents, alt.Agent) {
				t.Errorf("%s with %v: alternative %v not allowed", tt.kind, tt.agents, alt)
			}
		}
	}
}

func TestResolveChoice(t *testing.T) {
	both := []string{"codex", "agy"}
	tests := []struct {
		name     string
		req      Request
		want     Option
		override bool
		wantErr  string
	}{
		{name: "codex alternative inside the row", req: Request{Kind: Feature, Agents: both, Agent: "codex"}, want: codexAstra},
		{name: "agy alternative inside the row", req: Request{Kind: ScopedCode, Agents: both, Agent: "agy"}, want: agyMedium},
		{name: "claude alternative to the codex pick", req: Request{Kind: ScopedCode, Agents: both, Agent: "claude"}, want: sonnetMedium},
		{name: "effort alone keeps the pick's agent", req: Request{Kind: Feature, Agents: both, Effort: "high"}, wantErr: "outside the feature row"},
		{name: "effort alone with override stays claude", req: Request{Kind: Feature, Agents: both, Effort: "high", Override: "fell short"},
			want: Option{"claude", "opus", "high"}, override: true},
		{name: "effort alone keeps the pick's model", req: Request{Kind: Hardest, Effort: "medium"}, wantErr: "claude opus medium is outside the hardest row"},
		{name: "agent and effort reach another model of the row", req: Request{Kind: Hardest, Agent: "claude", Effort: "medium"}, want: Option{"claude", "fable", "medium"}},
		{name: "model inside the row", req: Request{Kind: SkillRun, Model: "opus"}, want: opusMedium},
		{name: "disallowed agent", req: Request{Kind: ScopedCode, Agent: "codex"}, wantErr: "doesn't allow codex"},
		{name: "disallowed agent with override", req: Request{Kind: ScopedCode, Agent: "codex", Override: "user asked"}, wantErr: "doesn't allow codex"},
		{name: "override inside the allow-list", req: Request{Kind: Notes, Agents: both, Agent: "codex", Model: "gpt-6.2-astra", Effort: "xhigh", Override: "user asked"},
			want: Option{"codex", "gpt-6.2-astra", "xhigh"}, override: true},
		{name: "override fills the agent's row model", req: Request{Kind: ScopedCode, Agent: "claude", Effort: "high", Override: "fell short"},
			want: Option{"claude", "sonnet", "high"}, override: true},
		{name: "override with an agent the row lacks needs a model", req: Request{Kind: SkillRun, Agents: both, Agent: "agy", Override: "user asked"}, wantErr: "the skill-run row has no agy option"},
		{name: "override with an agent the row lacks and a model", req: Request{Kind: SkillRun, Agents: both, Agent: "agy", Model: "gemini-4-hydrogen-high", Override: "user asked"},
			want: Option{"agy", "gemini-4-hydrogen-high", ""}, override: true},
		{name: "grok override starts on grok's own model", req: Request{Kind: Feature, Agents: []string{"grok"}, Agent: "grok", Override: "user asked"},
			want: Option{"grok", "", ""}, override: true},
		{name: "another agent's model without --agent", req: Request{Kind: Feature, Model: "gpt-6.2-astra", Override: "try it"}, wantErr: "--model gpt-6.2-astra is codex's, not claude's: pass --agent codex"},
		{name: "another agent's model with --agent", req: Request{Kind: Feature, Agent: "claude", Model: "gpt-6.2-sol", Override: "try it"}, wantErr: "--model gpt-6.2-sol is codex's, not claude's"},
		{name: "override for a choice inside the row", req: Request{Kind: Feature, Agent: "claude", Model: "opus", Override: "why"}, wantErr: "inside the feature row"},
		{name: "blank override", req: Request{Kind: Feature, Model: "fable", Override: "  "}, wantErr: "--override needs a reason"},
		{name: "unknown kind", req: Request{Kind: "chores"}, wantErr: `unknown --kind "chores"`},
		{name: "unknown agent in entry", req: Request{Kind: Feature, Agents: []string{"codx"}}, wantErr: `unknown agent "codx"`},
		{name: "drafts refused", req: Request{Kind: Feature, Agents: []string{"codex:drafts"}}, wantErr: "drafts"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Resolve(tt.req)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got.Start != tt.want || (got.Override != "") != tt.override {
				t.Fatalf("start %v, override %q; want %v, override %v", got.Start, got.Override, tt.want, tt.override)
			}
		})
	}
}

// TestTable checks every row starts on Claude (the pick wherever no other agent is allowed) and takes only
// known agents and efforts.
func TestTable(t *testing.T) {
	if len(Table) != len(Kinds()) {
		t.Fatalf("Kinds %v for %d rows", Kinds(), len(Table))
	}
	for _, row := range Table {
		if !slices.ContainsFunc(row.Options, func(o Option) bool { return o.Agent == "claude" }) {
			t.Errorf("%s: no Claude option", row.Kind)
		}
		for _, o := range row.Options {
			if !slices.Contains(known, o.Agent) || o.Model == "" {
				t.Errorf("%s: option %v", row.Kind, o)
			}
			if o.Agent == "agy" && o.Effort != "" {
				t.Errorf("%s: agy's effort is in its model slug, not %q", row.Kind, o.Effort)
			}
			efforts := agent.Efforts
			if o.Agent == agent.Codex {
				efforts = agent.CodexEfforts
			}
			if o.Effort != "" && !slices.Contains(efforts, o.Effort) {
				t.Errorf("%s: option %v: effort not in %v", row.Kind, o, efforts)
			}
		}
	}
}

func TestLog(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	delivered := true
	for _, e := range []Entry{
		{Event: "start", Session: "dev-a", Kind: "none", Agent: "claude"},
		{Event: "close", Session: "dev-a", Delivered: &delivered},
	} {
		if err := Log(e); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := os.ReadFile(filepath.Join(os.Getenv("XDG_STATE_HOME"), "dev", "selector.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 2 {
		t.Fatalf("log = %q, want 2 lines", raw)
	}
	var e Entry
	if err := json.Unmarshal([]byte(lines[1]), &e); err != nil || e.Event != "close" || e.Delivered == nil || !*e.Delivered || e.Time.IsZero() {
		t.Fatalf("line 2 = %s (%v)", lines[1], err)
	}
}
