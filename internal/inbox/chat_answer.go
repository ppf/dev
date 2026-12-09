package inbox

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/ppf/dev/internal/todo"
)

const chatStaysOpen = ": the card stays open"

// LatestChatAnswer verifies human provenance for closing an open dev todo card from the latest message in the manager's
// transcript at path (--chat). Unlike LatestGo, there is NO walk-back past newer messages, images are refused,
// blockquotes and attributed quotes are stripped, and a transcript row timestamp is required so dev can prove the card
// is strictly older than the message.
func LatestChatAnswer(path, quoted string) (Go, error) {
	if fold(quoted) == "" {
		return Go{}, errors.New("--chat: no words quoted" + chatStaysOpen)
	}
	turn, base, allHumans, err := readTurnWithTail(path, "--chat", chatStaysOpen)
	if err != nil {
		return Go{}, err
	}
	if base >= len(turn) {
		return Go{}, errors.New("--chat: no verifiable user message in the latest turn" + chatStaysOpen)
	}
	last := turn[len(turn)-1]
	raw := last.text()
	if why := typedRefusal(last, raw, true); why != "" {
		return Go{}, errors.New("--chat: " + why + chatStaysOpen)
	}
	if last.hasImage() {
		return Go{}, errors.New("--chat: messages with images cannot close a card" + chatStaysOpen)
	}
	at := last.at()
	if at.IsZero() {
		return Go{}, errors.New("--chat: the user's latest message has no timestamp to compare with the card" + chatStaysOpen)
	}
	sanitized := sanitizeChatText(raw)
	if strings.Trim(sanitized, "\x00 \t\n") == "" {
		return Go{}, errors.New("--chat: the user's latest message is pasted or quoted text, not typed" + chatStaysOpen)
	}
	if !holds(fold(sanitized), fold(quoted)) {
		return Go{}, fmt.Errorf("--chat: %q is not in the user's latest message%s", quoted, chatStaysOpen)
	}
	src := SourceTyped
	if last.PromptSource == "suggestion_accepted" {
		src = SourceSuggestion
	}
	g := Go{
		UUID:            last.UUID,
		Text:            strings.TrimSpace(strings.ReplaceAll(sanitized, "\x00", " ")),
		RawText:         raw,
		Source:          src,
		At:              at,
		HasImage:        false,
		Offset:          last.offset,
		PrevHumanOffset: last.prevHumanOffset,
	}
	for _, h := range allHumans {
		if h.Offset < g.Offset {
			g.PriorHumans = append(g.PriorHumans, h)
		}
	}
	return g, nil
}

// sanitizeChatText replaces pasted blocks, image markers, Markdown blockquotes, and attributed quoted speech with NUL
// separators so quoted or pasted text can never supply a card number, project name, or answer words. Linear time O(n).
func sanitizeChatText(raw string) string {
	s := strings.ReplaceAll(raw, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	s = pasted.ReplaceAllString(s, "\x00")
	s = imageMarker.ReplaceAllString(s, "\x00")
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		if strings.HasPrefix(strings.TrimLeft(l, " \t"), ">") {
			lines[i] = "\x00"
		}
	}
	s = strings.Join(lines, "\n")
	return stripAttributedQuotes(s)
}

// attributionVerb matches natural third-party/reporting attribution WITH OR WITHOUT a colon ("She said \"Merge\"",
// "Napisała: „Merge”", "He told me 'Merge'", "Proponuje \"Merge\"").
var attributionVerb = regexp.MustCompile(`(?i)(?:^|[^\pL])(?:said|says|wrote|writes|asked|asks|replied|replies|told|tells|mentioned|mentions|suggested|suggests|proposed|proposes|quoted|quotes|napisał|napisała|napisal|napisala|powiedział|powiedziała|powiedzial|powiedziala|pisze|pyta|odpisał|odpisała|odpisal|odpisala|twierdzi|wspomniał|wspomniała|wspomnial|wspomniala|proponuje|sugeruje)(?:\s+(?:me|us|him|her|them|to\s+\pL+|mi|nam|mu|jej|im))?\s*:?\s*$`)

// stripAttributedQuotes replaces quoted speech following an attribution (with or without a colon) with NUL in a single
// O(n) linear pass.
func stripAttributedQuotes(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	i := 0
	for i < len(s) {
		r, w := utf8.DecodeRuneInString(s[i:])
		closeQuote := rune(0)
		switch r {
		case '"':
			closeQuote = '"'
		case '„':
			closeQuote = '”'
		case '“':
			closeQuote = '”'
		case '«':
			closeQuote = '»'
		case '\'':
			closeQuote = '\''
		}
		if closeQuote != 0 {
			lo := max(0, i-64)
			for lo > 0 && !utf8.RuneStart(s[lo]) {
				lo--
			}
			if nl := strings.LastIndexByte(s[lo:i], '\n'); nl >= 0 {
				lo += nl + 1
			}
			if attributionVerb.MatchString(s[lo:i]) {
				b.WriteByte('\x00')
				i += w
				for i < len(s) {
					cr, cw := utf8.DecodeRuneInString(s[i:])
					i += cw
					if cr == closeQuote || cr == '\n' {
						break
					}
				}
				continue
			}
		}
		b.WriteString(s[i : i+w])
		i += w
	}
	return b.String()
}

var (
	nonCardPrefix = map[string]bool{
		"pr": true, "mr": true, "pull": true, "issue": true, "commit": true,
		"v": true, "ver": true, "version": true,
	}
	nonCardSuffix = map[string]bool{
		"zł": true, "zl": true, "pln": true, "usd": true, "eur": true, "gbp": true,
		"min": true, "godz": true, "dni": true, "sec": true, "ms": true,
		"kb": true, "mb": true, "gb": true, "px": true, "tokens": true, "tokenów": true, "tokenow": true,
	}
)

// ContainsCardID reports whether text (already sanitized or raw) references card number id as a standalone number or
// #id token, rejecting URLs, PR/MR/issue references, versions, decimals, dates, times, percentages, and currency amounts.
// Strictly O(n) linear time.
func ContainsCardID(text string, id int) bool {
	if id <= 0 {
		return false
	}
	sanitized := text
	if !strings.ContainsRune(sanitized, '\x00') {
		sanitized = sanitizeChatText(text)
	}
	num := strconv.Itoa(id)
	for seg := range strings.SplitSeq(sanitized, "\x00") {
		if segContainsCardID(seg, num) {
			return true
		}
	}
	return false
}

