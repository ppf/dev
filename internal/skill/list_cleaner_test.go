package skill

import (
	"os"
	"strings"
	"testing"
)

func TestListCleaner(t *testing.T) {
	file, err := os.ReadFile("list-cleaner.md")
	if err != nil {
		t.Fatal(err)
	}
	text, err := Text("list-cleaner")
	if err != nil || text != string(file) {
		t.Fatalf("Text(list-cleaner) = %.40q, %v, want list-cleaner.md", text, err)
	}
	for _, want := range []string{
		"**Claude only,** in every project",
		"**Read only.**",
		"`dev memory show <project> list-cleaner`",
		"At most 40 a week",
		"28 days ago or more",
		"The user's own items (`assignee.kind` is `you`)",
		"Asks (an item with `options`).",
		"Items waiting on a person (`waiting_for`) or on an open ask (`waits_on`).",
		"replaces N's details, so give its whole current text",
		"carry over its items that are still open",
		"**a link to a merged PR.**",
		"**a version or a date that has passed.**",
		"at most 300 characters",
		"`dev todo done <n> --result '<the result line>'`",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("list-cleaner skill: missing %q", want)
		}
	}
	for name, text := range map[string]string{"dev-agents/SKILL.md": DevAgents, "dev-agents-manager.md": DevAgentsManager} {
		if !strings.Contains(text, "`dev agent skill list-cleaner`") {
			t.Errorf("%s doesn't point to the list-cleaner skill", name)
		}
	}
}
