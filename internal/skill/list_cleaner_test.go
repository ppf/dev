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
		"take the 40 with the oldest last check",
		"28 days ago or more",
		"The user's own items (`assignee.kind` is `you`)",
		"Asks (an item with `options`).",
		"Items waiting on a person (`waiting_for`) or on an open ask (`waits_on`).",
		"replaces N's details, so give its whole current text",
		"lines of its own that still hold",
		"That item is `keep`, named by its number only",
		"right before each tick read the list again",
		"A pick covers only the `ask.tsv` of the folder named in the question it answers",
		"every open ask whose `for` is the item, by number and the `added`",
		"no open ask on the item that the line doesn't name as in 4",
		"counts as named only with the same number and the same `added`",
		"Each such group has one survivor",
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