// segContainsCardID walks whitespace-delimited tokens ONCE (O(n)) so repeated digits in a single huge token never
// rescan token boundaries quadratically.
func segContainsCardID(seg, num string) bool {
	n := len(seg)
	i := 0
	for i < n {
		for i < n && isASCIISpace(seg[i]) {
			i++
		}
		tokStart := i
		for i < n && !isASCIISpace(seg[i]) {
			i++
		}
		tokEnd := i
		if tokStart == tokEnd {
			break
		}
		tok := seg[tokStart:tokEnd]
		if strings.Contains(tok, "://") {
			continue
		}
		for off := 0; off < len(tok); {
			idx := strings.Index(tok[off:], num)
			if idx < 0 {
				break
			}
			start := tokStart + off + idx
			end := start + len(num)
			off += idx + len(num)
			if validCardIDAt(seg, start, end) {
				return true
			}
		}
	}
	return false
}

func isASCIISpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r'
}

func validCardIDAt(seg string, start, end int) bool {
	hashPos := -1
	if start > 0 {
		prev, pw := utf8.DecodeLastRuneInString(seg[:start])
		if prev == '#' {
			hashPos = start - pw
			if hashPos > 0 {
				beforeHash, _ := utf8.DecodeLastRuneInString(seg[:hashPos])
				if beforeHash == '/' {
					return false
				}
			}
		} else {
			if unicode.IsLetter(prev) || unicode.IsDigit(prev) || prev == '_' ||
				prev == '/' || prev == '.' || prev == ':' || prev == '$' || prev == '€' || prev == '£' || prev == '+' {
				return false
			}
			if (prev == '-' || prev == ',') && start-pw > 0 {
				beforeSep, _ := utf8.DecodeLastRuneInString(seg[:start-pw])
				if unicode.IsDigit(beforeSep) {
					return false
				}
			}
		}
	}

	checkBefore := start
	if hashPos >= 0 {
		checkBefore = hashPos
	}
	if w := prevWord(seg[:checkBefore]); nonCardPrefix[strings.ToLower(w)] {
		return false
	}

	if end < len(seg) {
		next, nw := utf8.DecodeRuneInString(seg[end:])
		if unicode.IsLetter(next) || unicode.IsDigit(next) || next == '_' ||
			next == '%' || next == '$' || next == '€' || next == '£' {
			return false
		}
		if (next == '.' || next == ':' || next == '/' || next == '-' || next == ',') && end+nw < len(seg) {
			afterSep, _ := utf8.DecodeRuneInString(seg[end+nw:])
			if unicode.IsDigit(afterSep) {
				return false
			}
		}
		if w := nextWord(seg[end:]); nonCardSuffix[strings.ToLower(w)] {
			return false
		}
	}
	return true
}

func prevWord(s string) string {
	s = strings.TrimRight(s, " \t")
	if s == "" {
		return ""
	}
	end := len(s)
	start := end
	for start > 0 && end-start < 24 {
		r, w := utf8.DecodeLastRuneInString(s[:start])
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			break
		}
		start -= w
	}
	return s[start:end]
}

func nextWord(s string) string {
	if s == "" {
		return ""
	}
	r, _ := utf8.DecodeRuneInString(s)
	if !unicode.IsSpace(r) {
		return ""
	}
	s = strings.TrimLeft(s, " \t")
	end := 0
	for end < len(s) && end < 24 {
		r, w := utf8.DecodeRuneInString(s[end:])
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			break
		}
		end += w
	}
	return s[:end]
}

// hasCompetingCardRef reports whether clause references another card number alongside id: any explicit #<other>,
// a paired bare card list ("5 and 6", "5 or 6", "5 i 6", "5 lub 6", "5, 6", "5 / 6"), or any other open card ID.
func hasCompetingCardRef(clause string, id int, otherOpenIDs []int) bool {
	want := strconv.Itoa(id)
	for i := 0; i < len(clause); i++ {
		if clause[i] != '#' || i+1 >= len(clause) || clause[i+1] < '0' || clause[i+1] > '9' {
			continue
		}
		j := i + 1
		for j < len(clause) && clause[j] >= '0' && clause[j] <= '9' {
			j++
		}
		if clause[i+1:j] != want && validCardIDAt(clause, i+1, j) {
			return true
		}
		i = j - 1
	}
	pairedRe := regexp.MustCompile(`(?i)(?:^|[^\pL\pN])#?` + regexp.QuoteMeta(want) + `\s*(?:,|/|&|\+|and|or|i|oraz|lub)\s*#?\d+(?:[^\pL\pN]|$)`)
	if pairedRe.MatchString(clause) {
		return true
	}
	pairedBeforeRe := regexp.MustCompile(`(?i)(?:^|[^\pL\pN])#?\d+\s*(?:,|/|&|\+|and|or|i|oraz|lub)\s*#?` + regexp.QuoteMeta(want) + `(?:[^\pL\pN]|$)`)
	if pairedBeforeRe.MatchString(clause) {
		return true
	}
	for _, oid := range otherOpenIDs {
		if oid > 0 && oid != id && ContainsCardID(clause, oid) {
			return true
		}
	}
	return false
}

// ChatVerifyInput carries the open card metadata and collision context for VerifyChatAnswer.
type ChatVerifyInput struct {
	RawText      string   // raw message text (sanitized internally)
	TargetBoss   string   // target boss session name (e.g. "boss-vitay" or "manager")
	CardID       int      // open card number
	Options      []string // open card options
	CardType     string   // todo.Item.Type (must be an affirmative chat-eligible type)
	AnswerArg    string   // <option|text> argument from dev todo answer
	Quoted       string   // --chat quoted words from the user's message
	Colliders    []string // other boss names that also have open item CardID (or "" for an unread list)
	AllBosses    []string // all known boss names for explicit wrong-boss detection
	OtherOpenIDs []int    // other open card IDs (for bare competing card reference detection)
}

