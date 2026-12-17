package notify

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/ppf/dev/internal/tmux"
)

// CardCmd is the hidden dev command a card's timer runs.
const CardCmd = "notify-card"

// Card is a new ask on Boss's list that the user answers: its number, question, and when it was put (unix seconds), as
// item numbers restart once a list empties.
type Card struct {
	Boss    string
	ID      int
	Text    string
	Created int64
}

// NewCard notifies once of card, just put on a list from pane: at once, or after AnswerLimit by a timer, if still open
// then, when a running boss above may settle it, the pane is in view or sending failed.
func NewCard(c *tmux.Client, pane string, card Card, bundleID string) error {
	p, err := tmux.Display[paneView](c, pane)
	if err != nil {
		return err
	}
	if off, err := p.off(); off || err != nil {
		return err
	}
	if _, err := exec.LookPath(notifier); err != nil {
		return nil // The hooks' notifications report it: not again at each ask
	}
	under, perr := parentRuns(c, p)
	if !under {
		// Also when the lookup failed: a notification too many is better than none
		err := SendCard(c, pane, card, bundleID)
		if err == nil {
			return perr
		}
		if !errors.Is(err, ErrInView) {
			perr = errors.Join(perr, err)
		}
	}
	return errors.Join(perr, CardLater(c, pane, card, AnswerLimit, bundleID))
}

// SendCard sends card's notification, its click going to pane; ErrInView with that in view.
func SendCard(c *tmux.Client, pane string, card Card, bundleID string) error {
	tmuxBin, err := exec.LookPath("tmux")
	if err != nil {
		return fmt.Errorf("notify: %w", err)
	}
	n := note{Title: card.Boss, Subtitle: "Needs your answer", Message: cmp.Or(clean(card.Text), "A question for you"), Sound: true,
		// Its own: a later card or prompt of the pane doesn't take its place
		Group: "card-" + card.Boss + "-" + strconv.Itoa(card.ID)}
	args, _, ok, err := buildArgs(c, pane, n, tmuxBin, bundleID, nil)
	if err != nil || !ok {
		return err
	}
	return send(args)
}

// CardLater sets a timer of the tmux server that checks on card after d (CardCmd).
func CardLater(c *tmux.Client, pane string, card Card, d time.Duration, bundleID string) error {
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("notify: %w", err)
	}
	return runLater(c, pane, d, "PATH="+os.Getenv("PATH"), "__CFBundleIdentifier="+bundleID, exe, CardCmd,
		pane, card.Boss, strconv.Itoa(card.ID), strconv.FormatInt(card.Created, 10))
}

// runLater has the tmux server run argv, its leading words variables, after d.
func runLater(c *tmux.Client, pane string, d time.Duration, argv ...string) error {
	// run-shell expands formats, and would open the job's output over the pane
	delay := strconv.Itoa(int(d / time.Second))
	cmd := "env TMUX=#{q:socket_path},#{pid},0 " + strings.ReplaceAll(tmux.ShellJoin(argv...), "#", "##") + " >/dev/null 2>&1 || :"
	if pane != "" {
		_, err := c.Run("run-shell", "-b", "-d", delay, "-t", pane, cmd)
		if err == nil || !strings.Contains(err.Error(), "can't find pane") {
			return err
		}
	}
	target, err := livePane(c)
	if err != nil {
		return err
	}
	_, err = c.Run("run-shell", "-b", "-d", delay, "-t", target, cmd)
	return err
}

func livePane(c *tmux.Client) (string, error) {
	out, err := c.Run("list-panes", "-a", "-F", "#{pane_id}")
	if err != nil {
		return "", err
	}
	for line := range strings.SplitSeq(out, "\n") {
		if p := strings.TrimSpace(line); p != "" {
			return p, nil
		}
	}
	return "", errors.New("notify: no live tmux pane for timer")
}
