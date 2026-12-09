package skill

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestProgressAndFromRules(t *testing.T) {
	modSkill, err := os.ReadFile(filepath.Join("..", "..", "mods", "dev-board", "skills", "boss", "SKILL.md"))
	if err != nil {
		t.Fatalf("read mod boss skill: %v", err)
	}
	all := map[string]string{
		"dev-agents":   DevAgents,
		"desktop-boss": DesktopBoss,
		"dev-board":    string(modSkill),
	}
	for name, text := range all {
		for _, want := range []string{
			"`--from <batch>`",
			"`add --replaces <n> --from <batch>`",
			"**Workers say progress:**",
			"dev agent progress --done",
		} {
			if !strings.Contains(text, want) {
				t.Errorf("%s SKILL.md missing %q", name, want)
			}
		}
	}
}
