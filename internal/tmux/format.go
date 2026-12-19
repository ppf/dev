package tmux

import (
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"strconv"
	"strings"
)

// Sep separates fields in -F output and, followed by a newline, ends each row. tmux prints values raw,
// so a value may contain newlines (except at its start); a value containing Sep makes Parse fail.
const Sep = "\x1f"

const rowEnd = Sep + "\n"

// errCut is a row with fields missing at its end: tmux 3.8 stops expanding a format after 100 ms, which a busy
// machine reaches in any row.
var errCut = errors.New("row cut short")

const cutReads = 3

// Query runs a list command (list-panes, list-sessions, ...) with a -F format built from T's
// `tmux:"<format variable>"` tags and parses one T per output line. Cut rows (errCut) are read again.
func Query[T any](c *Client, args ...string) ([]T, error) {
	return read[T](c, append(args, "-F", Format[T]())...)
}

// Display is Query for the one row of target (display-message -p).
func Display[T any](c *Client, target string) (T, error) {
	rows, err := read[T](c, "display-message", "-p", "-t", target, Format[T]())
	if err == nil && len(rows) != 1 {
		err = fmt.Errorf("tmux: %d rows for %s", len(rows), target)
	}
	if err != nil {
		var none T
		return none, err
	}
	return rows[0], nil
}

// read runs a command that only reads and parses its rows, up to cutReads times while they come cut.
func read[T any](c *Client, args ...string) (rows []T, err error) {
	for range cutReads {
		var out string
		if out, err = c.Run(args...); err != nil {
			return nil, err
		}
		if rows, err = Parse[T](out); !errors.Is(err, errCut) {
			break
		}
	}
	return rows, err
}

// DisplayThen is Display with the output of the tmux command then, both run in one call: nothing changes between them. An
// error has none of what was read, as that may be a whole screen.
func DisplayThen[T any](c *Client, target string, then ...string) (row T, rest string, err error) {
	args := append([]string{"display-message", "-p", "-t", target, Format[T](), ";"}, then...)
	for range cutReads {
		out, err := c.Run(args...)
		if err != nil {
			return row, "", err
		}
		head, rest, whole := strings.Cut(out, rowEnd)
		if rows, err := Parse[T](head + rowEnd); whole && err == nil {
			return rows[0], rest, nil
		}
	}
	return row, "", fmt.Errorf("tmux: the row of %s can't be read", target)
}

// Format is T's -F row format, for commands Query and Display can't run (chained ones); rows parsed by hand aren't read again when cut.
func Format[T any]() string {
	var b strings.Builder
	for _, name := range fieldNames(reflect.TypeFor[T]()) {
		b.WriteString("#{" + name + "}" + Sep)
	}
	return b.String()
}

// FormatRegexp is a regular expression for s, all of it, as it stands inside a format's #{m/r:...} or #{C/r:...}. A plain
// #{==:...} can't take any text: tmux keeps the second # of ##[.
func FormatRegexp(s string) string {
	return "^" + strings.NewReplacer("#", "##", ",", "#,", "}", "#}").Replace(regexp.QuoteMeta(s)) + "$"
}

// FormatRow encodes values as one row of Query output, for fake tmux output in tests.
func FormatRow(values ...string) string {
	return strings.Join(values, Sep) + rowEnd
}

// Parse decodes rows of Sep-joined values, each ending in Sep and a newline, into T, one field per
// `tmux` tag in declaration order.
// Supported field kinds: string, int, bool ("1" is true).
func Parse[T any](out string) ([]T, error) {
	typ := reflect.TypeFor[T]()
	idx := taggedFields(typ)
	if out == "" {
		return nil, nil
	}
	body, ok := strings.CutSuffix(out, rowEnd)
	if !ok {
		return nil, fmt.Errorf("tmux: unterminated row: %q: %w", out, errCut)
	}
	var rows []T
	for _, line := range strings.Split(body, rowEnd) {
		values := strings.Split(line, Sep)
		// A row cut before its first field is a bare newline, read as the next row's start
		if len(values) < len(idx) || strings.HasPrefix(line, "\n") {
			return nil, fmt.Errorf("tmux: %d fields, want %d: %q: %w", len(values), len(idx), line, errCut)
		}
		if len(values) > len(idx) {
			return nil, fmt.Errorf("tmux: %d fields, want %d: %q", len(values), len(idx), line)
		}
		var row T
		v := reflect.ValueOf(&row).Elem()
		for i, value := range values {
			if err := setField(v.Field(idx[i]), value); err != nil {
				return nil, fmt.Errorf("tmux: field %s: %w", typ.Field(idx[i]).Tag.Get("tmux"), err)
			}
		}
		rows = append(rows, row)
	}
	return rows, nil
}

func fieldNames(typ reflect.Type) []string {
	var names []string
	for _, i := range taggedFields(typ) {
		names = append(names, typ.Field(i).Tag.Get("tmux"))
	}
	return names
}

func taggedFields(typ reflect.Type) []int {
	var idx []int
	for i := range typ.NumField() {
		if typ.Field(i).Tag.Get("tmux") != "" {
			idx = append(idx, i)
		}
	}
	if len(idx) == 0 {
		panic(fmt.Sprintf("tmux: %s has no `tmux` tagged fields", typ))
	}
	return idx
}

func setField(f reflect.Value, value string) error {
	switch f.Kind() {
	case reflect.String:
		f.SetString(value)
	case reflect.Int:
		n, err := strconv.Atoi(value)
		if err != nil {
			return err
		}
		f.SetInt(int64(n))
	case reflect.Bool:
		f.SetBool(value == "1")
	default:
		panic(fmt.Sprintf("tmux: unsupported field kind %s", f.Kind()))
	}
	return nil
}