var (
	// Single-word non-action option labels that may be masked ONLY when the card literally offers that exact option
	// and the user chooses it (never multi-word labels or conditions).
	safeOptionWords = map[string]bool{
		"wait": true, "hold": true, "cancel": true, "drop it": true,
		"no": true, "nie": true, "czekaj": true, "poczekaj": true,
		"wstrzymaj": true, "anuluj": true, "zostaw": true,
	}

	imperativeLeadRe       = regexp.MustCompile(`(?i)^(?:(?:and|i|tak|ok|okay|yes|sure|please|proszę|prosze|go\s+ahead\s+and)\s+)*`)
	imperativeSendVerbRe   = regexp.MustCompile(`(?i)^(send|wyślij|wyslij|wyślijcie|wyslijcie)(?:$|[^\pL])`)
	thirdPartySendRe       = regexp.MustCompile(`(?i)(?:^|[^\pL])(?:will|shall|might|may|can|could|should|would|going to|to)\s+send(?:[^\pL]|$)|(?:^|[^\pL])(?:kto|on|ona|oni|one)\s+(?:wyśle|wysle|wyślą|wysla)(?:[^\pL]|$)`)
	optionSelectLeadRe     = regexp.MustCompile(`(?i)^(?:(?:tak|ok|okay|okej|yes|sure)\s*[,:]\s*)?(?:(?:wybieram|wybierz|biorę|biore|weź|wez|zrób|zrob|użyj|uzyj|poproszę|poprosze|daj|pick|choose|take|use|select|go with|opcja|option|odpowiedź|odpowiedz|answer)\s*:?\s*)?`)
	optionPoliteTailRe     = regexp.MustCompile(`(?i)^(?:(?:please|proszę|prosze|teraz|now|od\s+razu|right\s+now|right\s+away|asap|thanks|dzięki|dzieki|dziękuję|dziekuje)(?:\s*[,!.]?\s*|$))+$`)
	peopleSendSimpleRestRe = regexp.MustCompile(`(?i)^(?:(?:it|to|go|ją|ja|je)(?:\s+|$))?(?:(?:teraz|now|od\s+razu|right\s+now|right\s+away|asap|please|proszę|prosze|thanks|dzięki|dzieki|dziękuję|dziekuje)(?:\s*[,!.]?\s*|$))*$`)
	optionModifierPrefixRe = regexp.MustCompile(`(?i)^(?:with|using|only|instead|then|and|z|ze|przez|tylko|i)(?:$|[^\pL])`)
	customDirectiveRe      = regexp.MustCompile(`(?i)^(?:wpisać|wpisac|wpisz|użyj|uzyj|użyć|uzyc|zmień|zmien|zmienić|zmienic|dodaj|dodać|dodac|usuń|usun|usunąć|usunac|zostaw|zostawić|zostawic|zrób|zrob|zrobić|zrobic|wyślij|wyslij|wysłać|wyslac|napisz|napisać|napisac|popraw|poprawić|poprawic|przesuń|przesun|przenieś|przenies|utwórz|utworz|zamknij|otwórz|otworz|uruchom|wybierz|pomiń|pomin|anuluj|zastosuj|odpowiedź\s*:|odpowiedz\s*:|use|write|add|change|update|keep|move|send|fix|run|make|set|put|skip|close|open|create|apply|pick|choose|take|switch|replace|remove|rename|reply|draft|answer\s*:)(?:[^\pL]|$)`)

	genericAcks = map[string]bool{
		"tak": true, "ok": true, "okej": true, "okey": true, "dobrze": true, "jasne": true,
		"zgoda": true, "pewnie": true, "spoko": true, "dawaj": true, "leć": true, "lec": true,
		"zrób": true, "zrob": true, "zrób to": true, "zrob to": true, "nie": true, "dobra": true,
		"git": true, "super": true, "dzięki": true, "dzieki": true, "thx": true, "thanks": true,
		"yes": true, "yeah": true, "yep": true, "yup": true, "okay": true, "sure": true,
		"fine": true, "good": true, "great": true, "go": true, "go ahead": true, "do it": true,
		"proceed": true, "approved": true, "approve": true, "agreed": true, "agree": true,
		"no": true, "nope": true, "nah": true, "lgtm": true, "looks good": true,
	}

	pleasantryPrefixRe = regexp.MustCompile(`(?i)^(?:thanks|thank you|thx|dzięki|dzieki|dziękuję|dziekuje|fyi|noted|about|regarding|btw|i saw|i noticed|i think|maybe|perhaps|probably|checking|looking at|widziałem|widziałam|chyba|może|moze|sprawdzam|patrzę|patrze|odnośnie|odnosnie|w sprawie|co do)(?:[^\pL]|$)`)
	undecidedRe        = regexp.MustCompile(`(?i)(^|[^\pL])(still deciding|am deciding|not sure|haven't decided|haven’t decided|need more context|jeszcze nie wiem|zastanawiam się|zastanawiam sie|jeszcze myślę|jeszcze mysle|potrzebuję więcej|potrzebuje wiecej|nie zdecydowałem|nie zdecydowalem|nie zdecydowałam|nie zdecydowalam)([^\pL]|$)`)

	consentChallengeRe = regexp.MustCompile(`(?i)(^|[^\pL])(when did i approve|did i approve|gdzie ja na to pozwoliłem|gdzie ja na to pozwolilem|kiedy ja na to pozwoliłem|kiedy ja na to pozwolilem|czy ja na to pozwoliłem|czy ja na to pozwolilem)([^\pL]|$)`)
	chatWithdrawRe     = regexp.MustCompile(`(?i)(^|[^\pL])(scratch that|never mind|nevermind|jednak nie|anuluj|cofnij|wstrzymaj|drop it|cancel|nie rób|nie rob|nie wysyłaj|nie wysylaj|nie przekazuj|nie teraz|poczekaj|czekaj|wait|hold)([^\pL]|$)`)
	chatProhibitRe     = regexp.MustCompile(`(?i)(^|[^\pL])(don't|don’t|do not|nie wolno|nigdy|never|must not|mustn't|should not|shouldn't|nie zamykaj|nie akceptuj|nie wybieraj|nie merguj|nie wydawaj|nie odpowiadaj)([^\pL]|$)`)
	chatConditionRe    = regexp.MustCompile(`(?i)(^|[^\pL])(if|unless|provided that|in that event|in that case|only if|when|once|jeśli|jesli|jeżeli|jezeli|gdy|o ile|pod warunkiem|dopiero jak|dopiero gdy|chyba że|chyba ze)([^\pL]|$)`)
	chatJakRe          = regexp.MustCompile(`(?i)(^|[^\pL])jak([^\pL]|$)`)
	chatJakCondVerbRe  = regexp.MustCompile(`(?i)(^|[^\pL])(przejdzie|skończy|skonczy|będzie|bedzie|potwierdzi|zakończy|zakonczy|dostaniemy|wróci|wroci|sprawdzi|zatwierdzi)([^\pL]|$)`)
	chatNegPrefixRe    = regexp.MustCompile(`(?i)(?:^|[^\pL])(nie|not|no|bez|without)\s+$`)
	interrogativeRe    = regexp.MustCompile(`(?i)^(?:czy|cy|is it ok|is it okay|should|could|would|can i|can we|co robimy|which|którą|ktora|który|ktory|what if|do you think)(?:[^\pL]|$)`)
)

