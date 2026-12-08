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
	abbreviation = regexp.MustCompile(`(?i)(^|[^\pL])(\pL|al|approx|br|czw|dn|dot|dr|etc|ew|fri|godz|incl|inż|itd|itp|m\.in|max|min|mon|mr|mrs|ms|np|nr|ok|pkt|pon|poz|prof|pt|sat|sob|sp|str|sun|śr|św|tel|thu|tj|tue|tzn|tzw|ul|ver|vs|wed|wer|wg|ws|wt)$`)

	// A question that asks for a fact, not about the order before it
	asksFact = regexp.MustCompile(`^((a|i|and|ok|so|btw),? )?(kiedy|ile|o ktorej|gdzie|when('s| (is|are|was|were|will|do|does|did|can)|\W*$)|where|how (long|much|many)|what time|will (any|some|all) of|czy (cos|cokolwiek) z tego)([^\pL]|$)`)
	// A question its writer left without the mark
	asksFirst = regexp.MustCompile(`^((and|so|ok|or|but|a|i|to|no),? )?(czy|a moze|moze by|mam \pL*[aeiouy]c|(should|shall|do|can|could|may)(n't)? (i|we)|maybe|perhaps|what if|what about|how about)([^\pL]|$)`)
	// A question between options, which may stand above or below it
	choice = word(`which|ktor\pL*|prefer|wolisz|wolicie|co (jest )?(leps\pL*|najpierw|wazniejsz\pL*)|what first`)

	condition = word(`if|unless|as soon as|as long as|provided that|assuming|jesli|jezeli|gdyby|o ile|chyba ze|pod warunkiem|jak tylko|dopiero`)
	// "Once CI passes, release it"
	conditionFirst = regexp.MustCompile(`^(once|when|gdy|kiedy|jak) [^,]*,`)
	// A condition, or a part of the work ("the crash when the list is empty"): only a quote that cuts it off is refused
	conditionCut = regexp.MustCompile(`(^|[^\pL])(once|when|gdy|kiedy)([^\pL]|$)|(^|, )jak `)
	// What to find out or tell, and phrases that only look like a condition
	noCondition = word(`(check|see|verify|find out|ask me|ask|tell me|message me|ping me|let me know|sprawdz|zobacz|zapytaj|daj znac|daj mi znac|powiedz|napisz),? (if|when|once|gdy|kiedy|jak|jesli|jezeli)|` +
		`as soon as possible|once (more|again)|jak (naj\pL+|mowi\pL+|wyzej|zwykle|zawsze)|an if|dopiero co|((crash|fail|break|bug|error)\pL*|blad),? (if|jesli|jezeli)`)

	// An order on the answer to the question before it ("Is CI green? Then release it."), unless that is a statement
	// with a tag ("CI is green, right?")
	onAnswer  = regexp.MustCompile(`^((and|ok|so|a|no),? )?(then|in that case|wtedy|w takim razie|to)([^\pL]|$)|(^|[^\pL])(then|in that case|wtedy|w takim razie)[^\pL]*$`)
	tagged    = regexp.MustCompile(`, (right|ok|tak|prawda)\?$`)
	asksAtAll = regexp.MustCompile(`^((and|so|ok|but|a|i),? )?(is|are|was|were|do|does|did|has|have|can|could|will|would|should|czy|when|what|who|where|which|why|how|kiedy|co|kto|gdzie|jak|ile)([^\pL]|$)`)
	// A short condition alone: "If CI passes."
	conditionAlone = regexp.MustCompile(`^(if|when|once|jesli|jezeli|gdy|jak)( [^\s,?？]+){1,3}$`)

	takesBack = regexp.MustCompile(`^(no|nie|wait|stop|cancel|czekaj|poczekaj|anuluj|actually don't)([,.!]|$)|(^|[^\pL])(jednak nie|never mind)([^\pL]|$)|^((but|ale),? )?(only if|unless|tylko jesli|tylko jezeli|chyba ze)([^\pL]|$)`)
	doubts    = word(`or|rather|instead|maybe|better|actually|should|would|first|too|early|no|not|\pL+n't|` +
		`albo|lub|moze|lepiej|jednak|raczej|zamiast|najpierw|wczesnie|nie|chyba|ok|dobrze|safe|ci|green|pass(es)?|zielon\pL*|przejd\pL*`)
	negated = `(^|[^\pL])(don't|do not|not|never|nie) `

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
	before = strings.TrimRight(before, "\x00 \t\r\n")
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
		slices.ContainsFunc(all, func(s sentence) bool { return s.asks && !asksFact.MatchString(s.plain) && choice.MatchString(s.plain) })
	quote := plain(words)
	over := len(run) - (j - i)
	cut := func(s sentence) bool { return s.under || s.cuts() && !conditionCut.MatchString(quote) }
	// Of the text above a list only the sentence directly above it sets a condition
	above := slices.IndexFunc(run[:over], func(s sentence) bool { return !s.item })
	if above < 0 {
		above = over - 1
	}
	bound := slices.Concat(run[:above+1], run[over:])
	answers := i > 0 && all[i-1].asks && onAnswer.MatchString(all[i].plain) &&
		(!tagged.MatchString(all[i-1].plain) || asksAtAll.MatchString(all[i-1].plain))
	// A withdrawal behind an abbreviation's dot ("on Fri. Wait, no.") is still in the order's sentence
	_, rest, found := strings.Cut(all[j-1].plain, strings.TrimRight(quote, "."))
	if !found {
		rest = all[j-1].plain
	}
	var after []sentence
	for _, p := range strings.Split(rest, ". ")[1:] {
		after = append(after, sentence{plain: p})
	}
	not := regexp.MustCompile(negated + regexp.QuoteMeta(quote) + `([^\pL\pN]|$)`)
	switch {
	case asks && command:
		return "the quoted sentence holds a question, not a plain command"
	case asks:
		return "the quoted sentence is a question, not a go"
	case answers, slices.ContainsFunc(bound, cut), slices.ContainsFunc(all[:i], func(s sentence) bool { return s.under && holds(s.plain, quote) }):
		return "the quoted words stand under a condition"
	case slices.ContainsFunc(run, func(s sentence) bool { return not.MatchString(s.plain) }):
		return "the user's message says not to do the quoted words"
	case doubted(slices.Concat(after, all[j:], newer)):
		return "what the user wrote after the quoted words may withdraw it"
	}
	return ""
}

