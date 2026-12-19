package auto

import (
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/ppf/dev/internal/todo"
)

// The words of a card only ever stop it: what it may do is the action its boss named. Matched on foldText.
var (
	emailAddrRe = regexp.MustCompile(`(?i)\b[a-z0-9._%+\-]+@[a-z0-9.\-]+\.[a-z]{2,}\b`)
	mailRe      = regexp.MustCompile(`\b(send|reply|forward|compose|wyslij|wyslac|odpisz)\b.{0,40}\b(e-?mail|mail\w*)\b|\b(e-?mail|mail\w*)\b.{0,40}\b(send|reply|forward|to|wyslij|wyslac|do)\b`)
	mailCCBCCRe = regexp.MustCompile(`(?im)\b(?:cc|bcc)\s*:\s*([^\n,;]+)`)
	mergeWordRe = regexp.MustCompile(`\b(merge|squash|scal\w*)\b`)
	prWordRe    = regexp.MustCompile(`\b(prs?|pull\s+requests?)\b|#\d+`)
	releaseRe   = regexp.MustCompile(`\b(releas(e|es|ing)|deploy\w*|rollout|wyda(j|c|ni\w*)|wdro(z\w*|zeni\w*))\b`)
	sendRe      = regexp.MustCompile(`\b(send|sends|sending|forward\w*|publish\w*|post|posts|posting|submit\w*|wyslij\w*|wyslac|odpisz|odpisac|wysyl\w*|wysle|wysla\w*|przeslij|przeslac|przesyl\w*|przekaz\w*|opublik\w*|publik\w*|nadaj|nadac)\b`)
	replyRe     = regexp.MustCompile(`\b(repl(y|ies|ying)|respond\w*|odpowied\w*)\b`)
	confirmRe   = regexp.MustCompile(`\b(confirm\w*|approv\w*|accept\w*|potwierd\w*|zatwierd\w*|akcept\w*|zaakcept\w*)\b`)
)

var polishLetters = strings.NewReplacer("ą", "a", "ć", "c", "ę", "e", "ł", "l", "ń", "n", "ó", "o", "ś", "s", "ź", "z", "ż", "z")

// foldText is s in lower case without Polish diacritics, composed or not: \b and \w know only ASCII.
func foldText(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Mn, r) {
			return -1
		}
		return r
	}, s)
	return polishLetters.Replace(strings.ToLower(s))
}

// decidedText is what picking the recommended option decides: the question and that option.
func decidedText(it todo.Item) []string {
	out := []string{it.Text}
	for _, o := range it.Options {
		if todo.Split(o).Recommended {
			out = append(out, o)
		}
	}
	return out
}

func cardSearchFields(it todo.Item) []string {
	return slices.Concat([]string{it.Text, it.Details, it.Link}, it.Context, it.Options)
}

func anyMatch(re *regexp.Regexp, fields []string) bool {
	return slices.ContainsFunc(fields, func(s string) bool { return re.MatchString(foldText(s)) })
}

func extractCardEmails(it todo.Item) []string {
	var emails []string
	for _, s := range cardSearchFields(it) {
		for _, m := range emailAddrRe.FindAllString(s, -1) {
			if !slices.Contains(emails, m) {
				emails = append(emails, m)
			}
		}
	}
	return emails
}

func readsLikeMail(it todo.Item) bool {
	return len(extractCardEmails(it)) > 0 || strings.Contains(strings.ToLower(it.Link), "mailto:") || anyMatch(mailRe, cardSearchFields(it))
}

func readsLikeMerge(it todo.Item) bool {
	fields := slices.Concat(decidedText(it), []string{it.Details}, it.Context)
	pr := strings.Contains(strings.ToLower(it.Link), "/pull/") || it.DoneOn == "merged" || anyMatch(prWordRe, fields)
	return pr && anyMatch(mergeWordRe, fields)
}

func hasCardCCOrBCC(it todo.Item) bool {
	for _, s := range cardSearchFields(it) {
		for _, m := range mailCCBCCRe.FindAllStringSubmatch(s, -1) {
			switch strings.ToLower(strings.TrimSpace(m[1])) {
			case "", "none", "-", "brak", "empty", "[]":
			default:
				return true
			}
		}
	}
	return false
}

// checkCardWords stops a card that reads like something else than the action it names.
func checkCardWords(it todo.Item) error {
	unclear := func(reads string) error {
		return GateError{Code: GateActionUnclear, Message: "card names action " + it.Action + " but reads like " + reads}
	}
	switch it.Action {
	case ActionMailSelfOnly:
	case ActionMailAnalysis, ActionDraftPrepare:
		// Both speak of mail; neither may send any
		if anyMatch(sendRe, cardSearchFields(it)) {
			return unclear("sending")
		}
		if it.Action == ActionMailAnalysis && anyMatch(replyRe, decidedText(it)) {
			return unclear("a reply")
		}
	default:
		if readsLikeMail(it) {
			return unclear("a mail")
		}
	}
	if it.Action == ActionDraftPrepare && anyMatch(confirmRe, decidedText(it)) {
		return unclear("confirming a draft")
	}
	if it.Action != ActionMergeGreenPR && readsLikeMerge(it) {
		return unclear("a merge")
	}
	if it.Action != ActionRelease && anyMatch(releaseRe, decidedText(it)) {
		return unclear("a release")
	}
	return nil
}
