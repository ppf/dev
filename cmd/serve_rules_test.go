package cmd

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/ppf/dev/internal/rules"
	"github.com/ppf/dev/internal/serve"
)

func TestManagerRules(t *testing.T) {
	rulesDir, stateDir := setupRulesEnv(t)
	writeTestRule(t, rulesDir, "_all", "7.md", sampleRule("local_check", "Ponowienie", "Zdanie.", "Raz."))
	writeTestRule(t, rulesDir, "shop", "12.md", sampleRule("work_order", "Literówki", "Od razu.", ""))
	writeTestRule(t, rulesDir, "blog", "18.md", sampleRule("draft", "Zdjęcia", "Z katalogu.", ""))
	writeTestRule(t, rulesDir, "blog", "21.md", "no frontmatter\u202e here\r\n")
	writeTestRule(t, rulesDir, "shop", "30.md", sampleRule("work_order", "Wycofana", "Zdanie.", ""))
	gone := writeTestRule(t, rulesDir, "shop", "31.md", sampleRule("work_order", "Usunięta", "Zdanie.", "Stary tekst."))
	// Scopes the filter can't take, or whose name hides a character: their rules show, the filter doesn't offer them
	writeTestRule(t, rulesDir, "_old", "40.md", sampleRule("work_order", "Stara", "Zdanie.", ""))
	writeTestRule(t, rulesDir, "sh\u202eop", "41.md", sampleRule("work_order", "Ukryta", "Zdanie.", ""))
	store, err := rules.DefaultStore()
	if err != nil {
		t.Fatal(err)
	}
	approve := func(scope string, n int) {
		t.Helper()
		found, err := store.Find(n)
		if err != nil || len(found) != 1 {
			t.Fatalf("find %d: %v %v", n, found, err)
		}
		if _, err := store.Approve(scope, n, found[0].SHA256, "cli"); err != nil {
			t.Fatal(err)
		}
	}
	approve("_all", 7)
	approve("shop", 12)
	approve("shop", 30)
	approve("shop", 31)
	if found, _ := store.Find(30); len(found) == 1 {
		if _, err := store.Withdraw("shop", 30, found[0].ApprovedSHA256, "cli"); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Remove(gone); err != nil {
		t.Fatal(err)
	}
	writeTestRule(t, rulesDir, "_all", "7.md", sampleRule("local_check", "Ponowienie", "Zdanie.", "Trzy razy."))

	res, err := managerRules("")
	if err != nil {
		t.Fatal(err)
	}
	by := map[int]serve.ManagerRule{}
	for _, r := range res.Rules {
		n, err := strconv.Atoi(r.Number)
		if err != nil {
			t.Fatalf("rule number %q: %v", r.Number, err)
		}
		by[n] = r
	}
	if len(res.Rules) != 8 || res.Damaged || strings.Join(res.Projects, ",") != "blog,shop" {
		t.Fatalf("every rule: %d rules, damaged %v, projects %v", len(res.Rules), res.Damaged, res.Projects)
	}
	changed := by[7]
	if changed.State != "changed" || changed.Scope != "_all" || changed.ApprovedAt == nil || changed.ApprovedVia != "cli" ||
		!strings.Contains(changed.Diff, "-Raz.") || !strings.Contains(changed.Diff, "+Trzy razy.") || !strings.Contains(changed.Text, "Trzy razy.") {
		t.Errorf("a rule changed after its approval: %+v", changed)
	}
	if a := by[12]; a.State != "active" || a.Name != "Literówki" || a.Type != "work_order" || a.Pick != "recommended" || a.Summary != "Od razu." || a.Diff != "" ||
		!strings.Contains(a.Text, "## "+rules.Sections[0]) || a.Unseen {
		t.Errorf("an active rule: %+v", a)
	}
	if w := by[18]; w.State != "waiting" || w.ApprovedAt != nil {
		t.Errorf("a rule nobody approved: %+v", w)
	}
	bad := by[21]
	if bad.State != "invalid" || bad.Reason == "" || bad.Name != "21.md" || !bad.Unseen || !strings.Contains(bad.Text, "[U+202E]") || strings.ContainsAny(bad.Text, "\u202e\r") {
		t.Errorf("a broken rule with a character nobody sees: %+v", bad)
	}
	if w := by[30]; w.State != "withdrawn" || w.WithdrawnAt == nil || w.WithdrawnVia != "cli" || w.ApprovedAt == nil {
		t.Errorf("a withdrawn rule: %+v", w)
	}
	if d := by[31]; d.State != "deleted" || !strings.Contains(d.Text, "Stary tekst.") || d.Name != "Usunięta" {
		t.Errorf("a rule whose file is gone, with its last approved text: %+v", d)
	}
	if h := by[41]; !h.Unseen || h.Scope != "sh[U+202E]op" {
		t.Errorf("a scope with a character nobody sees: %+v", h)
	}
	raw, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), rulesDir) || strings.Contains(string(raw), `"path"`) {
		t.Errorf("the answer names a path on this machine:\n%s", raw)
	}

	res, err = managerRules("shop")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Rules) != 4 || res.Rules[0].Number != "7" || res.Rules[1].Number != "12" || strings.Join(res.Projects, ",") != "blog,shop" {
		t.Errorf("one project: %+v, projects %v; want its rule, the rule of all projects, and every project to pick from", res.Rules, res.Projects)
	}
	for _, bad := range []string{"../shop", "_old"} {
		var ref serve.Refused
		if _, err = managerRules(bad); !errors.As(err, &ref) || ref.Code != http.StatusBadRequest {
			t.Errorf("project %q is no name: %v, want a 400", bad, err)
		}
	}

	// The rules' approvals nobody can read: an error with the rules, none of them in use, and never an empty list
	if err := os.WriteFile(filepath.Join(stateDir, "rules", "approvals.jsonl"), []byte("corrupt\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, project := range []string{"", "shop"} {
		res, err = managerRules(project)
		if err != nil || !res.Damaged || len(res.Rules) == 0 {
			t.Fatalf("damaged approvals, project %q: %+v, %v", project, res, err)
		}
		for _, r := range res.Rules {
			if r.State != "invalid" || (r.Number != "21" && r.Number != "40" && r.Number != "41" && r.Reason != "its approvals can't be read") {
				t.Errorf("damaged approvals: rule %s is %s, reason %q; want invalid, without the file's path", r.Number, r.State, r.Reason)
			}
		}
	}

	// A rules folder nobody can read is an error too
	if err := os.RemoveAll(rulesDir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rulesDir, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if res, err = managerRules(""); err == nil {
		t.Errorf("a rules folder that is a file: %+v, want an error", res)
	}
}

// A rule's number goes to the page as its digits: a JSON number past 2^53 would reach it as another rule's.
func TestManagerRuleNumberIsText(t *testing.T) {
	rulesDir, _ := setupRulesEnv(t)
	writeTestRule(t, rulesDir, "shop", "9007199254740993.md", sampleRule("work_order", "Wielka", "Zdanie.", ""))
	writeTestRule(t, rulesDir, "shop", "x.md", "no number\n")
	res, err := managerRules("")
	if err != nil || len(res.Rules) != 2 {
		t.Fatalf("rules: %+v, %v", res.Rules, err)
	}
	raw, err := json.Marshal(res.Rules)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(raw); strings.Count(got, `"number"`) != 1 || !strings.Contains(got, `"number":"9007199254740993"`) {
		t.Errorf("the rules' numbers: %s; want the big one as a string of its digits and none for the file without a number", got)
	}
}
