package pageask

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"syscall"
	"time"
)

const (
	socketFile = "questions.sock"
	lockFile   = "questions.lock"
	// LockFile is the flock name shared by the questions broker and the Auto Mode permission RPC socket.
	LockFile = lockFile
	offFile  = "questions.off"
	// approvalsOffFile is offFile for the approvals: a device with the right to questions alone turns only those off.
	approvalsOffFile = "approvals.off"
	// maxLine caps a message: a longer question opens in the terminal.
	maxLine = 1 << 20
	// keepEnded is how long a call that ended is remembered, by its id alone, for an answer that comes too late.
	keepEnded = 30 * time.Minute
)

// How a held call was let go, or why it wasn't held: its dialog opens in the terminal.
const (
	LetTerminal = "terminal" // the user picked it on the page
	LetOff      = "off"      // the switch is off
	LetNobody   = "nobody"   // no paired device may answer
	LetRefused  = "refused"  // not a call this dev serve can hold
)

// What an answer, or a hand-over to the terminal, led to. Nothing was sent but for Sent, and maybe for Unknown.
const (
	Sent     = "sent"
	Terminal = "terminal" // handed to the terminal, now or before
	Taken    = "taken"    // answered before
	Changed  = "changed"
	Gone     = "gone"
	Unknown  = "unknown"
)

// message is a line between the hook and the broker.
type message struct {
	// The hook's
	Op     string          `json:"op,omitempty"`   // "hold" or "list"
	Kind   string          `json:"kind,omitempty"` // kindApproval; none for a question
	Socket string          `json:"socket,omitempty"`
	Pane   string          `json:"pane,omitempty"`
	ID     string          `json:"id,omitempty"`
	Input  json.RawMessage `json:"input,omitempty"`
	Cwd    string          `json:"cwd,omitempty"` // an approval's: where its command runs
	At     int64           `json:"at,omitempty"`
	Pid    int             `json:"pid,omitempty"`
	Took   *bool           `json:"took,omitempty"`
	// The broker's
	Held    bool   `json:"held,omitempty"`
	Beat    bool   `json:"beat,omitempty"`
	Let     string `json:"let,omitempty"`
	Digest  string `json:"digest,omitempty"`
	Picks   []Pick `json:"picks,omitempty"`
	Allow   *bool  `json:"allow,omitempty"` // an approval's answer
	Holding []Held `json:"holding,omitempty"`
}

// Held is a call waiting for its answer.
type Held struct {
	ID     string `json:"id"`
	Digest string `json:"digest"`
	Socket string `json:"socket"` // the tmux server's
	Pane   string `json:"pane"`
	At     int64  `json:"at"`
	// Pid is the hook that holds it, as that hook says: for the pane's mark of who answers (agent.UserAnswers)
	Pid  int   `json:"pid,omitempty"`
	Asks []Ask `json:"asks"`
	// Approval: a Codex approval of a command, which has no Asks
	Approval *Approval `json:"approval,omitempty"`
	// Answering: an answer went out and its hook hasn't said it took it
	Answering bool `json:"answering,omitempty"`
}

type holding struct {
	Held
	call Call
	conn *conn
	took chan bool
}

type ended struct {
	how      string
	at       time.Time
	approval bool
}

// Broker holds the questions and the Codex approvals whose hooks reach its socket, in dev serve.
type Broker struct {
	Dir string // private (0700): whoever reaches the socket reads the questions
	// Allowed is whether any device may answer a question now.
	Allowed func() (bool, error)
	// AllowedApprovals is whether any device may answer an approval now: another right, which Allowed says nothing of.
	// nil: no approval is ever held.
	AllowedApprovals func() (bool, error)
	// Known is whether pane is on the tmux server of socket, which this dev serve shows.
	Known func(socket, pane string) bool
	// OnRun runs once Run holds the questions, no other dev serve.
	OnRun func()
	// OnServe, if set, runs while Run holds questions.lock; Run waits for it to finish before releasing questions.lock.
	OnServe func(ctx context.Context)

	mu    sync.Mutex
	since time.Time // when Run began to hold
	held  map[string]*holding
	ended map[string]ended
}

// ErrStarting is an answer to a call not known yet: after a reload its hook comes back within reloadGrace.
var ErrStarting = errors.New("dev serve has just started and doesn't have this question back yet: try again in a moment")

