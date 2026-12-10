package bossclear

import (
	"testing"

	"github.com/ppf/dev/internal/control"
)

func TestAutoManagerOwned(t *testing.T) {
	cases := []struct {
		name                         string
		mark, id, created, att, last string
		want                         bool
	}{
		{"fresh auto-started unattached", "$1-1700000001", "$1", "1700000001", "0", "", true},
		{"fresh auto-started last_attached 0", "$1-1700000001", "$1", "1700000001", "0", "0", true},
		{"manual manager unmarked", "", "$1", "1700000001", "0", "", false},
		{"different session id", "$1-1700000001", "$2", "1700000001", "0", "", false},
		{"restored session different created", "$1-1700000001", "$1", "1700000999", "0", "", false},
		{"currently attached", "$1-1700000001", "$1", "1700000001", "1", "1700000010", false},
		{"attached earlier and detached", "$1-1700000001", "$1", "1700000001", "0", "1700000010", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := control.AutoManagerOwned(tc.mark, tc.id, tc.created, tc.att, tc.last); got != tc.want {
				t.Errorf("AutoManagerOwned(%q, %q, %q, %q, %q) = %v, want %v", tc.mark, tc.id, tc.created, tc.att, tc.last, got, tc.want)
			}
		})
	}
}
