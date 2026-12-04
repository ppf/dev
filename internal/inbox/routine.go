package inbox

import (
	"regexp"
	"strings"
	"unicode"
)

// routineMark starts a worker's turn-end message that only repeats what it already told the user live, in any case and
// bold or italic ("**FYI**:"); not a list item ("* fyi:") or a quote: its finished note goes quiet.
var routineMark = regexp.MustCompile(`(?i)^[*_]*fyi[*_]*:`)

// routine reports a turn-end message that starts with routineMark.
func routine(last string) bool {
	return routineMark.MatchString(strings.TrimLeftFunc(last, unicode.IsSpace))
}