// VerifyChatAnswer checks every #736 content guard on a provenance-verified message and returns the resolved answer
// (canonical option label or verbatim custom user text) plus ONLY the minimal verified quote (never leaking unrelated
// chat text to another boss).
func VerifyChatAnswer(in ChatVerifyInput) (resolved, verifiedQuote string, err error) {
	if in.CardType == "" {
		return "", "", fmt.Errorf("--chat: card #%d has no decision --type (unclassified cards stay on their card)%s", in.CardID, chatStaysOpen)
	}
	if !todo.ChatEligibleType(in.CardType) {
		return "", "", fmt.Errorf("--chat: card #%d (%s) cannot be closed from chat%s", in.CardID, in.CardType, chatStaysOpen)
	}
	sanitized := sanitizeChatText(in.RawText)
	if strings.Trim(sanitized, "\x00 \t\n") == "" {
		return "", "", errors.New("--chat: the user's latest message is pasted or quoted text, not typed" + chatStaysOpen)
	}

	foldedFull := fold(sanitized)
	foldedQuoted := fold(in.Quoted)
	if foldedQuoted == "" || !holds(foldedFull, foldedQuoted) {
		return "", "", fmt.Errorf("--chat: %q is not in the user's latest message%s", in.Quoted, chatStaysOpen)
	}

	// Global unmasked safety checks that ALWAYS refuse regardless of option labels.
	if consentChallengeRe.MatchString(foldedFull) {
		return "", "", errors.New("--chat: the user's message challenges consent" + chatStaysOpen)
	}
	if undecidedRe.MatchString(foldedFull) {
		return "", "", errors.New("--chat: the user has not decided yet" + chatStaysOpen)
	}
	clauses := splitClauses(sanitized)
	for _, cl := range clauses {
		t := strings.TrimSpace(cl)
		if t == "" || isQuestionClause(t) {
			continue
		}
		ft := fold(t)
		if chatConditionRe.MatchString(ft) || hasConditionalJak(ft) {
			return "", "", errors.New("--chat: the user's message contains a condition" + chatStaysOpen)
		}
	}

	ans := todo.Clean(in.AnswerArg)
	if ans == "" {
		return "", "", errors.New("--chat: empty answer" + chatStaysOpen)
	}
	if _, err := strconv.Atoi(ans); err == nil {
		return "", "", errors.New("--chat: name the chosen option's label or the user's custom words, not an option number" + chatStaysOpen)
	}

	// Global multi-option ambiguity check across the entire message.
	allMatchedIdx, allMatchedPhrases := matchOptions(foldedFull, in.Options)
	if len(allMatchedIdx) > 1 {
		var labels []string
		for _, idx := range allMatchedIdx {
			labels = append(labels, fmt.Sprintf("%q", todo.Split(in.Options[idx]).Label))
		}
		return "", "", fmt.Errorf("--chat: the user's message matches more than one option (%s)%s", strings.Join(labels, ", "), chatStaysOpen)
	}

	// Require card reference, project disambiguation (on collision), and answer in ONE directive clause starting with
	// the card reference.
	var cardClauses []string
	for _, cl := range clauses {
		if ContainsCardID(cl, in.CardID) {
			cardClauses = append(cardClauses, cl)
		}
	}
	if len(cardClauses) == 0 {
		return "", "", fmt.Errorf("--chat: the user's message does not contain open card number #%d%s", in.CardID, chatStaysOpen)
	}

	var dirClause, dirBody string
	var firstErr error
	for _, cl := range cardClauses {
		if hasCompetingCardRef(cl, in.CardID, in.OtherOpenIDs) {
			if firstErr == nil {
				firstErr = fmt.Errorf("--chat: directive references multiple cards alongside #%d%s", in.CardID, chatStaysOpen)
			}
			continue
		}
		if err := checkBossCollisionInDirective(cl, in.TargetBoss, in.CardID, in.Colliders, in.AllBosses); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		body, hasLead := stripCardDirectivePrefix(strings.TrimSpace(cl), in.TargetBoss, in.CardID)
		if !hasLead || body == "" {
			if firstErr == nil {
				firstErr = fmt.Errorf("--chat: directive for #%d must start with the card reference and its answer%s", in.CardID, chatStaysOpen)
			}
			continue
		}
		dirClause, dirBody = cl, body
		break
	}
	if dirClause == "" {
		return "", "", firstErr
	}

	trimmedDir := strings.TrimSpace(dirClause)
	if isQuestionClause(trimmedDir) {
		return "", "", errors.New("--chat: the user's message asks a question instead of answering the card" + chatStaysOpen)
	}
	if interrogativeRe.MatchString(fold(dirBody)) || interrogativeRe.MatchString(fold(trimmedDir)) {
		return "", "", errors.New("--chat: the user's message asks a question instead of answering the card" + chatStaysOpen)
	}

	foldedDir := fold(dirClause)
	foldedBody := fold(strings.TrimRight(dirBody, ".!"))
	if !holds(foldedDir, foldedQuoted) {
		return "", "", fmt.Errorf("--chat: quoted words %q are not in the directive for card #%d%s", in.Quoted, in.CardID, chatStaysOpen)
	}

	dirMatchedIdx, dirMatchedPhrases := matchOptions(foldedBody, in.Options)
	if len(dirMatchedIdx) > 1 {
		var labels []string
		for _, idx := range dirMatchedIdx {
			labels = append(labels, fmt.Sprintf("%q", todo.Split(in.Options[idx]).Label))
		}
		return "", "", fmt.Errorf("--chat: the directive for #%d matches more than one option (%s)%s", in.CardID, strings.Join(labels, ", "), chatStaysOpen)
	}

	optIdx := findOptionIndex(in.Options, ans)
	var matchSpan string
	isOption := optIdx >= 0
	if isOption {
		wantLabel := todo.Split(in.Options[optIdx]).Label
		if len(dirMatchedIdx) == 0 {
			return "", "", fmt.Errorf("--chat: the directive for #%d does not unambiguously name option %q%s", in.CardID, wantLabel, chatStaysOpen)
		}
		if dirMatchedIdx[0] != optIdx {
			gotLabel := todo.Split(in.Options[dirMatchedIdx[0]]).Label
			return "", "", fmt.Errorf("--chat: the directive for #%d matches option %q, not %q%s", in.CardID, gotLabel, wantLabel, chatStaysOpen)
		}
		matchSpan = dirMatchedPhrases[0]
		if err := checkWithdrawalsAndNegation(sanitized, clauses, dirClause, matchSpan, true); err != nil {
			return "", "", err
		}
		// Require the option to stand as an unambiguous selection (not a prefix of commentary like
		// "#5 Merge is a bad idea"), and derive verifiedQuote strictly from that matched selection span
		// rather than trusting caller-selected text in --chat.
		afterLead := strings.TrimSpace(strings.TrimRight(optionSelectLeadRe.ReplaceAllString(strings.TrimSpace(dirBody), ""), ".!"))
		matchedSpan, rawTail, ok := splitMatchedPrefix(afterLead, matchSpan)
		if !ok {
			return "", "", fmt.Errorf("--chat: option %q is mentioned in context, not selected as the answer to #%d%s", wantLabel, in.CardID, chatStaysOpen)
		}
		cleanTail := strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(rawTail), ",:"))
		foldedTail := fold(cleanTail)
		derivedQuote := todo.Clean(matchedSpan)
		if foldedTail != "" {
			switch {
			case optionPoliteTailRe.MatchString(foldedTail):
				// Pure politeness/immediacy suffix: keep derivedQuote strictly to the option span.
			case in.CardType == "people":
				sendVerb, ok := matchPeopleSendTail(cleanTail, todo.Split(in.Options[optIdx]).Detail)
				if !ok {
					return "", "", fmt.Errorf("--chat: option %q is followed by %q, not an unambiguous selection or imperative send for #%d%s", wantLabel, cleanTail, in.CardID, chatStaysOpen)
				}
				derivedQuote = todo.Clean(matchedSpan) + ", " + sendVerb
			default:
				return "", "", fmt.Errorf("--chat: option %q is followed by extra text %q, not an unambiguous selection for #%d%s", wantLabel, cleanTail, in.CardID, chatStaysOpen)
			}
		}
		if !holds(foldedQuoted, matchSpan) && !holds(matchSpan, foldedQuoted) {
			return "", "", fmt.Errorf("--chat: quoted words %q do not match option %q%s", in.Quoted, wantLabel, chatStaysOpen)
		}
		resolved, err = todo.Pick(in.Options, ans)
		if err != nil {
			return "", "", err
		}
		verifiedQuote = derivedQuote
	} else {
		fa := fold(ans)
		if !hasLetter(fa) {
			return "", "", errors.New("--chat: custom answer must contain words, not only numbers or punctuation" + chatStaysOpen)
		}
		if genericAcks[fa] {
			return "", "", fmt.Errorf("--chat: %q is too generic to close card #%d without matching one of its options%s", ans, in.CardID, chatStaysOpen)
		}
		if pleasantryPrefixRe.MatchString(fa) {
			return "", "", fmt.Errorf("--chat: %q is not an answer directive for card #%d%s", ans, in.CardID, chatStaysOpen)
		}
		if foldedBody == "" || fa != foldedBody {
			return "", "", fmt.Errorf("--chat: custom answer %q must match the complete answer in the directive for #%d (%q)%s", ans, in.CardID, strings.TrimSpace(dirBody), chatStaysOpen)
		}
		if len(allMatchedIdx) == 1 && !holds(fa, allMatchedPhrases[0]) {
			return "", "", fmt.Errorf("--chat: the user named option %q, not custom answer %q%s", todo.Split(in.Options[allMatchedIdx[0]]).Label, ans, chatStaysOpen)
		}
		// Require affirmative directive intent: either starts with a directive verb/opener or explicitly modifies a
		// matched option via a modifier connector (rejecting evaluative statements like "#5 Merge is a bad idea").
		hasOptionModifier := false
		if len(dirMatchedIdx) == 1 {
			if _, tail, ok := splitMatchedPrefix(strings.TrimRight(strings.TrimSpace(dirBody), ".!"), dirMatchedPhrases[0]); ok {
				trimmedTail := strings.TrimSpace(tail)
				if strings.HasPrefix(trimmedTail, ",") || strings.HasPrefix(trimmedTail, ":") {
					modRest := strings.TrimSpace(strings.TrimLeft(trimmedTail, ",:"))
					hasOptionModifier = customDirectiveRe.MatchString(fold(modRest)) || optionModifierPrefixRe.MatchString(fold(modRest))
				} else {
					hasOptionModifier = optionModifierPrefixRe.MatchString(fold(trimmedTail))
				}
			}
		}
		if !customDirectiveRe.MatchString(fa) && !hasOptionModifier {
			return "", "", fmt.Errorf("--chat: custom answer %q lacks explicit answer/directive intent for card #%d%s", ans, in.CardID, chatStaysOpen)
		}
		if !holds(foldedQuoted, fa) {
			return "", "", fmt.Errorf("--chat: custom answer %q must be carried in full by --chat %q%s", ans, in.Quoted, chatStaysOpen)
		}
		resolved = ans
		matchSpan = fa
		verifiedQuote = todo.Clean(strings.TrimRight(strings.TrimSpace(dirBody), ".!"))
	}

	// On a people card, explicit imperative send authorization MUST appear in imperative position inside the derived
	// verified span itself (rejecting non-imperative options like "We send weekly" and third-party/modal mentions).
	if in.CardType == "people" {
		if !hasImperativeSend(verifiedQuote) || thirdPartySendRe.MatchString(fold(verifiedQuote)) || thirdPartySendRe.MatchString(foldedBody) {
			return "", "", fmt.Errorf("--chat: card #%d sends to people and requires explicit imperative \"send\" or \"wyślij\" in the verified answer%s", in.CardID, chatStaysOpen)
		}
	}

	if err := checkWithdrawalsAndNegation(sanitized, clauses, dirClause, matchSpan, isOption); err != nil {
		return "", "", err
	}
	return resolved, verifiedQuote, nil
}

