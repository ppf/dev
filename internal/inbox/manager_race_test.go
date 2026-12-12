package inbox

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/managerwake"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

// closingManager is a fake server with boss-app's pane %5 and a manager that is gone from its inbox's first read on:
// closed is called then, as its auto-close ends it between a sender's lookup and its write.
type closingManager struct {
	sock   string
	gone   atomic.Bool
	last   bool // it was the server's last session, which ends with it
	onView func()
}

func (m *closingManager) client() *tmux.Client {
	return tmux.NewFake(func(args []string) (string, error) {
		target := ""
		for i, a := range args {
			if a == "-t" && i+1 < len(args) {
				target = args[i+1]
			}
		}
		manager := strings.Contains(target, Manager)
		if m.last && m.gone.Load() {
			return "", &tmux.Error{Args: args, Stderr: "no server running on " + m.sock, Err: errors.New("exit status 1")}
		}
		if manager && m.gone.Load() {
			return "", errors.New("can't find session: manager")
		}
		if args[0] != "display-message" {
			return "", nil
		}
		vars := map[string]string{"socket_path": m.sock, "session_id": "$5", "session_created": "1700000005",
			"session_name": "boss-app", "@dev_herd": "1", "@agent_since": "1700000100"}
		if manager {
			vars["session_id"], vars["session_created"], vars["session_name"] = "$2", "1700000002", Manager
		}
		format := args[len(args)-1]
		for k, v := range vars {
			format = strings.ReplaceAll(format, "#{"+k+"}", v)
		}
		for {
			i := strings.Index(format, "#{")
			if i < 0 {
				break
			}
			format = format[:i] + format[i+strings.Index(format[i:], "}")+1:]
		}
		if manager && m.onView != nil {
			m.onView()
		}
		return format + "\n", nil
	})
}

func managerRaceFixture(t *testing.T) (m *closingManager, woken *int) {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	woken = new(int)
	prev := OnManagerPendingWake
	OnManagerPendingWake = func(string, Note) { *woken++ }
	t.Cleanup(func() { OnManagerPendingWake = prev })
	return &closingManager{sock: filepath.Join(t.TempDir(), "tmux.sock")}, woken
}

// pendingTexts are the notes a manager started now gets.
func pendingTexts(t *testing.T, sock string) []string {
	t.Helper()
	box, err := Open(sock, "$9-1700000900")
	if err != nil {
		t.Fatal(err)
	}
	b := Boss{Name: Manager, Box: box, socket: sock}
	if err := b.pull(time.Now()); err != nil {
		t.Fatal(err)
	}
	s, err := box.read()
	if err != nil {
		t.Fatal(err)
	}
	var texts []string
	for _, n := range s.Notes {
		texts = append(texts, n.Text)
	}
	return texts
}

