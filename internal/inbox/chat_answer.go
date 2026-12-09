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
	// Strip Markdown blockquote lines (> ...).
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		if strings.HasPrefix(strings.TrimLeft(l, " \t"), ">") {
			lines[i] = "\x00"
		}
	}
	s = strings.Join(lines, "\n")
	return stripAttributedQuotes(s)
}

var attributionVerb = regexp.MustCompile(`(?i)(?:^|[^\pL])(?:said|wrote|asked|replied|told|writes|asks|says|napisał|napisała|napisal|napisala|powiedział|powiedziała|powiedzial|powiedziala|pisze|pyta|odpisał|odpisała|odpisal|odpisala|twierdzi)\s*:\s*$`)

// stripAttributedQuotes replaces quoted speech immediately following an attribution ("Napisała: „…”", `She said: "…"`)
// with NUL in a single linear pass.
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
			// Only look back at most 40 bytes on the current line for an attribution verb + colon.
			lo := max(0, i-40)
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

func segContainsCardID(seg, num string) bool {
	for off := 0; off < len(seg); {
		idx := strings.Index(seg[off:], num)
		if idx < 0 {
			return false
		}
		start := off + idx
		end := start + len(num)
		off = end
		if validCardIDAt(seg, start, end) {
			return true
		}
	}
	return false
}

func validCardIDAt(seg string, start, end int) bool {
	// Reject if inside a URL token.
	isASCIISpace := func(b byte) bool { return b == ' ' || b == '\t' || b == '\n' || b == '\r' }
	tokStart := start
	for tokStart > 0 && !isASCIISpace(seg[tokStart-1]) {
		tokStart--
	}
	tokEnd := end
	for tokEnd < len(seg) && !isASCIISpace(seg[tokEnd]) {
		tokEnd++
	}
	if strings.Contains(seg[tokStart:tokEnd], "://") {
		return false
	}

	// Left boundary check.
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

	// Reject PR #N / MR #N / issue #N / pull #N / v N immediately preceding the token.
	checkBefore := start
	if hashPos >= 0 {
		checkBefore = hashPos
	}
	if w := prevWord(seg[:checkBefore]); nonCardPrefix[strings.ToLower(w)] {
		return false
	}

	// Right boundary check.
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
	for start > 0 {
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
	for end < len(s) {
		r, w := utf8.DecodeRuneInString(s[end:])
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			break
		}
		end += w
	}
	return s[:end]
}

// ChatVerifyInput carries the open card metadata and collision context for VerifyChatAnswer.
type ChatVerifyInput struct {
	RawText    string   // raw message text (sanitized internally)
	TargetBoss string   // target boss session name (e.g. "boss-vitay" or "manager")
	CardID     int      // open card number
	Options    []string // open card options
	CardType   string   // todo.Item.Type ("", "people", "money", "access_secrets", "irreversible", "permission", ...)
	AnswerArg  string   // <option|text> argument from dev todo answer
	Quoted     string   // --chat quoted words from the user's message
	Colliders  []string // other boss names that also have open item CardID (or "" for an unread list)
	AllBosses  []string // all known boss names for explicit wrong-boss detection
}

