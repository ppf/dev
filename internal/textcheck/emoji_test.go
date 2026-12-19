package textcheck

import (
	"testing"
	"unicode"
)

func TestEmojiBase(t *testing.T) {
	n := 0
	for r := rune(0); r <= unicode.MaxRune; r++ {
		if unicode.Is(EmojiBase, r) {
			n++
		}
	}
	// The list's 371 bases less the 12 of a keycap
	if n != 359 {
		t.Errorf("%d bases, want 359", n)
	}
	for _, r := range "\u00a9\u2139\u203c\u2764\u3299\U0001f004\U0001f3f3\U0001f6f3" {
		if !unicode.Is(EmojiBase, r) {
			t.Errorf("%U is no base", r)
		}
	}
	for _, r := range "1#a\U0001faf8\u00e9\u20ac\u2192\U0001f3fd\ufe0f" {
		if unicode.Is(EmojiBase, r) {
			t.Errorf("%U is a base", r)
		}
	}
}