// An ask or a hook note whose sender found the manager just before its auto-close ended it wakes it again.
func TestNoteRacingManagerCloseWakes(t *testing.T) {
	now := time.Now()
	doing := func(c *tmux.Client) error {
		b, _, _, err := BossOf(c, "%5")
		if err != nil {
			return err
		}
		queued, err := b.Send(c, control.RealClock, UserDoing("boss-old", 1, "Ship?", "", false, true))
		if err == nil && !queued {
			err = errors.New("not queued")
		}
		return err
	}
	answer := func(c *tmux.Client) error {
		b, _, _, err := BossOf(c, "%5")
		if err != nil {
			return err
		}
		queued, err := b.Send(c, control.RealClock, Answer(1, "Ship?", "Yes"))
		if err == nil && !queued {
			err = errors.New("not queued")
		}
		return err
	}
	triage := func(c *tmux.Client) error {
		b, _, _, err := BossOf(c, "%5")
		if err != nil {
			return err
		}
		queued, err := b.Send(c, control.RealClock, Note{Kind: Triage, Text: "Ship?", Key: "t"})
		if err == nil && !queued {
			err = errors.New("not queued")
		}
		return err
	}
	overrule := func(c *tmux.Client) error {
		b, _, _, err := BossOf(c, "%5")
		if err != nil {
			return err
		}
		queued, err := b.SendOverruled(c, control.RealClock, Answer(1, "Ship?", "No"), 1, "Ship?")
		if err == nil && !queued {
			err = errors.New("not queued")
		}
		return err
	}
	for name, send := range map[string]func(c *tmux.Client) error{
		"triage":                              triage,
		"answer":                              answer,
		"answer, the server's last session":   answer,
		"overrule":                            overrule,
		"overrule, the server's last session": overrule,
		"ask": func(c *tmux.Client) error {
			s, err := todo.ForPane(c, "%5")
			if err != nil {
				return err
			}
			id, err := s.Add(todo.Item{Text: "Ship?", Options: []string{"Yes", "No"}}, now)
			if err != nil {
				return err
			}
			queued, _, err := WaitsOn(c, control.RealClock, "%5", id, "Ship?", []string{"Yes", "No"}, true)
			if err == nil && !queued {
				err = errors.New("not queued")
			}
			return err
		},
		"hook": func(c *tmux.Client) error {
			b, w, ok, err := BossOf(c, "%5")
			if err != nil || !ok {
				return errors.Join(err, errors.New("no manager"))
			}
			return deliverNote(c, control.RealClock, b, w, Note{Worker: w.Session, Kind: Asks, Text: "Ship?", Key: "k"}, "Stop")
		},
		"reopen": func(c *tmux.Client) error {
			b, _, _, err := BossOf(c, "%5")
			if err != nil {
				return err
			}
			queued, err := b.SendReopened(c, control.RealClock, "boss-old", 1, "Ship?", 2, true)
			if err == nil && !queued {
				err = errors.New("not queued")
			}
			return err
		},
		"user's doing": doing,
		"user's doing, the server's last session": doing,
	} {
		t.Run(name, func(t *testing.T) {
			m, woken := managerRaceFixture(t)
			m.last = strings.HasSuffix(name, "last session")
			m.onView = func() { m.gone.Store(true) }
			if err := send(m.client()); err != nil {
				t.Errorf("send: %v", err)
			}
			sum, err := ManagerPending(m.sock, now)
			if err != nil || sum.Urgent != 1 || *woken != 1 {
				t.Errorf("ManagerPending = (%+v, %v), woken %d, want 1 urgent, woken 1", sum, err, *woken)
			}
			if got := pendingTexts(t, m.sock); len(got) != 1 || !strings.Contains(got[0], "Ship?") {
				t.Errorf("the next manager gets %q", got)
			}
		})
	}
}

// An ask's answer racing the manager's close drops the ask still pending for it and wakes nobody.
func TestAnsweredUpRacingManagerClose(t *testing.T) {
	m, woken := managerRaceFixture(t)
	if err := AddPendingNote(m.sock, Manager, Note{Worker: "boss-app", Kind: WaitsOnYou, Item: itemAsk, Text: "#1 ☐ on you: Ship?", Key: "k"}); err != nil {
		t.Fatal(err)
	}
	*woken = 0
	m.onView = func() { m.gone.Store(true) }
	queued, _, err := AnsweredUp(m.client(), control.RealClock, "%5", todo.Item{ID: 1, Text: "Ship?"}, Note{Text: "#1 Ship?: Yes"})
	if queued || err != nil || *woken != 0 {
		t.Errorf("AnsweredUp = (%v, %v), woken %d, want false, nil, 0", queued, err, *woken)
	}
	if got := pendingTexts(t, m.sock); len(got) != 0 {
		t.Errorf("the next manager gets %q", got)
	}
}

