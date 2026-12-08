package inbox

import (
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

// sentence is one of a typed message's: asks a question, under a condition it sets, item one of a list's.
type sentence struct {
	text, plain       string
	asks, under, item bool
}

// word matches any of the alternatives as whole words in plain text.
func word(alternatives string) *regexp.Regexp {
	return regexp.MustCompile(`(^|[^\pL])(` + alternatives + `)([^\pL]|$)`)
}

var (
	// Where a sentence may end: its marks with closing quotes or brackets, or a line break
	mayEnd    = regexp.MustCompile(`[.!?？]+[)\]"'”’»]*([\s\x00]+|$)|\s*\n\s*`)
	blankLine = regexp.MustCompile(`\n[^\S\n]*\n`)
	listLine  = regexp.MustCompile(`^\s*([-*+•–]|\d+[.)]|\pL[.)])\s+`)
	// A single letter too: an initial, "e.g", "z o.o"
	abbreviation = regexp.MustCompile(`(?i)(^|[^\pL])(\pL|al|approx|br|dn|dot|dr|etc|ew|godz|incl|inż|itd|itp|m\.in|max|min|mr|mrs|ms|np|nr|ok|pkt|poz|prof|pt|sp|str|św|tel|tj|tzn|tzw|ul|ver|vs|wer|wg|ws)$`)

	// A question that asks for a fact, not about the order before it
	asksFact = regexp.MustCompile(`^((a|i|and|ok|so|btw),? )?(kiedy|ile|o ktorej|kto|gdzie|when|who|where|how (long|much|many)|what time|will (any|some|all) of|czy (cos|cokolwiek) z tego)([^\pL]|$)`)
	// A question its writer left without the mark
	asksFirst = regexp.MustCompile(`^((and|so|ok|or|but|a|i|to|no),? )?(czy|a moze|moze by|mam \pL+c|(should|shall|do|can|could|may)(n't)? (i|we)|maybe|perhaps|what if|what about|how about)([^\pL]|$)`)
	// A question between options, which may stand above or below it
	choice = word(`which|ktor\pL*|prefer|wolisz|wolicie|co (jest )?(leps\pL*|najpierw|wazniejsz\pL*)|what first`)

	condition = word(`if|unless|as soon as|as long as|provided that|assuming|jesli|jezeli|gdyby|o ile|chyba ze|pod warunkiem|jak tylko|dopiero`)
	// "Once CI passes, release it"
	conditionFirst = regexp.MustCompile(`^(once|when|gdy|kiedy|jak) [^,]*,`)
	// A condition, or a part of the work ("the crash when the list is empty"): only a quote that cuts it off is refused
	conditionCut = regexp.MustCompile(`(^|[^\pL])(once|when|gdy|kiedy)([^\pL]|$)|, jak `)
	// What to find out or tell, and phrases that only look like a condition
	noCondition = word(`(check|see|verify|find out|ask me|ask|tell me|message me|ping me|let me know|sprawdz|zobacz|zapytaj|daj znac|daj mi znac|powiedz|napisz),? (if|when|once|gdy|kiedy|jak|jesli|jezeli)|` +
		`as soon as possible|once (more|again)|jak (naj\pL+|mowi\pL+|wyzej|zwykle|zawsze)`)

	takesBack = regexp.MustCompile(`^(no|nie)([,.!]|$)|(^|[^\pL])(jednak nie|never mind)([^\pL]|$)|^((but|ale),? )?(only if|unless|tylko jesli|tylko jezeli|chyba ze)([^\pL]|$)`)
	doubts    = word(`or|rather|instead|maybe|better|actually|should|would|first|too|early|no|not|\pL+n't|` +
		`albo|lub|moze|lepiej|jednak|raczej|zamiast|najpierw|wczesnie|nie|chyba`)

	unaccent = strings.NewReplacer("ą", "a", "ć", "c", "ę", "e", "ł", "l", "ń", "n", "ó", "o", "ś", "s", "ź", "z", "ż", "z", "’", "'", "\x00", " ")
)

// plain is s as the word lists match it: folded, without its list marker, Polish accents and curly apostrophes.
func plain(s string) string {
	return fold(unaccent.Replace(strings.ToLower(listLine.ReplaceAllString(s, ""))))
}

// sentences splits typed; where an end is in doubt it goes on, so a question keeps all its words.
func sentences(typed string) []sentence {
	// Same length, so an index into one is one into the other
	masked := url.ReplaceAllStringFunc(typed, func(u string) string { return strings.Repeat("x", len(u)) })
	var all []sentence
	start, item := 0, listLine.MatchString(masked)
	add := func(end int) {
		if strings.Trim(masked[start:end], "\x00 \t\r\n") == "" {
			return
		}
		p := plain(masked[start:end])
		sure := noCondition.ReplaceAllString(p, " ")
		all = append(all, sentence{
			text:  typed[start:end],
			plain: p,
			asks:  strings.ContainsAny(p, "?？") || asksFirst.MatchString(p),
			under: condition.MatchString(sure) || conditionFirst.MatchString(sure),
			item:  item,
		})
	}
	for _, m := range mayEnd.FindAllStringIndex(masked, -1) {
		end, next := masked[m[0]:m[1]], masked[m[1]:]
		if !ends(masked[start:m[0]], end, next) {
			continue
		}
		add(m[1])
		start = m[1]
		if strings.Contains(end, "\n") {
			item = listLine.MatchString(next)
		}
	}
	add(len(masked))
	return all
}

// ends reports whether the sentence before ends at end, a match of mayEnd, with next after it.
func ends(before, end, next string) bool {
	if next == "" || strings.Contains(end, "\n") && listLine.MatchString(next) {
		return true
	}
	first, _ := utf8.DecodeRuneInString(next)
	line, _, _ := strings.Cut(next, "\n")
	fact := asksFact.MatchString(plain(line))
	marks := strings.TrimRight(end, "\x00 \t\r\n")
	if marks == "" {
		return strings.TrimRight(before, ",:;") == before &&
			(blankLine.MatchString(end) || fact && unicode.IsUpper(first) && strings.ContainsAny(line, "?？"))
	}
	closed := strings.TrimRight(marks, `)]"'”’»`) != marks
	switch {
	case strings.Contains(marks, ".."), closed && !unicode.IsUpper(first):
		return false
	case marks != "." || blankLine.MatchString(end):
		return true
	}
	// "incl. tests", "8. grudnia": a dot before a small letter or a number ends nothing but before a question of fact
	return !abbreviation.MatchString(before) && (fact || !unicode.IsLower(first) && !unicode.IsDigit(first))
}

// orderRefusal is why words, where they stand last in all, are no order, "" when they are; newer is from later messages.
func orderRefusal(all, newer []sentence, words string, command bool) string {
	in := func(i, j int) bool {
		var text strings.Builder
		for _, s := range all[i:j] {
			text.WriteString(s.text + " ")
		}
		return holds(fold(text.String()), fold(words))
	}
	// The shortest run of sentences holding them
	i := sort.Search(len(all), func(i int) bool { return !in(i, len(all)) }) - 1
	if i < 0 {
		return "the quoted words stand in no sentence of the user's latest message"
	}
	j := i + 1 + sort.Search(len(all)-i-1, func(n int) bool { return in(i, i+1+n) })
	run := append(heads(all[:i], all[i].item), all[i:j]...)
	asks := slices.ContainsFunc(run, func(s sentence) bool { return s.asks }) ||
		slices.ContainsFunc(all, func(s sentence) bool { return s.asks && choice.MatchString(s.plain) })
	cut := func(s sentence) bool {
		return s.under || conditionCut.MatchString(noCondition.ReplaceAllString(s.plain, " ")) && !conditionCut.MatchString(plain(words))
	}
	switch {
	case asks && command:
		return "the quoted sentence holds a question, not a plain command"
	case asks:
		return "the quoted sentence is a question, not a go"
	case slices.ContainsFunc(run, cut):
		return "the quoted words stand under a condition"
	case doubted(slices.Concat(all[j:], newer)):
		return "what the user wrote after the quoted words may withdraw it"
	}
	return ""
}

// heads are the sentences of before that a list's item stands under: the one above the list and items ending in ":".
func heads(before []sentence, item bool) []sentence {
	var over []sentence
	for i := len(before) - 1; item && i >= 0; i-- {
		item = before[i].item
		if !item || strings.HasSuffix(before[i].plain, ":") {
			over = append(over, before[i])
		}
	}
	return over
}

// doubted reports whether after, what the user wrote after an order, may withdraw it. Once it asks anything, only
// questions of fact and sentences without a word of doubt pass.
func doubted(after []sentence) bool {
	asks := slices.ContainsFunc(after, func(s sentence) bool { return s.asks })
	return slices.ContainsFunc(after, func(s sentence) bool {
		return takesBack.MatchString(s.plain) ||
			asks && (s.asks && !asksFact.MatchString(s.plain) || !s.asks && s.under || doubts.MatchString(s.plain) || withdraws.MatchString(s.plain))
	})
}