// splitMatchedPrefix matches foldedPhrase as a whole-word prefix at the start of raw, returning the exact original
// slice from raw and the remaining tail.
func splitMatchedPrefix(raw, foldedPhrase string) (matched, tail string, ok bool) {
	s := strings.TrimLeft(raw, " \t\n\r\"'„”“")
	fields := strings.Fields(foldedPhrase)
	if len(fields) == 0 {
		return "", "", false
	}
	parts := make([]string, len(fields))
	for i, f := range fields {
		parts[i] = regexp.QuoteMeta(f)
	}
	re := regexp.MustCompile(`(?i)^` + strings.Join(parts, `\s+`))
	loc := re.FindStringIndex(s)
	if loc == nil {
		return "", "", false
	}
	end := loc[1]
	if end < len(s) {
		r, _ := utf8.DecodeRuneInString(s[end:])
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return "", "", false
		}
	}
	return s[:end], s[end:], true
}

// matchPeopleSendTail verifies an imperative send suffix on a people card (e.g. "wyślij", "send it", or "wyślij na
// skrzynkę ORLEN" matching the option's own Detail) and returns only the imperative send verb for verifiedQuote.
func matchPeopleSendTail(cleanTail, optionDetail string) (sendVerb string, ok bool) {
	leadLoc := imperativeLeadRe.FindStringIndex(cleanTail)
	rest := cleanTail
	if leadLoc != nil {
		rest = cleanTail[leadLoc[1]:]
	}
	m := imperativeSendVerbRe.FindStringSubmatchIndex(rest)
	if m == nil {
		return "", false
	}
	verb := rest[m[2]:m[3]]
	afterVerb := strings.TrimSpace(strings.TrimLeft(rest[m[3]:], ",:"))
	if afterVerb == "" || peopleSendSimpleRestRe.MatchString(afterVerb) {
		return verb, true
	}
	// Allow the tail to match the option's own Detail (or a prefix of it, optionally followed by polite words),
	// never arbitrary trailing commentary.
	fd := fold(optionDetail)
	if fd != "" {
		fRest := fold(rest)
		if fRest == fd || startsWithWholePhrase(fd, fRest) {
			return verb, true
		}
		if _, afterDetail, matched := splitMatchedPrefix(rest, fd); matched {
			cleanAfter := strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(afterDetail), ",:"))
			if cleanAfter == "" || optionPoliteTailRe.MatchString(fold(cleanAfter)) {
				return verb, true
			}
		}
	}
	return "", false
}

