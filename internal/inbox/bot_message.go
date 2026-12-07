package inbox

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ppf/dev/internal/openbot"
	"github.com/ppf/dev/internal/todo"
)

const OpenBotPeer = "bot:openbot-manager"

const botProposalText = "Proposed work for approval"

var ErrBotMessageFlags = errors.New("OpenBot messages and replies require --json and --request-id in dev agent")

type BotMessageRefused struct{ error }

func (e BotMessageRefused) Unwrap() error { return e.error }

type BotMessageInput struct {
	RequestID, ReplyTo, Text, Quote string
	FYI, More                       bool
}

type BotMessageReceipt struct {
	ID       string `json:"id,omitempty"`
	Thread   string `json:"thread,omitempty"`
	Seq      uint64 `json:"seq,omitempty"`
	Delivery string `json:"delivery,omitempty"`
}

type botMessageData struct {
	ID        string `json:"id"`
	Thread    string `json:"thread"`
	ReplyTo   string `json:"reply_to,omitempty"`
	From      string `json:"from"`
	To        string `json:"to"`
	Text      string `json:"text"`
	FYI       bool   `json:"fyi"`
	Done      bool   `json:"done"`
	RequestID string `json:"request_id"`
	UserQuote string `json:"user_quote,omitempty"`
}

type botDelivery struct {
	Box    string `json:"box"`
	Number int    `json:"number"`
	Note   Note   `json:"note"`
}

func (in BotMessageInput) Validate() error {
	if strings.TrimSpace(in.RequestID) == "" {
		return errors.New("--request-id is required")
	}
	if err := checkBotText(in.RequestID); err != nil {
		return fmt.Errorf("--request-id: %w", err)
	}
	if in.Quote != "" {
		if in.Text != "" || in.FYI || in.ReplyTo != "" {
			return errors.New("--quote is only for a new proposal without --text or --fyi")
		}
		return checkBotText(in.Quote)
	}
	return checkBotText(in.Text)
}

func checkBotText(text string) error {
	if !utf8.ValidString(text) {
		return errors.New("message must be valid UTF-8")
	}
	return CheckText(text)
}

func (in BotMessageInput) body() string {
	if in.Quote != "" {
		return botProposalText
	}
	return in.Text
}

func (in BotMessageInput) matches(d botMessageData) bool {
	return d.ReplyTo == in.ReplyTo && d.Text == in.body() && d.UserQuote == in.Quote && d.FYI == in.FYI &&
		d.Done == (in.ReplyTo != "" && !in.More)
}

func botReplay(j *openbot.Journal, actor string, in BotMessageInput) (BotMessageReceipt, error) {
	for _, event := range j.Events(0, int(j.Tail())) {
		if event.Type != "message" || event.Actor != actor {
			continue
		}
		var data botMessageData
		if err := json.Unmarshal(event.Data, &data); err != nil {
			return BotMessageReceipt{}, err
		}
		if data.RequestID != in.RequestID || (data.ReplyTo == "") != (in.ReplyTo == "") {
			continue
		}
		if !in.matches(data) {
			return BotMessageReceipt{}, BotMessageRefused{errors.New("--request-id was already used with different input")}
		}
		return BotMessageReceipt{ID: data.ID, Thread: data.Thread, Seq: event.Seq}, nil
	}
	return BotMessageReceipt{}, nil
}

