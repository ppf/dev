package inbox

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/tmux"
)

func (t dayTarget) deliver(c *tmux.Client, clk control.Clock) (bool, error) {
	prompt, err := t.submit(c, clk)
	return prompt != "", err
}

func TestManagerMorningOwnerAndReceipt(t *testing.T) {
	for _, scenario := range []string{"wrong pane", "wrong session", "owner after receipt", "late", "timeout", "wrong attempt", "delayed ID"} {
		t.Run(scenario, func(t *testing.T) {
			f := newDayFixture(t)
			b := f.boss.Box
			pane, session := f.pane, b.session
			now := time.Now()
			deadline := now.Add(time.Second)
			date := now.Format(time.DateOnly)
			if scenario == "wrong pane" {
				pane = "%2"
			}
			if scenario == "wrong session" {
				session = "$2-100"
			}
			if scenario == "delayed ID" {
				f.current = ""
			}
			clk := control.Clock{Now: func() time.Time { return now }, Sleep: func(d time.Duration) {
				now = now.Add(d)
				if f.current == "" {
					f.current = "fake"
					return
				}
				if f.enters == 0 || scenario == "timeout" || scenario == "late" {
					return
				}
				rec, err := readDay(b.dayPath(date), date)
				if err != nil {
					t.Fatal(err)
				}
				if scenario == "wrong attempt" {
					rec.Attempt = "different"
					rec.Received = true
					if err := writeDurableJSON(b.dayPath(date), rec); err != nil {
						t.Fatal(err)
					}
					return
				}
				if err := b.receiveDay("%1", "fake", rec.prompt()); err != nil {
					t.Fatal(err)
				}
				if scenario == "owner after receipt" {
					f.current = "new"
				}
			}}
			status, err := ManagerMorning(f.client, clk, pane, session, deadline)
			switch scenario {
			case "wrong pane", "wrong session":
				if !errors.Is(err, errDayOwner) || f.pastes != 0 {
					t.Fatal(status, err)
				}
			case "delayed ID":
				if err != nil || !strings.Contains(status, "Morning review") || f.enters != 1 {
					t.Fatal(status, err)
				}
			default:
				if !errors.Is(err, errDayUnconfirmed) || f.enters != 1 || status != "" {
					t.Fatal(status, err)
				}
			}
			if scenario == "late" {
				rec, err := readDay(b.dayPath(date), date)
				if err != nil {
					t.Fatal(err)
				}
				if err := b.receiveDay("%1", "fake", rec.prompt()); err != nil {
					t.Fatal(err)
				}
				status, err = ManagerMorning(f.client, clk, "", "", deadline)
				if err != nil || !strings.Contains(status, "Morning review") || f.enters != 1 {
					t.Fatal(status, err)
				}
			}
		})
	}
}

func TestManagerMorningMidnightReceipt(t *testing.T) {
	f := newDayFixture(t)
	f.current = ""
	now := time.Date(2026, 12, 19, 23, 59, 59, 990000000, time.Local)
	b := f.boss.Box
	clk := control.Clock{Now: func() time.Time { return now }, Sleep: func(d time.Duration) {
		now = now.Add(d)
		f.current = "fake"
		if f.enters == 0 {
			return
		}
		date := now.Format(time.DateOnly)
		rec, err := readDay(b.dayPath(date), date)
		if err != nil {
			t.Fatal(err)
		}
		if !rec.Received {
			if err := b.receiveDay(f.pane, f.current, rec.prompt()); err != nil {
				t.Fatal(err)
			}
		}
	}}
	got, err := ManagerMorning(f.client, clk, f.pane, b.session, now.Add(time.Second))
	if err != nil || !strings.Contains(got, "Morning review 2026-12-20") || f.enters != 1 {
		t.Fatal(got, err)
	}
}

func TestManagerMorningMidnightDraft(t *testing.T) {
	f := newDayFixture(t)
	now := time.Date(2026, 12, 19, 23, 59, 59, 990000000, time.Local)
	clk := control.Clock{Now: func() time.Time { return now }, Sleep: func(d time.Duration) { now = now.Add(d) }}
	got, err := ManagerMorning(f.client, clk, f.pane, f.boss.Box.session, now.Add(time.Second))
	if !errors.Is(err, errDayUnconfirmed) || got != "" || f.enters != 0 || !strings.Contains(f.draft, "2026-12-19") {
		t.Fatal(got, err, f.enters, f.draft)
	}
}