// hasImperativeSend reports whether span contains an explicit imperative "send" / "wyślij" at the start of span or
// any comma/colon/semicolon sub-phrase (rejecting subject-preceded forms like "We send weekly" or "Bob will send").
func hasImperativeSend(span string) bool {
	for _, sub := range strings.FieldsFunc(span, func(r rune) bool { return r == ',' || r == ';' || r == ':' }) {
		s := strings.TrimSpace(sub)
		if s == "" {
			continue
		}
		if leadLoc := imperativeLeadRe.FindStringIndex(s); leadLoc != nil {
			s = s[leadLoc[1]:]
		}
		if imperativeSendVerbRe.MatchString(s) {
			return true
		}
	}
	return false
}

func startsWithWholePhrase(folded, phrase string) bool {
	if !strings.HasPrefix(folded, phrase) {
		return false
	}
	if len(folded) == len(phrase) {
		return true
	}
	r, _ := utf8.DecodeRuneInString(folded[len(phrase):])
	return !unicode.IsLetter(r) && !unicode.IsDigit(r)
}

func bossAliases(boss string) []string {
	b := strings.ToLower(strings.TrimSpace(boss))
	if b == "" {
		return nil
	}
	out := []string{b}
	if p := strings.TrimPrefix(b, "boss-"); p != b && p != "" {
		out = append(out, p)
	}
	return out
}

// namesBossBoundToID reports whether boss (or its project alias) is bound directly to card number id in clause
// (e.g., "vitay #5", "boss-vitay 5", "vitay#5", "#5 vitay", "#5 (vitay)"), never matching a casual mention elsewhere.
func namesBossBoundToID(clause, boss string, id int) bool {
	num := strconv.Itoa(id)
	low := strings.ToLower(clause)
	for _, a := range bossAliases(boss) {
		qa := regexp.QuoteMeta(a)
		qn := regexp.QuoteMeta(num)
		before := regexp.MustCompile(`(^|[^\pL\pN])` + qa + `(\s*#|\s+)` + qn + `([^\pL\pN]|$)`)
		after := regexp.MustCompile(`(^|[^\pL\pN])#?` + qn + `(\s*\(\s*|\s+)` + qa + `([^\pL\pN]|$)`)
		if before.MatchString(low) || after.MatchString(low) {
			return true
		}
	}
	return false
}

func checkBossCollisionInDirective(clause, targetBoss string, id int, colliders, allBosses []string) error {
	if len(colliders) > 0 {
		project := strings.TrimPrefix(targetBoss, "boss-")
		if !namesBossBoundToID(clause, targetBoss, id) {
			return fmt.Errorf("--chat: card #%d collides across lists: name project %q right beside #%d%s", id, project, id, chatStaysOpen)
		}
		for _, cb := range colliders {
			if cb == "" {
				continue
			}
			if namesBossBoundToID(clause, cb, id) {
				return fmt.Errorf("--chat: card #%d is ambiguous between %s and %s%s", id, targetBoss, cb, chatStaysOpen)
			}
		}
		return nil
	}
	for _, other := range allBosses {
		if other == "" || other == targetBoss {
			continue
		}
		if namesBossBoundToID(clause, other, id) && !namesBossBoundToID(clause, targetBoss, id) {
			return fmt.Errorf("--chat: the user's message names %s #%d, not %s #%d%s", other, id, targetBoss, id, chatStaysOpen)
		}
	}
	return nil
}