// ErrKind is an answer of another kind than its call: picks for an approval, allow or deny for a question.
var ErrKind = errors.New("this call takes another kind of answer")

// Timings; tests shorten them.
var (
	beatEvery = 5 * time.Second
	deadAfter = 20 * time.Second // of silence from the broker
	ackWait   = 5 * time.Second
	recheck   = 2 * time.Second
	lockRetry = time.Second
	sayWait   = 5 * time.Second
)

// Run holds questions until ctx ends, once no other dev serve on Dir does. What it held then goes back to the hooks, which
// look for the next dev serve for a moment (Hold) before their dialogs open.
func (b *Broker) Run(ctx context.Context) error {
	lock, err := os.OpenFile(filepath.Join(b.Dir, lockFile), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	for {
		err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			return fmt.Errorf("lock %s: %w", lock.Name(), err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(lockRetry):
		}
	}
	path := filepath.Join(b.Dir, socketFile)
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) { // a crashed one's
		return err
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		_ = ln.Close()
		return err
	}
	b.mu.Lock()
	b.since = time.Now()
	b.mu.Unlock()
	if b.OnRun != nil {
		b.OnRun()
	}
	ctx, cancel := context.WithCancel(ctx)
	var running sync.WaitGroup
	defer running.Wait()
	defer cancel()
	if b.OnServe != nil {
		running.Go(func() { b.OnServe(ctx) })
	}
	running.Go(func() {
		<-ctx.Done()
		_ = ln.Close() // removes the socket too
		b.mu.Lock()
		defer b.mu.Unlock()
		for _, h := range b.held {
			_ = h.conn.Close()
		}
	})
	running.Go(func() { b.watch(ctx) })
	for {
		c, err := ln.Accept()
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			return err
		}
		go b.serve(ctx, newConn(c))
	}
}

// watch lets every held question go once nobody may answer it any more, and beats to the hooks meanwhile.
func (b *Broker) watch(ctx context.Context) {
	check, beat := time.NewTicker(recheck), time.NewTicker(beatEvery)
	defer check.Stop()
	defer beat.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-beat.C:
			for _, h := range b.holdings() {
				_ = h.conn.say(message{Beat: true}) // a hook that is gone ends its serve
			}
		case <-check.C:
			b.Recheck()
		}
	}
}

func (b *Broker) holdings() []*holding {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Collect(maps.Values(b.held))
}

// Recheck lets every held call go if the switch is off or no device may answer one of its kind.
func (b *Broker) Recheck() {
	why := map[bool]string{} // by kind, each looked at once
	for _, h := range b.holdings() {
		approval := h.Approval != nil
		if _, looked := why[approval]; !looked {
			why[approval] = b.refusal(approval)
		}
		if why[approval] != "" {
			b.letGo(h, why[approval])
		}
	}
}

// refusal is why no question, or no approval, is held now; "" when they are. An approval never looks at Allowed: a
// device with the questions right alone must not get one.
func (b *Broker) refusal(approval bool) string {
	what, allowed, switchedOff := "questions", b.Allowed, Off
	if approval {
		what, allowed, switchedOff = "approvals", b.AllowedApprovals, OffApprovals
	}
	off, err := switchedOff(b.Dir)
	if err != nil {
		log.Printf("dev serve: %s open in the terminal: the switch: %v", what, err)
	}
	if off || err != nil {
		return LetOff
	}
	if approval && allowed == nil {
		return LetNobody
	}
	ok, err := allowed()
	if err != nil {
		log.Printf("dev serve: %s open in the terminal: the devices: %v", what, err)
	}
	if !ok || err != nil {
		return LetNobody
	}
	return ""
}

// letGo opens h's dialog in the terminal, unless an answer is on its way; false then.
func (b *Broker) letGo(h *holding, why string) bool {
	b.mu.Lock()
	if h.Answering || b.held[h.ID] != h {
		b.mu.Unlock()
		return false
	}
	b.end(h, Terminal)
	b.mu.Unlock()
	_ = h.conn.say(message{Let: why}) // a hook that is gone asks nothing; one that doesn't hear it sees the close
	_ = h.conn.Close()
	return true
}

// end drops h, remembering how it ended. b.mu is held.
func (b *Broker) end(h *holding, how string) {
	delete(b.held, h.ID)
	now := time.Now()
	for id, e := range b.ended {
		if now.Sub(e.at) > keepEnded {
			delete(b.ended, id)
		}
	}
	if b.ended == nil {
		b.ended = map[string]ended{}
	}
	b.ended[h.ID] = ended{how, now, h.Approval != nil}
}