// A sender that found the manager while its auto-close holds the activity lock writes nothing to the inbox it ends.
func TestAskWaitsForManagerClose(t *testing.T) {
	m, woken := managerRaceFixture(t)
	now := time.Now()
	c := m.client()
	s, err := todo.ForPane(c, "%5")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Add(todo.Item{Text: "Ship?", Options: []string{"Yes", "No"}}, now); err != nil {
		t.Fatal(err)
	}
	found := make(chan struct{}, 1)
	m.onView = func() {
		select {
		case found <- struct{}{}:
		default:
		}
	}
	sent := make(chan error, 1)
	if err := managerwake.WithActivityLock(m.sock, func() error {
		go func() {
			_, _, err := WaitsOn(c, control.RealClock, "%5", 1, "Ship?", []string{"Yes", "No"}, true)
			sent <- err
		}()
		<-found
		select {
		case err := <-sent:
			t.Errorf("sent while the close held the lock: %v", err)
		case <-time.After(300 * time.Millisecond):
		}
		m.gone.Store(true)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if t.Failed() {
		return
	}
	if err := <-sent; err != nil {
		t.Fatal(err)
	}
	urgent := func(want int) {
		t.Helper()
		if sum, err := ManagerPending(m.sock, now); err != nil || sum.Urgent != want {
			t.Errorf("ManagerPending = (%+v, %v), want %d urgent", sum, err, want)
		}
	}
	urgent(1)
	if *woken != 1 {
		t.Errorf("woken %d times, want 1", *woken)
	}
	// It knows its question: a new one queued for the closed manager takes its place
	replaceAsk(t, s, "Hold?", now)
	if queued, _, err := WaitsOn(c, control.RealClock, "%5", 1, "Hold?", []string{"Yes", "No"}, true); err != nil || !queued {
		t.Fatalf("WaitsOn = (%v, %v)", queued, err)
	}
	urgent(1)
}

// A UserDoing note keeps naming its item once it waited in the pending queue, where its key gets a mark.
func TestDoingKeyOfPendingNote(t *testing.T) {
	n := UserDoing("boss-old", 12, "Ship?", "", false, true)
	n.Key = pendingKey(n.Key)
	if boss, id, ok := doingKey(n); boss != "boss-old" || id != 12 || !ok {
		t.Errorf("doingKey(%q) = (%q, %d, %v)", n.Key, boss, id, ok)
	}
}

// Only asks go by their item: other notes naming a number stay, whatever the list says of it.
func TestPendingNotesOfNoAskStay(t *testing.T) {
	m, _ := managerRaceFixture(t)
	s, err := todo.ForPane(m.client(), "%5")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Add(todo.Item{Text: "Pay"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	for _, n := range []Note{
		{Worker: "boss-app", Kind: WaitsOnYou, Item: itemWork, Text: "#1 ☐ on you: Pay", Key: "a"},
		{Worker: "boss-app", Kind: Message, Text: "#7 is merged", Key: "b"},
	} {
		if err := AddPendingNote(m.sock, Manager, n); err != nil {
			t.Fatal(err)
		}
	}
	if got := pendingTexts(t, m.sock); len(got) != 2 {
		t.Errorf("the next manager gets %q, want both", got)
	}
}

// A closed manager's next start gets an ask only while its list has that question open; a list that can't say keeps it.
func TestPendingAskFollowsItsList(t *testing.T) {
	now := time.Now()
	opts := []string{"Yes", "No"}
	for _, tc := range []struct {
		name   string
		change func(t *testing.T, s todo.Store, ask func(text string, news bool))
		want   []string
	}{
		{"open", func(*testing.T, todo.Store, func(string, bool)) {}, []string{"Ship (3 mails)?"}},
		{"replaced", func(t *testing.T, s todo.Store, ask func(string, bool)) {
			replaceAsk(t, s, "Hold?", now)
			ask("Hold?", true)
		}, []string{"Hold?"}},
		{"replaced and back, told twice rather than never", func(t *testing.T, s todo.Store, ask func(string, bool)) {
			replaceAsk(t, s, "Hold?", now)
			ask("Hold?", true)
			replaceAsk(t, s, "Ship (3 mails)?", now)
			ask("Ship (3 mails)?", true)
		}, []string{"Ship (3 mails)?", "Ship (3 mails)?"}},
		{"only its count changed", func(t *testing.T, s todo.Store, _ func(string, bool)) {
			replaceAsk(t, s, "Ship (4 mails)?", now)
		}, []string{"Ship (3 mails)?"}},
		{"answered", func(t *testing.T, s todo.Store, _ func(string, bool)) {
			if _, err := s.Answer(1, "Ship (3 mails)?", "Yes", 0, now); err != nil {
				t.Fatal(err)
			}
		}, nil},
		{"no ask any more", func(t *testing.T, s todo.Store, _ func(string, bool)) {
			writeLists(t, `{"items":[{"id":1,"text":"Ship (3 mails)?"}]}`)
		}, nil},
		{"answered days ago", func(t *testing.T, s todo.Store, _ func(string, bool)) {
			if _, err := s.Answer(1, "Ship (3 mails)?", "Yes", 0, now.Add(-72*time.Hour)); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Add(todo.Item{Text: "Another", On: todo.Boss}, now); err != nil {
				t.Fatal(err)
			}
		}, nil},
		{"reworded, the manager not told", func(t *testing.T, s todo.Store, _ func(string, bool)) {
			replaceAsk(t, s, "Hold?", now)
		}, []string{"Ship (3 mails)?"}},
		{"taken over", func(t *testing.T, s todo.Store, _ func(string, bool)) {
			takeOver(t, s, now)
		}, []string{"Ship (3 mails)?"}},
		{"taken over, its boss's list started anew", func(t *testing.T, s todo.Store, _ func(string, bool)) {
			takeOver(t, s, now)
			writeLists(t, `{"items":[{"id":1,"text":"Other","on":"boss"}]}`)
		}, []string{"Ship (3 mails)?"}},
		{"taken over, its number asked anew", func(t *testing.T, s todo.Store, ask func(string, bool)) {
			takeOver(t, s, now)
			writeLists(t, `{"items":[{"id":1,"text":"Merge?","options":["Yes","No"]}]}`)
			ask("Merge?", true)
		}, []string{"Ship (3 mails)?", "Merge?"}},
		{"taken over and answered", func(t *testing.T, s todo.Store, _ func(string, bool)) {
			if _, err := takeOver(t, s, now).Answer(1, "Ship (3 mails)?", "Yes", 0, now); err != nil {
				t.Fatal(err)
			}
		}, nil},
		{"list unreadable", func(t *testing.T, _ todo.Store, _ func(string, bool)) {
			writeLists(t, "{")
		}, []string{"Ship (3 mails)?"}},
		{"list moved", func(t *testing.T, _ todo.Store, _ func(string, bool)) {
			writeLists(t, `{"moved_to":"x","moved_at":1}`)
		}, []string{"Ship (3 mails)?"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, _ := managerRaceFixture(t)
			m.gone.Store(true)
			c := m.client()
			s, err := todo.ForPane(c, "%5")
			if err != nil {
				t.Fatal(err)
			}
			ask := func(text string, news bool) {
				t.Helper()
				if queued, _, err := WaitsOn(c, control.RealClock, "%5", 1, text, opts, news); err != nil || !queued {
					t.Fatalf("WaitsOn(%s) = (%v, %v)", text, queued, err)
				}
			}
			if _, err := s.Add(todo.Item{Text: "Ship (3 mails)?", Options: opts}, now); err != nil {
				t.Fatal(err)
			}
			ask("Ship (3 mails)?", true)
			tc.change(t, s, ask)
			sum, err := ManagerPending(m.sock, now)
			if err != nil || sum.Urgent != len(tc.want) {
				t.Errorf("ManagerPending = (%+v, %v), want %d urgent", sum, err, len(tc.want))
			}
			var drained []string
			if err := drainPendingFor(m.sock, Manager, "", func(notes []Note) error {
				for _, n := range notes {
					drained = append(drained, n.Text)
				}
				return errors.New("left for pull")
			}); err != nil && len(drained) == 0 {
				t.Fatal(err)
			}
			got := pendingTexts(t, m.sock)
			if !slices.Equal(drained, got) {
				t.Errorf("drained %q, pulled %q", drained, got)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("the next manager gets %q, want %q", got, tc.want)
			}
			for i := range got {
				if !strings.Contains(got[i], tc.want[i]) {
					t.Errorf("note %d = %q, want %q", i, got[i], tc.want[i])
				}
			}
		})
	}
}

// An ask an older dev queued has no question of its own: it goes once its number is open no more.
func TestPendingAskOfOlderDev(t *testing.T) {
	m, _ := managerRaceFixture(t)
	now := time.Now()
	s, err := todo.ForPane(m.client(), "%5")
	if err != nil {
		t.Fatal(err)
	}
	if err := AddPendingNote(m.sock, Manager, Note{Worker: "boss-app", Kind: WaitsOnYou, Item: itemAsk, Text: "#1 ☐ on you: Ship? (options: Yes / No)", Key: "k"}); err != nil {
		t.Fatal(err)
	}
	urgent := func(want int) {
		t.Helper()
		if sum, err := ManagerPending(m.sock, now); err != nil || sum.Urgent != want {
			t.Errorf("ManagerPending = (%+v, %v), want %d urgent", sum, err, want)
		}
	}
	urgent(1) // no list
	if _, err := s.Add(todo.Item{Text: "Ship?", Options: []string{"Yes", "No"}}, now); err != nil {
		t.Fatal(err)
	}
	urgent(1)
	if _, err := s.Answer(1, "Ship?", "Yes", 0, now); err != nil {
		t.Fatal(err)
	}
	urgent(0)
}

func replaceAsk(t *testing.T, s todo.Store, text string, now time.Time) {
	t.Helper()
	if _, err := s.ReplaceAsk(1, todo.Item{Text: text, Options: []string{"Yes", "No"}}, now); err != nil {
		t.Fatal(err)
	}
}

// takeOver moves s's list to boss-b's, which it returns.
func takeOver(t *testing.T, s todo.Store, now time.Time) todo.Store {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "other.sock")
	to, err := todo.ForPane(tmux.NewFake(func([]string) (string, error) {
		return tmux.FormatRow(sock, "boss-b", "1", "$6", "1700000006"), nil
	}), "%6")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := to.TakeOver(s, now); err != nil {
		t.Fatal(err)
	}
	return to
}

func writeLists(t *testing.T, data string) {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(os.Getenv("XDG_STATE_HOME"), "dev", "todo", "*.json"))
	paths = slices.DeleteFunc(paths, func(p string) bool { return !strings.Contains(p, "boss-app") })
	if err != nil || len(paths) != 1 {
		t.Fatalf("lists %v, %v", paths, err)
	}
	if err := os.WriteFile(paths[0], []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}
