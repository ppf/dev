package oversight

import (
	"fmt"
	"io"
	"strings"
	"time"
)

// roleNames are the roles as the user knows them.
var roleNames = map[string]string{Auditor: "Audytor", Rules: "Strażnik", Cleaner: "Czyściciel"}

// RoundInfo is all a report says besides the findings.
type RoundInfo struct {
	Project  string
	At       time.Time
	Took     time.Duration
	Model    string
	Uses     []Use
	Notes    []string // what was cut from the input
	Changed  []string // what differs since before the round
	Compared []string // what was compared
	Unknown  bool     // the state after the round couldn't be read
}

// Write prints the report in Polish. A role's word on what it covered goes through f here: the findings did in Merge.
func Write(w io.Writer, info RoundInfo, answers []RoleAnswer, m Merged, f Filter) error {
	var b strings.Builder
	p := func(format string, a ...any) { fmt.Fprintf(&b, format+"\n", a...) }

	p("# Runda Nadzoru: %s, %s\n", info.Project, info.At.Format("2006-01-02 15:04"))
	p("**Wynik:** propozycje kart: %d, wybory A/B: %d, uwagi do istniejących pozycji: %d. Nic nie zostało założone, zamknięte ani zmienione.\n", len(m.Cards), len(m.Choices), len(m.Items))

	n := 0
	section := func(title string, list []Finding) {
		if len(list) == 0 {
			return
		}
		p("## %s\n", title)
		for _, f := range list {
			n++
			p("### %d. %s\n", n, oneLine(f.Title))
			p("- **Problem:** %s", oneLine(f.Problem))
			if f.Kind == KindItem {
				p("- **Pozycje:** %s", items(f.Items))
			}
			for _, e := range f.Evidence {
				p("- **Dowód:** %s, wiersz %d: „%s”", e.Source, e.Line, oneLine(e.Quote))
			}
			p("- **Propozycja:** %s", oneLine(f.Proposal))
			decides := "nie, wystarczy boss"
			if f.NeedsUser || f.Kind == KindChoice {
				decides = "tak"
			}
			p("- **Twoja decyzja:** %s. Zgłosił: %s\n", decides, names(f.Roles))
		}
	}
	section("Propozycje kart", m.Cards)
	section("Sprzeczne zasady: wybór A/B, bez karty", m.Choices)
	section("Uwagi do pozycji, które już są na liście", m.Items)

	p("## Co sprawdzono\n")
	for _, a := range answers {
		covered := oneLine(a.Answer.Covered)
		if f.Blocks(a.Answer.Covered) {
			covered = "Opis zakresu zatrzymał filtr prywatności."
		}
		p("- **%s:** zgłoszeń %d. %s", names([]string{a.Role}), a.Answer.Count, covered)
	}
	for _, s := range info.Notes {
		p("- %s", s)
	}
	p("\n## Co odrzucono przy scalaniu\n")
	p("- Już otwarte na liście: %d%s", len(m.AlreadyOpen), covered(m.AlreadyOpen))
	p("- Bez potwierdzonego cytatu: %d. Zatrzymane przez filtr prywatności: %d. Połączone duplikaty: %d.", m.Unproven, m.Private, m.Joined)

	p("\n## Przebieg\n")
	in, out, cost := 0, 0, 0.0
	for _, u := range info.Uses {
		in, out, cost = in+u.InputTokens, out+u.OutputTokens, cost+u.CostUSD
	}
	p("- Model: %s, 3 role naraz, %s. Tokeny: wejście %d, wyjście %d; według cennika API %.2f USD (rozlicza limit subskrypcji).", info.Model, info.Took.Round(time.Second), in, out, cost)
	if info.Unknown {
		p("- ⚠ Nie udało się odczytać stanu po rundzie, więc nie wiadomo, czy coś się zmieniło. Role nie mają narzędzi do zapisu.")
	} else if len(info.Changed) == 0 {
		p("- Stan przed i po jest taki sam: %s.", strings.Join(info.Compared, ", "))
	} else {
		p("- ⚠ W czasie rundy zmieniło się: %s (role nie mają narzędzi do zapisu; mogła to zrobić inna sesja). Porównano: %s.", strings.Join(info.Changed, ", "), strings.Join(info.Compared, ", "))
	}
	_, err := io.WriteString(w, b.String())
	return Fail("write the report", err)
}

// oneLine keeps a model's text inside its list entry.
func oneLine(s string) string { return squash(s) }

func names(roles []string) string {
	var out []string
	for _, r := range roles {
		out = append(out, roleNames[r])
	}
	return strings.Join(out, ", ")
}

func items(ids []int) string {
	var out []string
	for _, id := range ids {
		out = append(out, fmt.Sprintf("pozycja %d", id))
	}
	return strings.Join(out, ", ")
}

func covered(list []Dropped) string {
	if len(list) == 0 {
		return "."
	}
	var out []string
	for _, d := range list {
		out = append(out, fmt.Sprintf("„%s” (pozycja %d)", oneLine(d.Title), d.Item))
	}
	return ": " + strings.Join(out, "; ") + "."
}
