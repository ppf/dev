package serve

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPushSubs(t *testing.T) {
	dir := t.TempDir()
	if subs, err := PushSubs(dir); err != nil || len(subs) != 0 {
		t.Fatalf("an empty folder: %v, %v", subs, err)
	}
	byPair := func() map[string]PushSub {
		t.Helper()
		subs, err := PushSubs(dir)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]PushSub{}
		for _, s := range subs {
			got[s.PairID] = s
		}
		if len(got) != len(subs) {
			t.Fatalf("%d entries for %d devices", len(subs), len(got))
		}
		return got
	}
	for _, s := range []PushSub{{PairID: "a", Endpoint: "one"}, {PairID: "b", Endpoint: "two"}, {PairID: "a", Endpoint: "three"}} {
		if err := SetPushSub(dir, s); err != nil {
			t.Fatal(err)
		}
	}
	if got := byPair(); len(got) != 2 || got["a"].Endpoint != "three" || got["b"].Endpoint != "two" {
		t.Errorf("after three sets: %+v", got)
	}
	if st, err := os.Stat(filepath.Join(dir, pushFile)); err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("%s: %v, %v, want mode 0600", pushFile, st.Mode().Perm(), err)
	}
	for range 2 {
		if err := DropPushSub(dir, "a"); err != nil {
			t.Fatal(err)
		}
	}
	if got := byPair(); len(got) != 1 || got["b"].Endpoint != "two" {
		t.Errorf("after the drop: %+v", got)
	}
	if err := SetPushSub(dir, PushSub{Endpoint: "x"}); err == nil {
		t.Error("an empty PairID: no error")
	}
	if err := os.WriteFile(filepath.Join(dir, pushFile), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := PushSubs(dir); err == nil {
		t.Error("a broken file: no error")
	}
}