var (
	excludedCardTypes = map[string]bool{
		"money":          true,
		"access_secrets": true,
		"irreversible":   true,
		"permission":     true,
	}
	explicitSendRe = regexp.MustCompile(`(?i)(^|[^\pL])(send|wyślij|wyslij|wyślijcie|wyslijcie)([^\pL]|$)`)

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

	consentChallengeRe = regexp.MustCompile(`(?i)(^|[^\pL])(when did i approve|did i approve|gdzie ja na to pozwoliłem|gdzie ja na to pozwolilem|kiedy ja na to pozwoliłem|kiedy ja na to pozwolilem|czy ja na to pozwoliłem|czy ja na to pozwolilem)([^\pL]|$)`)
	chatWithdrawRe     = regexp.MustCompile(`(?i)(^|[^\pL])(scratch that|never mind|nevermind|jednak nie|anuluj|cofnij|wstrzymaj|drop it|cancel|nie rób|nie rob|nie wysyłaj|nie wysylaj|nie przekazuj|nie teraz|poczekaj|czekaj|wait|hold)([^\pL]|$)`)
	chatProhibitRe     = regexp.MustCompile(`(?i)(^|[^\pL])(don't|don’t|do not|nie wolno|nigdy|never|must not|mustn't|should not|shouldn't|nie zamykaj|nie akceptuj|nie wybieraj|nie merguj|nie wydawaj|nie odpowiadaj)([^\pL]|$)`)
	chatConditionRe    = regexp.MustCompile(`(?i)(^|[^\pL])(if|unless|provided that|in that event|in that case|only if|when|once|jeśli|jesli|jeżeli|jezeli|gdy|o ile|pod warunkiem|dopiero jak|dopiero gdy|chyba że|chyba ze)([^\pL]|$)`)
	chatJakRe          = regexp.MustCompile(`(?i)(^|[^\pL])jak([^\pL]|$)`)
	chatJakCondVerbRe  = regexp.MustCompile(`(?i)(^|[^\pL])(przejdzie|skończy|skonczy|będzie|bedzie|potwierdzi|zakończy|zakonczy|dostaniemy|wróci|wroci|sprawdzi|zatwierdzi)([^\pL]|$)`)
	chatNegPrefixRe    = regexp.MustCompile(`(?i)(?:^|[^\pL])(nie|not|no|bez|without)\s+$`)
	interrogativeRe    = regexp.MustCompile(`(?i)^(?:czy|cy|is it ok|is it okay|should|could|would|can i|can we|co robimy|which|którą|ktora|który|ktory|what if|do you think)(?:[^\pL]|$)`)
	leadingCardRefRe   = regexp.MustCompile(`(?i)^(?:(?:dla|na|karta|karty|pytanie|nr|item|card)\s+)*(?:[a-z0-9_-]+\s*)?#?\d+(?:\s*[:.,–—-]\s*|\s+)`)
)

