package notify

import (
	"context"
	"fmt"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Sent is a notification of dev's about a pane or a card, as Notification Centre shows it.
type Sent struct {
	Group  string
	Server string // the tmux server's pid, "" in a group only a test's stand-in tmux gives
	Pane   string // "" for a card's
	Card   Card   // Boss and ID only
	Failed bool
	At     time.Time
}

// sentGroup are buildArgs's groups; those of dev channels and dev manager are no session's.
var sentGroup = regexp.MustCompile(`^dev-(\d*)-(?:(%\d+)|card-(.+)-(\d+))$`)

// List is dev's shown notifications in group, "ALL" for every one; a row it can't read is left out.
func List(ctx context.Context, group string) ([]Sent, error) {
	out, err := runNotifier(ctx, "-list", group)
	if err != nil {
		return nil, err
	}
	var sent []Sent
	for line := range strings.Lines(out) {
		// Group, title, subtitle, message, delivered at
		f := strings.Split(strings.TrimSuffix(line, "\n"), "\t")
		m := sentGroup.FindStringSubmatch(f[0])
		if m == nil || len(f) != 5 {
			continue
		}
		at, err := time.Parse("2006-01-02 15:04:05 -0700", f[4])
		if err != nil {
			continue
		}
		s := Sent{Group: m[0], Server: m[1], Pane: m[2], Failed: f[2] == failedSubtitle, At: at.UTC()}
		if s.Pane == "" {
			id, err := strconv.Atoi(m[4])
			if err != nil {
				continue
			}
			s.Card = Card{Boss: m[3], ID: id}
		}
		sent = append(sent, s)
	}
	return sent, nil
}

// Remove takes group's notification out of Notification Centre.
func Remove(ctx context.Context, group string) error {
	_, err := runNotifier(ctx, "-remove", group)
	return err
}

func runNotifier(ctx context.Context, args ...string) (string, error) {
	bin, err := Notifier()
	if err != nil {
		return "", err
	}
	out, err := exec.CommandContext(ctx, bin, args...).Output()
	if err != nil {
		return "", fmt.Errorf("notify: terminal-notifier %s: %w", args[0], err)
	}
	return string(out), nil
}
