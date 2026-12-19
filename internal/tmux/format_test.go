package tmux

import (
	"slices"
	"strings"
	"testing"
)

func TestDisplayThen(t *testing.T) {
	type pane struct {
		ID   string `tmux:"pane_id"`
		Name string `tmux:"@name"`
	}
	const screen = "secret\nscreen\n"
	outs := []string{}
	c := NewFake(func(args []string) (string, error) {
		if want := []string{"display-message", "-p", "-t", "%1", Format[pane](), ";", "capture-pane", "-p"}; !slices.Equal(args, want) {
			t.Errorf("ran %q", args)
		}
		out := outs[0]
		outs = outs[1:]
		return out, nil
	})
	whole, cut := FormatRow("%1", "a\nb")+screen, "%1"+Sep+"\n"+screen
	outs = []string{cut, "%1" + Sep + "a\n" + screen, whole}
	if row, rest, err := DisplayThen[pane](c, "%1", "capture-pane", "-p"); err != nil || row != (pane{"%1", "a\nb"}) || rest != screen {
		t.Errorf("%+v %q %v", row, rest, err)
	}
	outs = []string{cut, cut, cut, whole}
	if _, rest, err := DisplayThen[pane](c, "%1", "capture-pane", "-p"); err == nil || rest != "" || strings.Contains(err.Error(), "secret") {
		t.Errorf("cut each time: %q %v", rest, err)
	}
}

// A fake's row may leave out the options at its end, never a built-in variable or more than the format has.
func TestNewFakeUnsetOptions(t *testing.T) {
	type pane struct {
		ID   string `tmux:"pane_id"`
		A, B string
		Name string `tmux:"@name"`
		More string `tmux:"@more"`
	}
	type sized struct {
		ID    string `tmux:"pane_id"`
		Width string `tmux:"pane_width"`
		Name  string `tmux:"@name"`
	}
	c := NewFake(func([]string) (string, error) { return FormatRow("%1") + FormatRow("%2", "x"), nil })
	if rows, err := Query[pane](c, "list-panes"); err != nil || !slices.Equal(rows, []pane{{ID: "%1"}, {ID: "%2", Name: "x"}}) {
		t.Errorf("options left out: %+v, %v", rows, err)
	}
	if rows, err := Query[sized](c, "list-panes"); err == nil {
		t.Errorf("a variable left out: %+v, want an error", rows)
	}
}
