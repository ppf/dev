package inbox

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
	"github.com/ppf/dev/internal/triage"
)

// LeaveOpen is the option an item's question offers beside its one option: picked, the item stays open.
const LeaveOpen = "Leave it open"

// itemQuestion matches an item's question in the manager's dialog: its first line "<project> #<n>: <item text>".
var itemQuestion = regexp.MustCompile(`^\S+ #\d+: `)

// compactOwed is owedLines of the coordinator in pane, with the manager's owedApprovals, "" for none.
func compactOwed(c *tmux.Client, pane string, now time.Time) (string, error) {
	b, ok, err := Coordinator(c, pane)
	if !ok || err != nil {
		return "", err
	}
	owed, err := owedLines(b.Box, now)
	if b.Name != Manager {
		return owed, err
	}
	lines, aerr := owedApprovals(c, b.Box, now)
	batches, terr := owedTriage(b.Box.socket)
	lines += batches
	if owed == "" && lines != "" {
		owed = owedHead
	}
	return owed + lines, errors.Join(err, aerr, terr)
}

// triageHead heads the manager's triage batches on a start other than a compaction's.
const triageHead = "[dev] Batches of uncertain cards a bot handed you wait for your verdicts:"

// triageOwed is triageHead and owedTriage's lines when pane is in the manager's session (manager); "" for none. By
// session name, not Coordinator: a fresh start's first SessionStart comes before dev registers the pane.
func triageOwed(c *tmux.Client, pane string) (owed string, manager bool, err error) {
	name, err := c.Run("display-message", "-p", "-t", pane, "#{session_name}")
	if err != nil || strings.TrimSpace(name) != Manager {
		return "", false, err
	}
	socket, err := c.Run("display-message", "-p", "-t", pane, "#{socket_path}")
	if err != nil {
		return "", true, err
	}
	lines, err := owedTriage(strings.TrimSpace(socket))
	if lines == "" {
		return "", true, err
	}
	return triageHead + lines, true, err
}

// owedTriage is a line, each after a newline, for every bot's batch of uncertain cards on the server at socket that
// waits for the manager's verdicts (dev agent triage).
func owedTriage(socket string) (string, error) {
	s, err := triage.Open(socket)
	if err != nil {
		return "", err
	}
	pending, err := s.Pending()
	var lines strings.Builder
	for _, b := range pending {
		fmt.Fprintf(&lines, "\n- %s's batch %s of %d uncertain cards waits for your verdict on each card: dev agent triage show %s, check them with their bosses, then dev agent triage verdict %s --input <file|->; never add them to your own list.",
			b.By, b.ID, len(b.Cards), b.ID, b.ID)
	}
	return lines.String(), err
}

// owedApprovals is a line, each after a newline, for every brief the user approved on a hand-on card that wasn't sent yet.
func owedApprovals(c *tmux.Client, b Box, now time.Time) (string, error) {
	socket, err := Socket(c)
	if err != nil {
		return "", err
	}
	store, err := OpenHandoffs(socket)
	if err != nil {
		return "", err
	}
	all, err := store.readApprovals()
	// A message typed since may withdraw it, and the summary may have lost it
	typed, terr := b.UserPrompt()
	var lines strings.Builder
	for _, a := range all {
		if a.ConsumedAt == 0 && a.RevokedAt == 0 && now.Unix() < a.ExpiresAt {
			fmt.Fprintf(&lines, "\n- The user approved handing %q on to %s (card #%d), not sent on that approval yet: unless that work already went or they withdrew it, send its brief file unchanged with --kind work --approval %s; its path lost, write exactly this text to a file: %q.", FirstLine(a.Brief), a.TargetBoss, a.AskID, a.ID, a.Brief)
			if typed != nil && !typed.Pick && typed.At >= a.IssuedAt {
				fmt.Fprintf(&lines, " The user typed since: %q.", typed.Text)
			}
		}
	}
	return lines.String(), errors.Join(err, terr)
}

const owedHead = "[dev] Owed from before the compaction:"

// owedLines is what the coordinator of inbox b still owes that a compaction's summary may lose, one line each: the user's
// pick not yet relayed on an item or a hand-on question (each question of several on its own), with what they typed
// since, and the items marked asked in it now (dev todo asking); "" for none. Only the manager has picks and marks. A
// failed read leaves out only its own lines.
func owedLines(b Box, now time.Time) (string, error) {
	var lines []string
	pick, perr := b.LatestPick()
	switch {
	case perr != nil || pick == nil || !pick.Pick:
	case pick.HandOnMixed:
		lines = append(lines, "- The user's last dialog held a hand-on question beside others: nothing in it is relayed; its items' cards stay open, and for the work "+PutUpCard+".")
	case len(pick.Asks) == 0:
		lines = append(lines, owedPick(Asked{Question: pick.Question, Answer: pick.Answer, Typed: pick.Typed, Spent: pick.Spent}, b.socket)...)
	default:
		for _, a := range pick.Asks {
			lines = append(lines, owedPick(a, b.socket)...)
		}
	}
	if len(lines) > 0 {
		// A message typed since may withdraw or change the pick, and the summary may have lost it
		if typed, err := b.UserPrompt(); err != nil {
			perr = err
		} else if typed != nil && !typed.Pick && typed.At >= pick.At {
			lines = append(lines, fmt.Sprintf("- The user typed after that pick: %q: if it withdraws or changes the pick, don't act on it: an item's card stays open, for a hand-on %s.", typed.Text, PutUpCard))
		}
	}
	asking, aerr := b.Asking(now)
	for _, a := range withoutBot(asking, b.socket) {
		lines = append(lines, fmt.Sprintf("- %s #%d %q is marked asked in manager now, with no pick since: its card is there: name it to the user if it is still open (dev todo show --print).", a.Boss, a.ID, a.Text))
	}
	err := errors.Join(perr, aerr)
	if len(lines) == 0 {
		return "", err
	}
	return owedHead + "\n" + strings.Join(lines, "\n"), err
}

// owedPick is the line for a, one question of the user's pick, when it is owed: unspent, answered, on an item (other
// than LeaveOpen, as dev todo answer takes it) or a hand-on question (other than DropIt).
func owedPick(a Asked, socket string) []string {
	line := FirstLine(a.Question)
	switch {
	case a.Spent || a.Answer == "":
	case IsHandOn(a.Question, nil):
		switch {
		case !a.Typed && IsPicked(a.Answer, HandItOn):
			return []string{fmt.Sprintf("- The user picked %q on this hand-on question, not sent yet: send the brief it holds with --kind work: %q", HandItOn, a.Question)}
		case a.Typed || !IsPicked(a.Answer, DropIt):
			return []string{fmt.Sprintf("- The user corrected the hand-on question %q with %q: revise and %s.", line, a.Answer, PutUpCard)}
		}
	case itemQuestion.MatchString(line) && todo.BotOn("boss-"+strings.TrimPrefix(line[:strings.Index(line, " #")], "boss-"), socket):
		// Its asks go to OpenBot since: dev refuses the relay
	case itemQuestion.MatchString(line) && !strings.EqualFold(a.Answer, LeaveOpen):
		return []string{fmt.Sprintf("- The user picked %q on %q, not relayed yet: relay it with dev todo answer --via manager.", a.Answer, line)}
	}
	return nil
}
