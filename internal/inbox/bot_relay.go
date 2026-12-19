package inbox

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ppf/dev/internal/openbot"
	"github.com/ppf/dev/internal/todo"
)

// noteEscapes are the ones skill.OpenBotAskRule names; strconv.Quote would also rewrite a no-break space or a joined emoji.
var noteEscapes = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`, "\u2028", `\n`, "\u2029", `\n`, "\t", `\t`)

// AnswerBot is Answer passed on by OpenBot: the user's words and the answer each as a quoted, escaped string, so
// neither reads as part of the other.
func AnswerBot(id int, text, answer, quote string) Note {
	n := Answer(id, text, answer)
	n.Text = fmt.Sprintf(`%s via OpenBot ("%s"): "%s"`, answerPrefix(id, text), noteEscapes.Replace(quote), noteEscapes.Replace(answer))
	return n
}

// CheckBotText refuses text OpenBot passes on as CheckText does, and text that isn't UTF-8.
func CheckBotText(text string) error { return checkBotText(text) }

// DeliverRelays puts the user's answers through OpenBot (todo.Store.RelayBot) and the Auto Mode decisions
// (todo.Store.AutoDecide) that b's list still holds in b's inbox,
// each once, also with the project's bot off since.
func (b Boss) DeliverRelays(list todo.Store, now time.Time) error {
	dir := filepath.Dir(b.Box.path)
	return list.DeliverRelays(filepath.Base(b.Box.path), func(box, id string) (bool, error) {
		if !filepath.IsLocal(box) || filepath.Base(box) != box {
			return false, errors.New("invalid inbox of a pending OpenBot answer")
		}
		had, err := Box{path: filepath.Join(dir, box)}.HasRelay(id)
		if !had || err != nil {
			return false, err
		}
		return true, openbot.SyncDir(dir)
	}, func(id string, r todo.RelayNote) error {
		n := AnswerBot(r.Item, r.Text, r.Answer, r.Quote)
		if r.Auto != "" {
			n = AnswerAutoSettled(r.Item, r.Text, r.Answer, r.Auto, r.Commit)
		}
		n.Key = relayKey(id)
		return b.Box.update(func(s *state) error {
			if !s.hasRelay(id) {
				s.add(n, now)
				s.Relayed = append(s.Relayed, id)
			}
			return nil
		})
	})
}

func relayKey(id string) string { return "relay " + id }

// HasRelay reports the note of relay id queued in b, then or now.
func (b Box) HasRelay(id string) (bool, error) {
	s, err := b.locked()
	return err == nil && s.hasRelay(id), err
}

func (s *state) hasRelay(id string) bool {
	return slices.Contains(s.Relayed, id) || s.holdsNote(func(n Note) bool { return n.Key == relayKey(id) })
}

func (s *state) holdsNote(is func(Note) bool) bool {
	return slices.ContainsFunc(s.Notes, is) || s.InFlight != nil && slices.ContainsFunc(s.InFlight.Notes, is) ||
		s.Held != nil && slices.ContainsFunc(s.Held.Notes, is)
}

// isRelay reports a note of DeliverRelays: its list drops it once it is here, so the inbox is synced while it holds one.
func isRelay(n Note) bool { return strings.HasPrefix(n.Key, relayKey("")) }

// recoverRelays is DeliverRelays for the boss's own list on the server at socket; none for the manager.
func (b Boss) recoverRelays(socket string, now time.Time) error {
	project, ok := strings.CutPrefix(b.Name, "boss-")
	if !ok {
		return nil
	}
	list, err := todo.BotStore(project, socket)
	if err != nil {
		return err
	}
	return b.DeliverRelays(list, now)
}