// stripCardDirectivePrefix strips a leading card/project reference from a directive clause (e.g. "manager #2 foo" -> "foo",
// "#195 (vitay): foo" -> "foo", "195 foo" -> "foo", "dla 905 foo" -> "foo"), reporting whether the clause actually began
// with a card reference.
func stripCardDirectivePrefix(clause, targetBoss string, id int) (string, bool) {
	s := strings.TrimSpace(clause)
	num := regexp.QuoteMeta(strconv.Itoa(id))
	aliases := bossAliases(targetBoss)
	var aliasPart string
	if len(aliases) > 0 {
		quoted := make([]string, len(aliases))
		for i, a := range aliases {
			quoted[i] = regexp.QuoteMeta(a)
		}
		aliasPart = strings.Join(quoted, "|")
	}
	var pattern string
	if aliasPart != "" {
		pattern = `(?i)^(?:(?:dla|na|karta|karty|pytanie|nr|item|card|for|re)\s+)*(?:(?:` + aliasPart + `)\s*)?#?` + num + `(?:\s*(?:\(\s*(?:` + aliasPart + `)\s*\)|(?:` + aliasPart + `)))?(?:\s*[:.,–—-]\s*|\s+)`
	} else {
		pattern = `(?i)^(?:(?:dla|na|karta|karty|pytanie|nr|item|card|for|re)\s+)*#?` + num + `(?:\s*[:.,–—-]\s*|\s+)`
	}
	re := regexp.MustCompile(pattern)
	loc := re.FindStringIndex(s)
	if loc == nil {
		return "", false
	}
	return strings.TrimSpace(s[loc[1]:]), true
}

func findOptionIndex(options []string, arg string) int {
	want := todo.Split(arg)
	for i, o := range options {
		c := todo.Split(o)
		if strings.EqualFold(c.Label, want.Label) && (want.Detail == "" || strings.EqualFold(c.Detail, want.Detail)) {
			return i
		}
	}
	return -1
}

// matchOptions finds which options of a card appear as whole words in folded, handling colon prefixes (e.g. "Opcja A: ...")
// and subsumption when one option label is a proper substring of another (e.g. "Merge" vs "Merge and deploy").
func matchOptions(folded string, options []string) ([]int, []string) {
	prefixCount := map[string]int{}
	prefixes := make([]string, len(options))
	for i, o := range options {
		lbl := todo.Split(o).Label
		if pre, _, ok := strings.Cut(lbl, ":"); ok {
			fp := fold(pre)
			if utf8.RuneCountInString(fp) >= 2 && hasLetter(fp) {
				prefixes[i] = fp
				prefixCount[fp]++
			}
		}
	}

	type hit struct {
		idx    int
		phrase string
	}
	var hits []hit
	for i, o := range options {
		lbl := fold(todo.Split(o).Label)
		if lbl != "" && holds(folded, lbl) {
			hits = append(hits, hit{i, lbl})
			continue
		}
		if pre := prefixes[i]; pre != "" && prefixCount[pre] == 1 && holds(folded, pre) {
			hits = append(hits, hit{i, pre})
		}
	}
	if len(hits) <= 1 {
		if len(hits) == 0 {
			return nil, nil
		}
		return []int{hits[0].idx}, []string{hits[0].phrase}
	}
	var keptIdx []int
	var keptPhrases []string
	for i, h := range hits {
		subsumed := false
		for j, other := range hits {
			if i == j || len(other.phrase) <= len(h.phrase) || !strings.Contains(other.phrase, h.phrase) {
				continue
			}
			withoutLonger := strings.ReplaceAll(folded, other.phrase, "\x00")
			if !holds(withoutLonger, h.phrase) {
				subsumed = true
				break
			}
		}
		if !subsumed {
			keptIdx = append(keptIdx, h.idx)
			keptPhrases = append(keptPhrases, h.phrase)
		}
	}
	return keptIdx, keptPhrases
}

func hasLetter(s string) bool {
	for _, r := range s {
		if unicode.IsLetter(r) {
			return true
		}
	}
	return false
}

// isQuestionClause reports whether trimmed ends with interrogative punctuation (including "?", "?!", "!?").
func isQuestionClause(trimmed string) bool {
	s := strings.TrimRight(trimmed, " \t\r\n\"'”’»)]}")
	if s == "" {
		return false
	}
	i := len(s)
	for i > 0 && (s[i-1] == '?' || s[i-1] == '!') {
		i--
	}
	return strings.ContainsRune(s[i:], '?')
}

// checkWithdrawalsAndNegation enforces withdrawals, prohibitions, and direct negation across ALL clauses in O(n) linear
// time. Only a single occurrence of an allowlisted canonical non-action option label (e.g. "Wait" on a Merge/Wait card)
// is masked inside dirClause; multi-word labels and all other clauses are ALWAYS checked unmasked.
func checkWithdrawalsAndNegation(sanitized string, clauses []string, dirClause, matchSpan string, isOption bool) error {
	checkText := sanitized
	if isOption && safeOptionWords[matchSpan] {
		maskedDir := maskOnce(dirClause, matchSpan)
		checkText = strings.Replace(sanitized, dirClause, maskedDir, 1)
	}
	foldedCheck := fold(checkText)
	if chatWithdrawRe.MatchString(foldedCheck) {
		return errors.New("--chat: the user's message contains a withdrawal or hold" + chatStaysOpen)
	}
	if chatProhibitRe.MatchString(foldedCheck) {
		return errors.New("--chat: the user's message contains a prohibition" + chatStaysOpen)
	}
	// Check direct negation on EVERY clause containing matchSpan (including follow-ups like "#5 Merge. Not Merge.").
	for _, cl := range clauses {
		if hasDirectNegation(fold(cl), matchSpan) {
			return errors.New("--chat: the user's message negates the option" + chatStaysOpen)
		}
	}
	return nil
}

