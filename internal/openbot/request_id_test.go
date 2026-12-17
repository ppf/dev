package openbot

import (
	"strings"
	"testing"
)

func TestCheckRequestID(t *testing.T) {
	for _, ok := range []string{
		"a",
		"req-1",
		"szef-20261216-901-a1",
		"A_B.C:D-0",
		strings.Repeat("x", MaxRequestID),
	} {
		if err := CheckRequestID(ok); err != nil {
			t.Errorf("CheckRequestID(%q) = %v, want nil", ok, err)
		}
	}
	for _, tc := range []struct {
		id, want string
	}{
		{"", "--request-id is required"},
		{strings.Repeat("x", MaxRequestID+1), "at most 80"},
		{"has space", "only letters, digits"},
		{"has/slash", "only letters, digits"},
		{"has\nnewline", "only letters, digits"},
		{"ząb", "only letters, digits"},
	} {
		if err := CheckRequestID(tc.id); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("CheckRequestID(%q) = %v, want %q", tc.id, err, tc.want)
		}
	}
}