// cuts reports a condition in s, or a part of the work that reads as one.
func (s sentence) cuts() bool {
	return conditionCut.MatchString(noCondition.ReplaceAllString(s.plain, " "))
}

// heads are the sentences of before that a list's item after them stands under: the text above the list and items
// ending in ":" or asking about those below.
func heads(before []sentence, item bool) []sentence {
	if !item {
		return nil
	}
	var over []sentence
	for i, s := range slices.Backward(before) {
		if !s.item || strings.HasSuffix(s.plain, ":") || s.asks && !asksFact.MatchString(s.plain) {
			over = append(over, s)
		}
		if !s.item && i > 0 && before[i-1].item {
			break
		}
	}
	return over
}

// doubted reports whether after, what the user wrote after an order, may withdraw it. Once it asks anything, only
// questions of fact and sentences without a word of doubt pass.
func doubted(after []sentence) bool {
	asks := slices.ContainsFunc(after, func(s sentence) bool { return s.asks })
	return slices.ContainsFunc(after, func(s sentence) bool {
		return takesBack.MatchString(s.plain) || conditionAlone.MatchString(noCondition.ReplaceAllString(s.plain, " ")) ||
			asks && (s.asks && !asksFact.MatchString(s.plain) || !s.asks && s.cuts() || s.under || doubts.MatchString(s.plain) || withdraws.MatchString(s.plain))
	})
}
