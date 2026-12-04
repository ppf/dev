package inbox

import "strings"

// routineMark starts a worker's turn-end message that only repeats what it already told the user live: its finished note goes quiet.
const routineMark = "fyi:"

// routine reports a turn-end message that starts with routineMark, in any case, after any markdown emphasis or quote marks.
func routine(last string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimLeft(last, " \t\r\n*_>")), routineMark)
}
