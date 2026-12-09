package channels

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ppf/dev/internal/config"
)

// Message is the minimal privacy-preserving identifier returned by a channel driver.
// Drivers must never include message subject, sender, or body in returned messages.
type Message struct {
	ID         string    `json:"id"`
	ReceivedAt time.Time `json:"received_at,omitempty"`
}

// PollError classifies channel availability failures so callers can emit single warnings.
type PollError struct {
	Status string
	Err    error
}

func (e *PollError) Error() string {
	if e == nil {
		return ""
	}
	if e.Err == nil {
		return e.Status
	}
	return fmt.Sprintf("%s: %v", e.Status, e.Err)
}

func (e *PollError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// StatusOfError returns the classified channel status for err (StatusError if unclassified).
func StatusOfError(err error) string {
	if err == nil {
		return StatusOK
	}
	var pe *PollError
	if errors.As(err, &pe) && pe.Status != "" {
		return pe.Status
	}
	return StatusError
}

// Driver polls a single configured channel for matching message identifiers without modifying the source.
type Driver interface {
	Type() string
	Poll(ctx context.Context, ch config.Channel) ([]Message, error)
}

// Registry maps channel types (e.g. "mail", "slack", "teams", "fake") to their Driver implementation.
type Registry struct {
	drivers map[string]Driver
}

// NewRegistry creates a Registry pre-populated with drivers.
func NewRegistry(drivers ...Driver) *Registry {
	r := &Registry{drivers: make(map[string]Driver, len(drivers))}
	for _, d := range drivers {
		if d != nil && d.Type() != "" {
			r.drivers[d.Type()] = d
		}
	}
	return r
}

// DefaultRegistry returns a Registry with the built-in v1 drivers ("mail").
func DefaultRegistry() *Registry {
	return NewRegistry(NewMailDriver())
}

// Register adds a Driver to the registry, rejecting duplicate or unnamed driver types.
func (r *Registry) Register(d Driver) error {
	if d == nil {
		return errors.New("channel driver cannot be nil")
	}
	t := strings.TrimSpace(d.Type())
	if t == "" {
		return errors.New("channel driver type cannot be empty")
	}
	if r.drivers == nil {
		r.drivers = make(map[string]Driver)
	}
	if _, exists := r.drivers[t]; exists {
		return fmt.Errorf("channel driver %q already registered", t)
	}
	r.drivers[t] = d
	return nil
}

// Get looks up the Driver registered for channelType.
func (r *Registry) Get(channelType string) (Driver, bool) {
	if r == nil || r.drivers == nil {
		return nil, false
	}
	d, ok := r.drivers[channelType]
	return d, ok
}

// Poll polls an approved channel entry through its registered Driver.
// Non-active entries (waiting, changed, withdrawn, invalid) are always refused.
func (r *Registry) Poll(ctx context.Context, entry Entry) ([]Message, error) {
	if !entry.Usable() {
		return nil, fmt.Errorf("channel %s/%s is %s (must be active to poll)", entry.Project, entry.Channel.Name, entry.State)
	}
	d, ok := r.Get(entry.Channel.Type)
	if !ok {
		return nil, fmt.Errorf("no driver registered for channel type %q", entry.Channel.Type)
	}
	return d.Poll(ctx, entry.Channel)
}

// ExtractEmailAddress extracts and lowercases the email address from a header value
// such as `Display Name <user@orlen.pl>` or `user@orlen.pl`.
func ExtractEmailAddress(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if lt := strings.LastIndex(s, "<"); lt >= 0 {
		if gt := strings.Index(s[lt+1:], ">"); gt >= 0 {
			s = strings.TrimSpace(s[lt+1 : lt+1+gt])
		}
	}
	return strings.ToLower(strings.TrimSpace(s))
}

// MatchSender evaluates ch's deny-lists and allow-lists against a sender string.
// Hard deny-lists (NeverSenders, NeverDomains) are always checked before allow-lists.
func MatchSender(rawSender string, ch config.Channel) bool {
	addr := ExtractEmailAddress(rawSender)
	if addr == "" {
		return false
	}
	domain := ""
	if at := strings.LastIndex(addr, "@"); at >= 0 && at+1 < len(addr) {
		domain = addr[at+1:]
	}

	// Hard deny-lists always win.
	for _, ns := range ch.NeverSenders {
		if strings.EqualFold(addr, strings.TrimSpace(ns)) {
			return false
		}
	}
	for _, nd := range ch.NeverDomains {
		if domainMatches(domain, nd) {
			return false
		}
	}

	// If no allow-list is configured, any non-denied sender matches.
	if len(ch.Senders) == 0 && len(ch.SenderDomains) == 0 {
		return true
	}
	for _, s := range ch.Senders {
		if strings.EqualFold(addr, strings.TrimSpace(s)) {
			return true
		}
	}
	for _, d := range ch.SenderDomains {
		if domainMatches(domain, d) {
			return true
		}
	}
	return false
}

func domainMatches(senderDomain, ruleDomain string) bool {
	sd := strings.ToLower(strings.TrimSpace(senderDomain))
	rd := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(ruleDomain), "."))
	if sd == "" || rd == "" {
		return false
	}
	return sd == rd || strings.HasSuffix(sd, "."+rd)
}