// SendBot commits a message and its journal and inbox work in one snapshot.
// recipient is needed for a fresh bot send or an unfinished inbox delivery.
func (s Messages) SendBot(list todo.Store, fromBot bool, in BotMessageInput, now time.Time, recipient func() (Boss, error)) (r BotMessageReceipt, committed *bool, err error) {
	boss := list.Boss()
	project := strings.TrimPrefix(boss, "boss-")
	from, to, actor, via := boss, OpenBotPeer, "boss:"+boss, "cli"
	if fromBot {
		from, to, actor, via = OpenBotPeer, boss, OpenBotPeer, "bot"
	}
	setCommitted := func(value bool) { committed = &value }
	var target Boss
	err = list.WithBotJournal(now, func(j *openbot.Journal) error {
		replay, err := botReplay(j, actor, in)
		if err != nil {
			return err
		}
		if replay.ID != "" {
			r = replay
			setCommitted(true)
			return nil
		}
		setCommitted(false)
		lock, err := lockPath(s.path)
		if err != nil {
			return err
		}
		defer lock.Close()
		file, err := s.read()
		if err != nil {
			return err
		}
		file.prune(now)
		msg := Msg{From: from, To: to, FYI: in.FYI}
		if in.ReplyTo != "" {
			msg, err = file.reply(from, in.ReplyTo, !in.More, true)
			if err != nil {
				return BotMessageRefused{err}
			}
			if msg.To != to {
				return BotMessageRefused{errors.New("message is outside this project's OpenBot thread")}
			}
		}
		if fromBot {
			target, err = recipient()
			if err != nil {
				return err
			}
		}
		msg.Text, msg.UserQuote = in.body(), in.Quote
		msg = file.add(msg, now)
		if fromBot {
			if file.BotDeliveries == nil {
				file.BotDeliveries = map[string][]botDelivery{}
			}
			file.BotDeliveries[project] = append(file.BotDeliveries[project], botDelivery{
				Box: filepath.Base(target.Box.path), Number: file.Next, Note: msg.note(),
			})
		}
		data, err := json.Marshal(botMessageData{
			ID: msg.ID, Thread: msg.Thread, ReplyTo: msg.ReplyTo, From: msg.From, To: msg.To, Text: msg.Text,
			FYI: msg.FYI, Done: msg.Done, RequestID: in.RequestID, UserQuote: msg.UserQuote,
		})
		if err != nil {
			return err
		}
		box := &openbot.Outbox{}
		j.Stage(box, []openbot.Event{{At: now.UTC(), Type: "message", Actor: actor, Via: via, Data: data}})
		if file.OpenBot == nil {
			file.OpenBot = map[string]*openbot.Outbox{}
		}
		file.OpenBot[project] = box
		if err := s.write(file); err != nil {
			if errors.As(err, new(openbot.Renamed)) {
				r = BotMessageReceipt{ID: msg.ID, Thread: msg.Thread, Seq: box.Pending[0].Seq}
				committed = nil
			}
			return err
		}
		r = BotMessageReceipt{ID: msg.ID, Thread: msg.Thread, Seq: box.Pending[0].Seq}
		setCommitted(true)
		if s.botAppend != nil {
			if err := s.botAppend(j, box); err != nil {
				return err
			}
		}
		if err := j.Recover(box); err != nil {
			return err
		}
		j.Acknowledge(box)
		return s.write(file)
	})
	if committed != nil && *committed {
		if fromBot {
			if queueErr := s.recoverBotDelivery(project, r.ID, now, func() (Boss, error) {
				if target.Name != "" {
					return target, nil
				}
				return recipient()
			}); queueErr != nil {
				return r, committed, errors.Join(err, queueErr)
			}
			r.Delivery = "queued"
		} else if err == nil {
			r.Delivery = "journaled"
		}
	}
	return r, committed, err
}

// RecoverBotDelivery is independent of journal publication. Only an unqueued
// note needs a live inbox; an earlier enqueue counts even after the boss closes.
func (s Messages) RecoverBotDelivery(project string, now time.Time, recipient func() (Boss, error)) error {
	return s.recoverBotDelivery(project, "", now, recipient)
}

func (s Messages) recoverBotDelivery(project, through string, now time.Time, recipient func() (Boss, error)) error {
	file, err := s.read()
	if err != nil || len(file.BotDeliveries[project]) == 0 {
		return err
	}
	lock, err := lockPath(s.path)
	if err != nil {
		return err
	}
	defer lock.Close()
	file, err = s.read()
	if err != nil || len(file.BotDeliveries[project]) == 0 {
		return err
	}
	if err := openbot.SyncDir(filepath.Dir(s.path)); err != nil {
		return err
	}
	deliveries := file.BotDeliveries[project]
	count := len(deliveries)
	if through != "" {
		count = 1 + slices.IndexFunc(deliveries, func(d botDelivery) bool { return d.Note.Key == through })
		if count == 0 {
			return nil
		}
	}
	var target Boss
	for i, delivery := range deliveries[:count] {
		if !filepath.IsLocal(delivery.Box) || filepath.Base(delivery.Box) != delivery.Box || delivery.Number <= 0 {
			return errors.New("invalid pending OpenBot delivery")
		}
		b := Box{path: filepath.Join(filepath.Dir(filepath.Dir(s.path)), "inbox", delivery.Box)}
		queued, err := b.botEnqueued(delivery.Number)
		if err != nil {
			return err
		}
		if queued {
			continue
		}
		if target.Name == "" {
			target, err = recipient()
			if err != nil {
				return err
			}
		}
		if b.path != target.Box.path {
			// Commit the new inbox identity before attempting its enqueue.
			deliveries[i].Box = filepath.Base(target.Box.path)
			if err := s.write(file); err != nil {
				return err
			}
		}
		if err := target.Box.enqueueBot(delivery, now); err != nil {
			return err
		}
	}
	if count == len(deliveries) {
		delete(file.BotDeliveries, project)
	} else {
		file.BotDeliveries[project] = deliveries[count:]
	}
	return s.write(file)
}

func (b Box) botEnqueued(number int) (bool, error) {
	s, err := b.locked()
	if err != nil || number > s.BotQueued {
		return false, err
	}
	return true, openbot.SyncDir(filepath.Dir(b.path))
}

func (b Box) enqueueBot(delivery botDelivery, now time.Time) error {
	return b.update(func(s *state) error {
		if delivery.Number <= s.BotQueued {
			return nil
		}
		if len(s.Notes) >= maxNotes {
			return errors.New("boss inbox is full; OpenBot message remains pending")
		}
		s.add(delivery.Note, now)
		s.BotQueued = delivery.Number
		return nil
	})
}

func botNote(n Note) bool { return n.Kind == Message && n.Worker == OpenBotPeer }
