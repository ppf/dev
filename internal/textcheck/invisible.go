package textcheck

import "unicode"

// Invisible includes printable fillers and selectors that can hide text in a prompt.
func Invisible(r rune) bool {
	return r == '\u2800' || unicode.In(r, unicode.Other_Default_Ignorable_Code_Point, unicode.Variation_Selector)
}
