package todo

import (
	"regexp"
	"slices"
	"strings"
	"unicode"
)

// stopWords are common words that say nothing of an ask's topic.
var stopWords = map[string]bool{
	"ok":    true,
	"przed": true, "teraz": true, "jeszcze": true, "który": true, "która": true, "które": true, "jakie": true, "czego": true,
	"this": true, "that": true, "with": true, "from": true, "what": true, "when": true, "which": true, "should": true,
	"have": true, "does": true, "into": true, "then": true, "them": true, "they": true, "your": true,
}

// topicWords are question's words that name its topic: an all-caps name (LT, UAT), a word with a digit (v0.9.2, 14:00),
// else a word of 4+ letters cut to its first 5 (moduł, modułu); stop words left out.
func topicWords(question string) map[string]bool {
	words := map[string]bool{}
	for _, w := range strings.FieldsFunc(timeColons(question), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '.' && r != '-' && r != ':'
	}) {
		w = strings.Trim(w, ".-:")
		letters := 0
		for _, r := range w {
			if unicode.IsLetter(r) {
				letters++
			}
		}
		lower := strings.ToLower(w)
		switch {
		case strings.ContainsFunc(w, unicode.IsDigit):
			words[lower] = true
		case stopWords[lower]:
		case letters >= 2 && w == strings.ToUpper(w):
			words[lower] = true
		case letters >= 4:
			words[string([]rune(lower)[:min(5, len([]rune(lower)))])] = true
		}
	}
	return words
}

// timeColons is s with a colon kept only between two digits (14:00), else a space.
func timeColons(s string) string {
	r := []rune(s)
	for i, c := range r {
		if c == ':' && (i == 0 || i == len(r)-1 || !unicode.IsDigit(r[i-1]) || !unicode.IsDigit(r[i+1])) {
			r[i] = ' '
		}
	}
	return string(r)
}

var referenceNumber = regexp.MustCompile(`#[0-9]+\b`)

// Similar reports whether questions a and b likely ask the same decision: the same text, or 3 topic words or more in
// common, 2 of them with a letter (a shared date, time or number names no decision), a third of the shorter one's at least.
func Similar(a, b string) bool {
	if strings.EqualFold(strings.Join(strings.Fields(a), " "), strings.Join(strings.Fields(b), " ")) {
		return true
	}
	ra, rb := referenceNumber.FindAllString(a, -1), referenceNumber.FindAllString(b, -1)
	if len(ra) > 0 && len(rb) > 0 && !slices.ContainsFunc(ra, func(n string) bool { return slices.Contains(rb, n) }) {
		return false
	}
	wa, wb := topicWords(a), topicWords(b)
	shared, named := 0, 0
	for w := range wa {
		if wb[w] {
			shared++
			if strings.ContainsFunc(w, unicode.IsLetter) {
				named++
			}
		}
	}
	return shared >= 3 && named >= 2 && shared*3 >= min(len(wa), len(wb))
}
