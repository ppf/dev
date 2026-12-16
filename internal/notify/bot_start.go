package notify

import (
	"cmp"
	"fmt"
	"os/exec"
	"strings"

	"github.com/ppf/dev/internal/tmux"
)

// BotStartNotice describes a committed bot-initiated card start for immediate macOS notification.
type BotStartNotice struct {
	Project    string
	ID         int
	Title      string
	By         string
	AddedBy    string // "bot:<name>" or "user/boss" (empty defaults to "użytkownik/boss")
	BossClosed bool
	Receiver   string
	RequestID  string
	BundleID   string
}

// BotStart sends an immediate macOS notification for a committed bot-initiated card start.
// Unlike dialog notifications, it does not skip when a tmux pane is in view ("every start is visible at once").
// It respects the tmux server's global @dev_notify = off option when a server is running, and works even when the boss is closed.
// Returns sent=false, err=nil when @dev_notify is off.
func BotStart(c *tmux.Client, ev BotStartNotice) (bool, error) {
	var activate, execute string
	if c != nil {
		if val, err := c.Run("show-option", "-gv", "@dev_notify"); err == nil {
			switch strings.TrimSpace(val) {
			case "off":
				return false, nil
			case "", "on":
			default:
				return false, fmt.Errorf("notify: @dev_notify is %q, want on or off", strings.TrimSpace(val))
			}
		}
		if val, err := c.Run("show-option", "-gv", "@dev_notify_activate"); err == nil {
			activate = strings.TrimSpace(val)
		}
		if ev.Receiver != "" {
			if sock, err := c.Run("display-message", "-p", "-t", tmux.SessionTarget(ev.Receiver), "#{socket_path}"); err == nil {
				if s := strings.TrimSpace(sock); s != "" {
					if tmuxBin, lerr := exec.LookPath("tmux"); lerr == nil {
						execute = tmux.ShellJoin(tmuxBin, "-S", s, "switch-client", "-t", tmux.SessionTarget(ev.Receiver))
					}
				}
			}
		}
	}

	added := strings.TrimSpace(ev.AddedBy)
	if added == "" || added == "user/boss" {
		added = "użytkownik/boss"
	}
	subtitle := "dodane przez: " + added
	if ev.BossClosed {
		subtitle += " · boss zamknięty → " + cmp.Or(ev.Receiver, "manager")
	}
	title := clean(fmt.Sprintf("%s · %s uruchomił #%d", ev.Project, ev.By, ev.ID))
	msg := cmp.Or(clean(ev.Title), fmt.Sprintf("#%d", ev.ID))
	group := clean(fmt.Sprintf("dev-bot-start-%s-%d-%s", ev.Project, ev.ID, ev.RequestID))

	args := []string{
		"-title", title,
		"-subtitle", clean(subtitle),
		"-message", msg,
		"-group", group,
		"-sound", "default",
	}
	if execute != "" {
		args = append(args, "-execute", execute)
	}
	if app := cmp.Or(activate, ev.BundleID); app != "" {
		args = append(args, "-activate", app)
	}
	if err := send(args); err != nil {
		return false, err
	}
	return true, nil
}
