package skill

import (
	"strings"
	"testing"
)

func TestManagerDayRules(t *testing.T) {
	manager, err := Text("dev-agents-manager")
	if err != nil {
		t.Fatal(err)
	}
	for _, rule := range []string{
		"kończymy", "Rano YYYY-MM-DD", "next local calendar day", "--on boss", "--replaces", "dev todo note state",
		"unanswered questions", "meetings", "deadlines", "your own list", "only free bosses", "This turn is read-only.",
		"Start no work or bosses, send nothing and approve nothing",
		"leave the plan open", "no consent", "Keep every hand-on and decision gate", "reconcile",
	} {
		if !strings.Contains(manager, rule) {
			t.Errorf("manager missing %q", rule)
		}
	}
	if strings.Contains(DevAgents, "Rano YYYY-MM-DD") {
		t.Fatal("manager procedure leaked to project bosses")
	}
}