// VerifyChatAnswer checks every #736 content guard on a provenance-verified message and returns the resolved answer
// (canonical option label or verbatim custom user text).
func VerifyChatAnswer(in ChatVerifyInput) (string, error) {
	if excludedCardTypes[in.CardType] {
		return "", fmt.Errorf("--chat: card #%d (%s) cannot be closed from chat%s", in.CardID, in.CardType, chatStaysOpen)
	}
	sanitized := sanitizeChatText(in.RawText)
	if strings.Trim(sanitized, "\x00 \t\n") == "" {
		return "", errors.New("--chat: the user's latest message is pasted or quoted text, not typed" + chatStaysOpen)
	}
	if in.CardType == "people" && !explicitSendRe.MatchString(fold(sanitized)) {
		return "", fmt.Errorf("--chat: card #%d sends to people and requires explicit \"send\" or \"wyślij\" in the user's message%s", in.CardID, chatStaysOpen)
	}
	if !holds(fold(sanitized), fold(in.Quoted)) {
		return "", fmt.Errorf("--chat: %q is not in the user's latest message%s", in.Quoted, chatStaysOpen)
	}
	if !ContainsCardID(sanitized, in.CardID) {
		return "", fmt.Errorf("--chat: the user's message does not contain open card number #%d%s", in.CardID, chatStaysOpen)
	}
	if err := checkBossCollision(sanitized, in.TargetBoss, in.CardID, in.Colliders, in.AllBosses); err != nil {
		return "", err
	}

	ans := todo.Clean(in.AnswerArg)
	if ans == "" {
		return "", errors.New("--chat: empty answer" + chatStaysOpen)
	}
	if _, err := strconv.Atoi(ans); err == nil {
		return "", errors.New("--chat: name the chosen option's label or the user's custom words, not an option number" + chatStaysOpen)
	}

	folded := fold(sanitized)
	foldedQuoted := fold(in.Quoted)

	// Match all card options against the sanitized message.
	matchedIdx, matchedPhrases := matchOptions(folded, in.Options)
	if len(matchedIdx) > 1 {
		var labels []string
		for _, idx := range matchedIdx {
			labels = append(labels, fmt.Sprintf("%q", todo.Split(in.Options[idx]).Label))
		}
		return "", fmt.Errorf("--chat: the user's message matches more than one option (%s)%s", strings.Join(labels, ", "), chatStaysOpen)
	}

	// Determine whether AnswerArg selects one of the card's options or is a custom user answer.
	optIdx := findOptionIndex(in.Options, ans)
	var resolved, matchSpan string
	isOption := optIdx >= 0
	if isOption {
		wantLabel := todo.Split(in.Options[optIdx]).Label
		if len(matchedIdx) == 0 {
			return "", fmt.Errorf("--chat: the user's message does not unambiguously name option %q%s", wantLabel, chatStaysOpen)
		}
		if matchedIdx[0] != optIdx {
			gotLabel := todo.Split(in.Options[matchedIdx[0]]).Label
			return "", fmt.Errorf("--chat: the user's message matches option %q, not %q%s", gotLabel, wantLabel, chatStaysOpen)
		}
		matchSpan = matchedPhrases[0]
		if !holds(foldedQuoted, matchSpan) && !holds(matchSpan, foldedQuoted) {
			return "", fmt.Errorf("--chat: quoted words %q do not match option %q%s", in.Quoted, wantLabel, chatStaysOpen)
		}
		var err error
		resolved, err = todo.Pick(in.Options, ans)
		if err != nil {
			return "", err
		}
	} else {
		fa := fold(ans)
		if !hasLetter(fa) {
			return "", errors.New("--chat: custom answer must contain words, not only numbers or punctuation" + chatStaysOpen)
		}
		if genericAcks[fa] {
			return "", fmt.Errorf("--chat: %q is too generic to close card #%d without matching one of its options%s", ans, in.CardID, chatStaysOpen)
		}
		if !holds(folded, fa) {
			return "", fmt.Errorf("--chat: custom answer %q does not appear verbatim in the user's message%s", ans, chatStaysOpen)
		}
		if !holds(foldedQuoted, fa) && !holds(fa, foldedQuoted) {
			return "", fmt.Errorf("--chat: custom answer %q does not match quoted words %q%s", ans, in.Quoted, chatStaysOpen)
		}
		resolved = ans
		matchSpan = fa
	}

	if err := checkChatSafety(sanitized, matchSpan, isOption); err != nil {
		return "", err
	}
	return resolved, nil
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

func namesBoss(folded, boss string) bool {
	for _, a := range bossAliases(boss) {
		if holds(folded, a) {
			return true
		}
	}
	return false
}

func namesBossAtID(sanitized, boss string, id int) bool {
	num := strconv.Itoa(id)
	low := strings.ToLower(sanitized)
	for _, a := range bossAliases(boss) {
		re := regexp.MustCompile(`(^|[^\pL\pN])` + regexp.QuoteMeta(a) + `(\s*#|\s+)` + regexp.QuoteMeta(num) + `([^\pL\pN]|$)`)
		if re.MatchString(low) {
			return true
		}
	}
	return false
}

func checkBossCollision(sanitized, targetBoss string, id int, colliders, allBosses []string) error {
	folded := fold(sanitized)
	if len(colliders) > 0 {
		project := strings.TrimPrefix(targetBoss, "boss-")
		if !namesBoss(folded, targetBoss) {
			return fmt.Errorf("--chat: card #%d collides across lists: name project %q in the message%s", id, project, chatStaysOpen)
		}
		for _, cb := range colliders {
			if cb == "" {
				// Unread list: targetBoss is named, so proceed unless another known collider is also named.
				continue
			}
			if namesBoss(folded, cb) {
				if !namesBossAtID(sanitized, targetBoss, id) || namesBossAtID(sanitized, cb, id) {
					return fmt.Errorf("--chat: card #%d is ambiguous between %s and %s%s", id, targetBoss, cb, chatStaysOpen)
				}
			}
		}
		return nil
	}
	for _, other := range allBosses {
		if other == "" || other == targetBoss {
			continue
		}
		if namesBossAtID(sanitized, other, id) && !namesBossAtID(sanitized, targetBoss, id) {
			return fmt.Errorf("--chat: the user's message names %s #%d, not %s #%d%s", other, id, targetBoss, id, chatStaysOpen)
		}
	}
	return nil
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
	// Count colon prefixes so only unique ones qualify as shorthand matches.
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
	// Drop hits whose phrase ONLY occurs inside a longer matched option phrase.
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

// checkChatSafety enforces the contract-719-736.md non-order refusals in linear time O(n): consent challenges,
// withdrawals, prohibitions, direct negation before the answer, conditional clauses, and interrogative answer clauses.
func checkChatSafety(sanitized, matchSpan string, isOption bool) error {
	foldedFull := fold(sanitized)
	if consentChallengeRe.MatchString(foldedFull) {
		return errors.New("--chat: the user's message challenges consent" + chatStaysOpen)
	}

	// For a chosen card option, mask the matched option label itself so options literally named "Wait", "Cancel", or
	// "Don't merge" are not self-rejected, while the same words outside the option still refuse.
	masked := sanitized
	if isOption && matchSpan != "" {
		masked = maskWholePhrase(sanitized, matchSpan)
	}
	foldedMasked := fold(masked)
	if chatWithdrawRe.MatchString(foldedMasked) {
		return errors.New("--chat: the user's message contains a withdrawal or hold" + chatStaysOpen)
	}
	if chatProhibitRe.MatchString(foldedMasked) {
		return errors.New("--chat: the user's message contains a prohibition" + chatStaysOpen)
	}

	// Split masked text into clauses (linear time) and check conditions in non-question clauses.
	for _, cl := range splitClauses(masked) {
		t := strings.TrimSpace(cl)
		if t == "" || strings.HasSuffix(t, "?") {
			continue
		}
		ft := fold(t)
		if chatConditionRe.MatchString(ft) {
			return errors.New("--chat: the user's message contains a condition" + chatStaysOpen)
		}
		if hasConditionalJak(ft) {
			return errors.New("--chat: the user's message contains a condition" + chatStaysOpen)
		}
	}

	// Inspect the clause(s) containing matchSpan on the unmasked text.
	clauses := splitClauses(sanitized)
	foundDecisive := false
	for _, cl := range clauses {
		fcl := fold(cl)
		if !holds(fcl, matchSpan) {
			continue
		}
		if hasDirectNegation(fcl, matchSpan) {
			return errors.New("--chat: the user's message negates the option" + chatStaysOpen)
		}
		trimmed := strings.TrimSpace(cl)
		if strings.HasSuffix(trimmed, "?") {
			continue
		}
		body := strings.TrimSpace(leadingCardRefRe.ReplaceAllString(trimmed, ""))
		if interrogativeRe.MatchString(fold(body)) || interrogativeRe.MatchString(fold(trimmed)) {
			continue
		}
		foundDecisive = true
	}
	if !foundDecisive {
		return errors.New("--chat: the user's message asks a question instead of answering the card" + chatStaysOpen)
	}
	return nil
}

func maskWholePhrase(text, foldedPhrase string) string {
	fields := strings.Fields(foldedPhrase)
	if len(fields) == 0 {
		return text
	}
	parts := make([]string, len(fields))
	for i, f := range fields {
		parts[i] = regexp.QuoteMeta(f)
	}
	re := regexp.MustCompile(`(?i)(^|[^\pL\pN])` + strings.Join(parts, `\s+`) + `([^\pL\pN]|$)`)
	// Replace in two passes so adjacent occurrences separated by one char are both masked.
	out := re.ReplaceAllString(text, "${1}__OPT__${2}")
	return re.ReplaceAllString(out, "${1}__OPT__${2}")
}

func hasDirectNegation(foldedClause, matchSpan string) bool {
	// If the chosen option/answer itself starts with a negation word, don't flag its own prefix.
	if strings.HasPrefix(matchSpan, "nie ") || strings.HasPrefix(matchSpan, "not ") || strings.HasPrefix(matchSpan, "no ") {
		return false
	}
	re := regexp.MustCompile(`(^|[^\pL\pN])` + regexp.QuoteMeta(matchSpan) + `([^\pL\pN]|$)`)
	for _, loc := range re.FindAllStringSubmatchIndex(foldedClause, -1) {
		wordStart := loc[0]
		if loc[3] > loc[2] {
			wordStart = loc[3]
		}
		if chatNegPrefixRe.MatchString(foldedClause[:wordStart]) {
			return true
		}
	}
	return false
}

var nonCondJakFollowing = []string{
	" najbardziej", " w ", " wyżej", " wyzej", " powyżej", " powyzej",
	" poprzednio", " wcześniej", " wczesniej", " dotychczas", " było", " bylo", " jest",
}

func hasConditionalJak(foldedClause string) bool {
	locs := chatJakRe.FindAllStringSubmatchIndex(foldedClause, -1)
	if len(locs) == 0 {
		return false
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
		after := foldedClause[jakEnd:]
		if chatJakCondVerbRe.MatchString(after) {
			return true
		}
		before := foldedClause[:jakStart]
		if strings.HasSuffix(before, "tak ") {
			continue
		}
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
			// Include the ? or ! in the clause that ends here.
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
			// Split on period only when followed by whitespace/end, not preceded by an abbreviation or digit-dot-digit.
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