func (b *Broker) serve(ctx context.Context, c *conn) {
	defer func() { _ = c.Close() }()
	_ = c.SetReadDeadline(time.Now().Add(sayWait))
	m, err := c.hear()
	if err != nil {
		return
	}
	switch m.Op {
	case "list":
		_ = c.say(message{Holding: b.List()})
		return
	case "hold":
	default:
		return
	}
	_ = c.SetReadDeadline(time.Time{})
	h, why := b.hold(c, m)
	if why != "" {
		_ = c.say(message{Let: why})
		return
	}
	defer func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		switch {
		case b.held[h.ID] != h:
		case h.Answering:
			b.end(h, Unknown)
		case ctx.Err() == nil:
			b.end(h, Gone)
		default:
			delete(b.held, h.ID) // its hook finds the next dev serve
		}
	}()
	if c.say(message{Held: true}) != nil {
		return
	}
	for {
		m, err := c.hear()
		if err != nil {
			return
		}
		if m.Took != nil {
			select {
			case h.took <- *m.Took:
			default:
			}
		}
	}
}

// hold takes m's call in, or says why not.
func (b *Broker) hold(c *conn, m message) (*holding, string) {
	call, err := parse(m.Kind, m.ID, m.Input, m.Cwd)
	if err != nil || !b.Known(m.Socket, m.Pane) {
		return nil, LetRefused
	}
	if why := b.refusal(call.Approval != nil); why != "" {
		return nil, why
	}
	h := &holding{Held: Held{ID: call.ID, Digest: call.Digest, Socket: m.Socket, Pane: m.Pane, At: m.At, Pid: m.Pid, Asks: call.Asks, Approval: call.Approval}, call: call, conn: c, took: make(chan bool, 1)}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.held[h.ID] != nil {
		return nil, LetRefused
	}
	if b.held == nil {
		b.held = map[string]*holding{}
	}
	b.held[h.ID] = h
	delete(b.ended, h.ID)
	return h, ""
}

// List is the questions held now, the oldest first.
func (b *Broker) List() []Held {
	var out []Held
	b.mu.Lock()
	for _, h := range b.held {
		out = append(out, h.Held)
	}
	b.mu.Unlock()
	slices.SortFunc(out, func(x, y Held) int { return cmp.Or(cmp.Compare(x.At, y.At), cmp.Compare(x.ID, y.ID)) })
	return out
}

// find is the call id held with digest and not answered yet, else what became of it. b.mu is held.
func (b *Broker) find(id, digest string) (*holding, string) {
	h := b.held[id]
	switch {
	case h == nil:
		switch b.ended[id].how {
		case Sent, Unknown:
			return nil, Taken
		case Terminal:
			return nil, Terminal
		}
		return nil, Gone
	case h.Digest != digest:
		return nil, Changed
	case h.Answering:
		return nil, Taken
	}
	return h, ""
}

// ApprovalEnd is what became of the approval id, as an answer too late is told; "" for one held still, or never.
func (b *Broker) ApprovalEnd(id string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.ended[id].approval {
		return ""
	}
	_, how := b.find(id, "")
	return how
}

// Answer gives the question id, shown with digest, the picks: once, the first one wins. An error is the picks' own, or
// ErrKind for an approval.
func (b *Broker) Answer(id, digest string, picks []Pick) (string, error) {
	return b.answer(id, message{Digest: digest, Picks: picks})
}

// AnswerApproval allows or denies the approval id, shown with digest: once, the first one wins. ErrKind for a question.
func (b *Broker) AnswerApproval(id, digest string, allow bool) (string, error) {
	return b.answer(id, message{Digest: digest, Allow: &allow})
}

