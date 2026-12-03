package todo

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// sectionCase is a case Sections and the page's sections (model.js) both pass.
type sectionCase struct {
	Name string    `json:"name"`
	In   string    `json:"in"`
	Want []Section `json:"want"`
}

func TestSections(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("testdata", "sections.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cases []sectionCase
	if err := json.Unmarshal(b, &cases); err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		if got := Sections(c.In); !reflect.DeepEqual(got, c.Want) {
			t.Errorf("%s: %q, want %q", c.Name, got, c.Want)
		}
	}
}