func maskOnce(text, foldedPhrase string) string {
	fields := strings.Fields(foldedPhrase)
	if len(fields) == 0 {
		return text
	}
	parts := make([]string, len(fields))
	for i, f := range fields {
		parts[i] = regexp.QuoteMeta(f)
	}
	re := regexp.MustCompile(`(?i)(^|[^\pL\pN])` + strings.Join(parts, `\s+`) + `([^\pL\pN]|$)`)
	loc := re.FindStringSubmatchIndex(text)
	if loc == nil {
		return text
	}
	start := loc[0]
	if loc[3] > loc[2] {
		start = loc[3]
	}
	end := loc[1]
	if loc[5] > loc[4] {
		end = loc[4]
	}
	return text[:start] + "__OPT__" + text[end:]
}

// hasDirectNegation checks each occurrence of matchSpan in foldedClause with an O(1) bounded prefix slice so repeated
// phrases never trigger quadratic prefix rescanning.
func hasDirectNegation(foldedClause, matchSpan string) bool {
	if strings.HasPrefix(matchSpan, "nie ") || strings.HasPrefix(matchSpan, "not ") || strings.HasPrefix(matchSpan, "no ") {
		return false
	}
	re := regexp.MustCompile(`(^|[^\pL\pN])` + regexp.QuoteMeta(matchSpan) + `([^\pL\pN]|$)`)
	for _, loc := range re.FindAllStringSubmatchIndex(foldedClause, -1) {
		wordStart := loc[0]
		if loc[3] > loc[2] {
			wordStart = loc[3]
		}
		lo := max(0, wordStart-24)
		for lo > 0 && !utf8.RuneStart(foldedClause[lo]) {
			lo--
		}
		if chatNegPrefixRe.MatchString(foldedClause[lo:wordStart]) {
			return true
		}
	}
	return false
}

var nonCondJakFollowing = []string{
	" najbardziej", " w ", " wyżej", " wyzej", " powyżej", " powyzej",
	" poprzednio", " wcześniej", " wczesniej", " dotychczas", " było", " bylo", " jest",
}

// hasConditionalJak runs in strictly O(n) linear time by finding the last conditional verb position once.
func hasConditionalJak(foldedClause string) bool {
	locs := chatJakRe.FindAllStringSubmatchIndex(foldedClause, -1)
	if len(locs) == 0 {
		return false
	}
	lastCondVerbStart := -1
	if vlocs := chatJakCondVerbRe.FindAllStringIndex(foldedClause, -1); len(vlocs) > 0 {
		lastCondVerbStart = vlocs[len(vlocs)-1][0]
	}
	for _, loc := range locs {
		jakStart := loc[0]
		if loc[3] > loc[2] {
			jakStart = loc[3]
		}
		jakEnd := loc[1]
		if loc[5] > loc[4] {
			jakEnd = loc[4]
		}
		if lastCondVerbStart >= jakEnd {
			return true
		}
		before := foldedClause[:jakStart]
		if strings.HasSuffix(before, "tak ") {
			continue
		}
		after := foldedClause[jakEnd:]
		nonCond := false
		for _, suf := range nonCondJakFollowing {
			if strings.HasPrefix(after, suf) {
				nonCond = true
				break
			}
		}
		if !nonCond {
			return true
		}
	}
	return false
}

var knownAbbrev = map[string]bool{
	"dr": true, "mr": true, "mrs": true, "ms": true, "prof": true,
	"inc": true, "ltd": true, "jr": true, "sr": true, "st": true,
	"vs": true, "etc": true, "eg": true, "ie": true, "no": true,
	"np": true, "tzn": true, "itp": true, "itd": true, "nr": true,
	"ok": true, "ul": true, "al": true, "pl": true, "r": true, "w": true,
}

// splitClauses splits s into sentences/clauses in strictly O(n) linear time without splitting on known abbreviations
// (such as "Dr.", "Inc.", "np."), decimals, or URLs.
func splitClauses(s string) []string {
	var out []string
	start := 0
	n := len(s)
	for i := 0; i < n; {
		r, w := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == '\x00' || r == '\n' || r == ';':
			if seg := strings.TrimSpace(s[start:i]); seg != "" {
				out = append(out, seg)
			}
			i += w
			start = i
		case (r == '-' || r == '—' || r == '–') && i > start && i+w < n && s[i-1] == ' ' && s[i+w] == ' ':
			if seg := strings.TrimSpace(s[start:i]); seg != "" {
				out = append(out, seg)
			}
			i += w
			start = i
		case r == '?' || r == '!':
			end := i + w
			for end < n && (s[end] == '?' || s[end] == '!') {
				end++
			}
			if seg := strings.TrimSpace(s[start:end]); seg != "" {
				out = append(out, seg)
			}
			i = end
			start = i
		case r == '.':
			end := i + w
			atBoundary := end == n || unicode.IsSpace(nextRune(s[end:]))
			if atBoundary && !isAbbrevAt(s, start, i) && !isListNumDot(s, start, i) {
				if seg := strings.TrimSpace(s[start:end]); seg != "" {
					out = append(out, seg)
				}
				i = end
				start = i
			} else {
				i += w
			}
		default:
			i += w
		}
	}
	if seg := strings.TrimSpace(s[start:]); seg != "" {
		out = append(out, seg)
	}
	return out
}

func nextRune(s string) rune {
	r, _ := utf8.DecodeRuneInString(s)
	return r
}

func isAbbrevAt(s string, segStart, dotPos int) bool {
	j := dotPos
	for j > segStart {
		r, w := utf8.DecodeLastRuneInString(s[segStart:j])
		if !unicode.IsLetter(r) {
			break
		}
		j -= w
	}
	word := strings.ToLower(s[j:dotPos])
	return knownAbbrev[word]
}

// isListNumDot reports whether dotPos is a leading card/list number like "195. Wpisać..." at the start of a clause.
func isListNumDot(s string, segStart, dotPos int) bool {
	prefix := strings.TrimSpace(s[segStart:dotPos])
	if prefix == "" {
		return false
	}
	prefix = strings.TrimPrefix(prefix, "#")
	for _, r := range prefix {
		if !unicode.IsDigit(r) {
			return false
		}
	}
	return true
}
