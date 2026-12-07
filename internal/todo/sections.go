package todo

import "strings"

// SectionLabels are the labels that make a details paragraph a section (the boss writes them in the user's
// language); the page's model.js holds the same list.
var SectionLabels = []string{"Stan", "Po co", "Gotowe, gdy", "Termin", "Rekord", "Status", "Why", "Done when", "Due", "Record"}

// Section is a part of an item's details: a paragraph starting "<Label>:" then a space or line end, with text after
// it, as Label and that text; or plain text (Label "").
type Section struct {
	Label string `json:"label"`
	Text  string `json:"text"`
}

// Sections splits details into paragraphs (blank-line separated, line ends trimmed) and reads a label at each one's
// start until an unlabelled paragraph follows a section (so a draft's own "Termin: …" stays in it).
// An empty label stays plain and allows more sections. Stan (Status) comes first, the rest as written, with adjacent
// plain paragraphs joined by a blank line. Details with no label are one plain part; empty ones none.
func Sections(details string) []Section {
	var stan, rest []Section
	seen, plain, prevPlain := false, false, false
	for _, p := range paragraphs(details) {
		label, text := "", p
		if !plain {
			label, text = sectionLabel(p)
		}
		plain = plain || seen && label == ""
		if text == "" {
			label, text = "", p
		}
		seen = seen || label != ""
		switch {
		case label == "Stan" || label == "Status":
			stan = append(stan, Section{label, text})
		case label == "" && prevPlain:
			rest[len(rest)-1].Text += "\n\n" + text
		default:
			rest = append(rest, Section{label, text})
		}
		prevPlain = label == ""
	}
	return append(stan, rest...)
}

// paragraphs are text's blank-line separated paragraphs, their line ends trimmed.
func paragraphs(text string) []string {
	var out, cur []string
	for _, l := range strings.Split(text, "\n") {
		l = strings.TrimRight(l, " \t\r")
		if l != "" {
			cur = append(cur, l)
			continue
		}
		if len(cur) > 0 {
			out = append(out, strings.Join(cur, "\n"))
		}
		cur = nil
	}
	if len(cur) > 0 {
		out = append(out, strings.Join(cur, "\n"))
	}
	return out
}

// sectionLabel is paragraph p's label and the text after it; "" and p for one with none.
func sectionLabel(p string) (string, string) {
	for _, l := range SectionLabels {
		rest, ok := strings.CutPrefix(p, l+":")
		if !ok || rest != "" && rest[0] != ' ' && rest[0] != '\n' {
			continue
		}
		// A text on the label's next line keeps that line's indent
		return l, strings.TrimPrefix(strings.TrimLeft(rest, " "), "\n")
	}
	return "", p
}