// answer sends the call id the answer m, of the call's own kind only. An error sent nothing.
func (b *Broker) answer(id string, m message) (string, error) {
	b.Recheck() // the switch or the last right may have gone since the last look
	b.mu.Lock()
	h, why := b.find(id, m.Digest)
	if h == nil {
		defer b.mu.Unlock()
		if why == Gone && time.Since(b.since) < reloadGrace {
			return "", ErrStarting
		}
		return why, nil
	}
	var err error
	switch {
	case (h.Approval != nil) != (m.Allow != nil):
		err = ErrKind
	case h.Approval == nil:
		_, err = h.call.Answers(m.Picks)
	}
	if err != nil {
		b.mu.Unlock()
		return "", err
	}
	h.Answering = true
	b.mu.Unlock()
	// The look above may be old by the time the write has its lock, and letGo skips an answer on its way. An allow
	// written just before the right goes counts as given before.
	var gone string
	err = h.conn.sayIf(m, func() bool {
		if h.Approval != nil {
			gone = b.refusal(true)
		}
		return gone == ""
	})
	if gone != "" {
		return b.unsaid(h, gone), nil
	}
	if err != nil {
		_ = h.conn.Close()
		return Unknown, nil
	}
	select {
	case took := <-h.took:
		return b.took(h, took), nil
	case <-h.conn.closed:
	case <-time.After(ackWait):
	}
	select {
	case took := <-h.took: // its hook says so and ends at once
		return b.took(h, took), nil
	default:
		return Unknown, nil
	}
}

// unsaid opens the dialog of h, whose answer wasn't written, in the terminal.
func (b *Broker) unsaid(h *holding, why string) string {
	b.mu.Lock()
	if cur := b.held[h.ID]; cur == nil || cur == h { // nil: its hook has ended already
		b.end(h, Terminal)
	}
	b.mu.Unlock()
	_ = h.conn.say(message{Let: why})
	_ = h.conn.Close()
	return Terminal
}

// took ends h as its hook says: the answer reached the agent, or the dialog opens in the terminal instead.
func (b *Broker) took(h *holding, took bool) string {
	how := Sent
	if !took {
		how = Terminal
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if cur := b.held[h.ID]; cur == nil || cur == h { // nil: its hook has ended already
		b.end(h, how)
	}
	return how
}

// ToTerminal opens the dialog of the call id, shown with digest, in the terminal.
func (b *Broker) ToTerminal(id, digest string) (string, error) {
	b.mu.Lock()
	h, why := b.find(id, digest)
	since := b.since
	b.mu.Unlock()
	switch {
	case h == nil && why == Gone && time.Since(since) < reloadGrace:
		return "", ErrStarting
	case h == nil:
		return why, nil
	case !b.letGo(h, LetTerminal):
		return Taken, nil
	}
	return Terminal, nil
}

// Off is whether the user turned the questions on the page off.
func Off(dir string) (bool, error) { return isOff(dir, offFile) }

// OffApprovals is whether the user turned the Codex approvals on the page off.
func OffApprovals(dir string) (bool, error) { return isOff(dir, approvalsOffFile) }

func isOff(dir, file string) (bool, error) {
	_, err := os.Stat(filepath.Join(dir, file))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// Switch turns the questions and the approvals on the page on or off; a running dev serve lets those it holds go within
// recheck.
func Switch(dir string, on bool) error {
	return errors.Join(flip(dir, approvalsOffFile, on), SwitchQuestions(dir, on))
}

// SwitchQuestions is Switch for the questions alone.
func SwitchQuestions(dir string, on bool) error { return flip(dir, offFile, on) }

func flip(dir, file string, on bool) error {
	path := filepath.Join(dir, file)
	if !on {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		return os.WriteFile(path, nil, 0o600)
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// conn is a connection of JSON lines, written from any goroutine.
type conn struct {
	net.Conn
	in     *bufio.Scanner
	mu     sync.Mutex
	once   sync.Once
	closed chan struct{}
}

func newConn(c net.Conn) *conn {
	in := bufio.NewScanner(c)
	in.Buffer(nil, maxLine)
	return &conn{Conn: c, in: in, closed: make(chan struct{})}
}

func (c *conn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

func (c *conn) say(m message) error { return c.sayIf(m, nil) }

// sayIf is say unless ok, asked under the write lock right before the write, says no: nothing is written then.
func (c *conn) sayIf(m message, ok func() bool) error {
	line, err := json.Marshal(m)
	if err != nil {
		return err
	}
	if len(line) >= maxLine {
		return errors.New("the message is too long")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if ok != nil && !ok() {
		return nil
	}
	_ = c.SetWriteDeadline(time.Now().Add(sayWait))
	_, err = c.Write(append(line, '\n'))
	return err
}

func (c *conn) hear() (message, error) {
	var m message
	if !c.in.Scan() {
		return m, cmp.Or(c.in.Err(), net.ErrClosed)
	}
	return m, json.Unmarshal(c.in.Bytes(), &m)
}
