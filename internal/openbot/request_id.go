package openbot

import (
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// MaxRequestID is the maximum length of a bot --request-id value.
const MaxRequestID = 80

// CheckRequestID refuses an empty or over-long request id, or one with characters
// other than ASCII letters, digits, and . _ : -.
func CheckRequestID(id string) error {
	switch {
	case id == "":
		return errors.New("--request-id is required")
	case len(id) > MaxRequestID:
		return fmt.Errorf("--request-id is %d characters, at most %d", len(id), MaxRequestID)
	case strings.ContainsFunc(id, func(r rune) bool {
		return !(r < utf8.RuneSelf && (unicode.IsLetter(r) || unicode.IsDigit(r) || strings.ContainsRune("._:-", r)))
	}):
		return fmt.Errorf("--request-id %q: only letters, digits and . _ : -", id)
	}
	return nil
}
