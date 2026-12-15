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
		"unanswered questions", "meetings", "deadlines", "your own list", "only free bosses", "both reasons, a manager close today vetoes the start",
		"only for already agreed work or an open item whose text explicitly names today",
		"rule out concurrent writers and changes, leave it open", "no consent", "Keep every hand-on and decision gate", "reconcile",
	} {
		if !strings.Contains(manager, rule) {
			t.Errorf("manager missing %q", rule)
		}
	}
	if strings.Contains(devAgentsBoss, "Rano YYYY-MM-DD") {
		t.Fatal("manager procedure leaked to project bosses")
	}
}
