package progress

import (
	"strings"
	"testing"
	"time"
)

func TestParseOf(t *testing.T) {
	for _, tt := range []struct {
		in   string
		want *[2]int
		err  bool
	}{
		{"", nil, false},
		{"4/12", &[2]int{4, 12}, false},
		{" 0 / 5 ", &[2]int{0, 5}, false},
		{"12/12", &[2]int{12, 12}, false},
		{"13/12", nil, true},
		{"0/0", nil, true},
		{"-1/5", nil, true},
		{"4", nil, true},
		{"a/b", nil, true},
	} {
		got, err := ParseOf(tt.in)
		if (err != nil) != tt.err {
			t.Errorf("ParseOf(%q) err = %v, wantErr %v", tt.in, err, tt.err)
			continue
		}
		if (got == nil) != (tt.want == nil) || got != nil && *got != *tt.want {
			t.Errorf("ParseOf(%q) = %v, want %v", tt.in, got, tt.want)
		}
	}
}

func TestCleanLimits(t *testing.T) {
	long81 := strings.Repeat("a", MaxItem+1)
	long61 := strings.Repeat("c", MaxCount+1)
	long101 := strings.Repeat("n", MaxNow+1)

	for _, tt := range []struct {
		name string
		p    Progress
		err  bool
	}{
		{"ok", Progress{Done: []string{"a", "b", "c"}, Now: "working", Next: []string{"x"}, Count: "4 filed", Of: &[2]int{4, 12}}, false},
		{"too many done", Progress{Done: []string{"1", "2", "3", "4"}}, true},
		{"too many next", Progress{Next: []string{"1", "2", "3", "4"}}, true},
		{"done too long", Progress{Done: []string{long81}}, true},
		{"next too long", Progress{Next: []string{long81}}, true},
		{"count too long", Progress{Count: long61}, true},
		{"now too long", Progress{Now: long101}, true},
		{"control char", Progress{Now: "bad\x1fsep"}, true},
		{"bad of", Progress{Of: &[2]int{5, 3}}, true},
	} {
		p := tt.p
		err := Clean(&p)
		if (err != nil) != tt.err {
			t.Errorf("%s: Clean err = %v, wantErr %v", tt.name, err, tt.err)
		}
	}
}

func TestEncodeDecode(t *testing.T) {
	p := Progress{
		Done:  []string{"fetched 12", "grouped 5"},
		Now:   "drafting reply",
		Next:  []string{"file remaining"},
		Count: "12 found, 4 filed",
		Of:    &[2]int{4, 12},
		At:    1700000000,
	}
	raw, err := Encode(p)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	got := Decode(raw)
	if !Equal(got, &p) {
		t.Errorf("Decode = %+v, want %+v", got, p)
	}
	if Decode("") != nil || Decode("{bad") != nil || Decode("{}") != nil {
		t.Error("Decode should return nil for empty or invalid input")
	}
}

func TestShortAndStale(t *testing.T) {
	now := time.Unix(1700001000, 0)
	fresh := Progress{Now: "draft: okno", Of: &[2]int{4, 12}, At: now.Add(-6 * time.Minute).Unix()}
	if got := fresh.Short("Edit a.md", now); got != "4/12 · draft: okno" {
		t.Errorf("fresh Short = %q", got)
	}
	stale := Progress{Now: "old step", Of: &[2]int{4, 12}, At: now.Add(-11 * time.Minute).Unix()}
	if !stale.Stale(now) {
		t.Error("expected stale")
	}
	if got := stale.Short("Edit a.md", now); got != "4/12 · Edit a.md" {
		t.Errorf("stale Short = %q", got)
	}
	countOnly := Progress{Count: "step 2 of 3", Now: "tasks", At: now.Unix()}
	if got := countOnly.Short("", now); got != "step 2 of 3 · tasks" {
		t.Errorf("countOnly Short = %q", got)
	}
	ofAndCount := Progress{Of: &[2]int{8, 12}, Count: "4 topics", At: now.Unix()}
	if got := ofAndCount.Short("", now); got != "8/12 · 4 topics" {
		t.Errorf("ofAndCount Short = %q", got)
	}
}

func TestSplitList(t *testing.T) {
	got, err := SplitList([]string{"  a ; b ; ", "c\t d"})
	if err != nil {
		t.Fatalf("SplitList: %v", err)
	}
	if len(got) != 3 || got[0] != "a" || got[1] != "b" || got[2] != "c d" {
		t.Errorf("SplitList = %q", got)
	}
}
