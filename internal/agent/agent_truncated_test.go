package agent

import (
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/tmux"
)

func TestAgyPermissionTruncation(t *testing.T) {
	now = func() time.Time { return time.Unix(100, 0) }
	t.Cleanup(func() { now = time.Now })

	// Command of 400 characters: q.Truncated should be true and q.Command should be 300 runes ending in …
	longCommand := strings.Repeat("x", 400)
	c := tmux.NewFake(func(args []string) (string, error) {
		if args[0] == "display-message" {
			return "agy-dialog-100000000000\n", nil
		}
		return "", nil
	})
	q, recorded, err := AgyPermission(c, "%1", "50", "7", "55", "Bash", longCommand, "Run this command?")
	if err != nil || !recorded {
		t.Fatalf("AgyPermission(long command) = %+v, %v, %v", q, recorded, err)
	}
	if !q.Truncated {
		t.Error("400-char command: Truncated=false, want true")
	}
	if len([]rune(q.Command)) != 300 {
		t.Errorf("400-char command: Command length = %d runes, want 300", len([]rune(q.Command)))
	}
	if !strings.HasSuffix(q.Command, "…") {
		t.Error("400-char command: Command doesn't end with …")
	}

	// Command of 300 characters: q.Truncated should be false and q.Command unchanged
	exactCommand := strings.Repeat("y", 300)
	c2 := tmux.NewFake(func(args []string) (string, error) {
		if args[0] == "display-message" {
			return "agy-dialog-100000000000\n", nil
		}
		return "", nil
	})
	q2, recorded2, err2 := AgyPermission(c2, "%1", "50", "7", "55", "Bash", exactCommand, "Run this command?")
	if err2 != nil || !recorded2 {
		t.Fatalf("AgyPermission(exact command) = %+v, %v, %v", q2, recorded2, err2)
	}
	if q2.Truncated {
		t.Error("300-char command: Truncated=true, want false")
	}
	if q2.Command != exactCommand {
		t.Error("300-char command: Command changed, want unchanged")
	}

	// Title over 300 characters should also set Truncated
	longTitle := strings.Repeat("z", 400)
	shortCommand := "echo ok"
	c3 := tmux.NewFake(func(args []string) (string, error) {
		if args[0] == "display-message" {
			return "agy-dialog-100000000000\n", nil
		}
		return "", nil
	})
	q3, recorded3, err3 := AgyPermission(c3, "%1", "50", "7", "55", "Bash", shortCommand, longTitle)
	if err3 != nil || !recorded3 {
		t.Fatalf("AgyPermission(long title) = %+v, %v, %v", q3, recorded3, err3)
	}
	if !q3.Truncated {
		t.Error("400-char title: Truncated=false, want true")
	}
}
