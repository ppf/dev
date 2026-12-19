package serve

import (
	"errors"
	"testing"

	"github.com/ppf/dev/internal/bossclear"
)

// Each step and end of a clear, and a new context share, reach an open page.
func TestStreamVersionClear(t *testing.T) {
	a, b := 12, 46
	seen := map[string]int{}
	for i, v := range []struct {
		context *int
		clear   *bossclear.Status
	}{
		{nil, nil},
		{&a, nil},
		{&b, nil},
		{&b, &bossclear.Status{State: bossclear.Running, Step: bossclear.StepSave}},
		{&b, &bossclear.Status{State: bossclear.Running, Step: bossclear.StepProof}},
		{&b, &bossclear.Status{State: bossclear.Passed, Step: bossclear.StepProof}},
	} {
		got := ComputeStreamVersion(nil, 0, nil, 0, nil, "idle", v.context, v.clear)
		if j, ok := seen[got]; ok {
			t.Errorf("%d and %d have the same version", j, i)
		}
		seen[got] = i
	}
}

func TestStreamVersionWithHandoffsStoppableAndRating(t *testing.T) {
	base := "base-v1"
	vLive := StreamVersionWithHandoffs(base, []ManagerHandoff{{ID: "H1", Stoppable: true}}, nil)
	vDone := StreamVersionWithHandoffs(base, []ManagerHandoff{{ID: "H1", Stoppable: false}}, nil)
	vRated := StreamVersionWithHandoffs(base, []ManagerHandoff{{ID: "H1", Stoppable: false, Rating: &ManagerHandoffRating{Verdict: "agree", Actor: "user", Via: "page", At: 1700000000}}}, nil)
	if vLive == vDone {
		t.Errorf("StreamVersionWithHandoffs did not change when Stoppable flipped (%q)", vLive)
	}
	if vDone == vRated {
		t.Errorf("StreamVersionWithHandoffs did not change when Rating was added (%q)", vDone)
	}
}

func TestStreamVersionWithDecisions(t *testing.T) {
	base := "base-v1"
	if got := StreamVersionWithDecisions(base, nil); got != base {
		t.Fatalf("empty stamps = %q, want %q", got, base)
	}
	v1 := StreamVersionWithDecisions(base, []DecisionJournalStamp{{Project: "dev", Size: 100, ModTimeNano: 1000, BossRunning: true}})
	vSize := StreamVersionWithDecisions(base, []DecisionJournalStamp{{Project: "dev", Size: 220, ModTimeNano: 1000, BossRunning: true}})
	vMtime := StreamVersionWithDecisions(base, []DecisionJournalStamp{{Project: "dev", Size: 100, ModTimeNano: 2000, BossRunning: true}})
	vBoss := StreamVersionWithDecisions(base, []DecisionJournalStamp{{Project: "dev", Size: 100, ModTimeNano: 1000, BossRunning: false}})
	if v1 == vSize {
		t.Errorf("StreamVersionWithDecisions did not change when journal size changed (%q)", v1)
	}
	if v1 == vMtime {
		t.Errorf("StreamVersionWithDecisions did not change when journal mtime changed (%q)", v1)
	}
	if v1 == vBoss {
		t.Errorf("StreamVersionWithDecisions did not change when BossRunning flipped (%q)", v1)
	}
}

func TestStreamVersionBossesAndDialogDetail(t *testing.T) {
	vEmpty := ComputeStreamVersion(nil, 0, nil, 0, nil, "idle", nil, nil)
	vIdle := ComputeStreamVersion(nil, 0, nil, 1, []RunningBoss{{Name: "boss-dev", State: "idle", Label: "idle"}}, "idle", nil, nil)
	vWorking1 := ComputeStreamVersion(nil, 0, nil, 1, []RunningBoss{{Name: "boss-dev", State: "working", Label: "working · 1 worker", WorkersWorking: 1}}, "idle", nil, nil)
	vWorking2 := ComputeStreamVersion(nil, 0, nil, 1, []RunningBoss{{Name: "boss-dev", State: "working", Label: "working · 2 workers", WorkersWorking: 2}}, "idle", nil, nil)
	vRenamed := ComputeStreamVersion(nil, 0, nil, 1, []RunningBoss{{Name: "boss-api", State: "working", Label: "working · 2 workers", WorkersWorking: 2}}, "idle", nil, nil)

	lined := func(l BossLine) string {
		return ComputeStreamVersion(nil, 0, nil, 1, []RunningBoss{{Name: "boss-dev", State: "idle", Label: "idle", Line: &l}}, "idle", nil, nil)
	}

	versions := map[string]string{
		"worker":   ComputeStreamVersion(nil, 0, nil, 1, []RunningBoss{{Name: "boss-dev", State: "idle", Label: "idle", Workers: []RunningWorker{{Name: "docs", State: "idle"}}}}, "idle", nil, nil),
		"line":     lined(BossLine{Kind: BossLineWorking, Titles: []string{"a", "b"}}),
		"retitled": lined(BossLine{Kind: BossLineWorking, Titles: []string{"a", "c"}}),
		"more":     lined(BossLine{Kind: BossLineWorking, Titles: []string{"a", "b"}, More: 1}),
		"asks":     lined(BossLine{Kind: BossLineAsks, Text: "Czeka na Ciebie: 1"}),
		"empty":    vEmpty,
		"idle":     vIdle,
		"working1": vWorking1,
		"working2": vWorking2,
		"renamed":  vRenamed,
	}
	seen := map[string]string{}
	for name, v := range versions {
		if prev, dup := seen[v]; dup {
			t.Errorf("boss states %q and %q produced identical StreamVersion %q", prev, name, v)
		}
		seen[v] = name
	}

	d1 := []LiveDialog{{Session: "boss-dev", Nonce: "n1", Key: "k1", CommandSHA256: "aaa"}}
	d2 := []LiveDialog{{Session: "boss-dev", Nonce: "n1", Key: "k1", CommandSHA256: "bbb"}}
	d3 := []LiveDialog{{Session: "boss-dev", Nonce: "n1", Key: "k1", CommandSHA256: "bbb", Answered: true}}
	vd1 := ComputeStreamVersion(nil, 0, d1, 0, nil, "idle", nil, nil)
	vd2 := ComputeStreamVersion(nil, 0, d2, 0, nil, "idle", nil, nil)
	vd3 := ComputeStreamVersion(nil, 0, d3, 0, nil, "idle", nil, nil)
	if vd1 == vd2 || vd2 == vd3 || vd1 == vd3 {
		t.Errorf("dialog detail changes must invalidate StreamVersion: %q %q %q", vd1, vd2, vd3)
	}
}

// A worker's tool calls don't refresh the page, its being stuck and its reported steps do.
func TestStreamVersionWorkerMoments(t *testing.T) {
	version := func(w RunningWorker) string {
		w.Name, w.State = "docs", "working"
		return ComputeStreamVersion(nil, 0, nil, 1, []RunningBoss{{Name: "boss-dev", State: "working", Workers: []RunningWorker{w}}}, "idle", nil, nil)
	}
	was := version(RunningWorker{ActiveAt: 100})
	if version(RunningWorker{ActiveAt: 200}) != was {
		t.Error("a new last activity changed the version")
	}
	if version(RunningWorker{ActiveAt: 100, StuckSince: 100}) == was {
		t.Error("a stuck worker left the version as it was")
	}
	if version(RunningWorker{ActiveAt: 100, StepsDone: 1, Steps: 5}) == was {
		t.Error("reported steps left the version as it was")
	}
}

// The page reads the prompts again on any change to them, a box ticked too, and when they could be read only in part.
func TestDialogsVersion(t *testing.T) {
	d := []LiveDialog{{Session: "work-1", Nonce: "n1", Options: []LiveDialogOption{{Num: 1, Label: "a", Checkbox: true}}}}
	was := DialogsVersion(d, nil)
	if DialogsVersion(d, nil) != was {
		t.Error("the same prompts gave two versions")
	}
	ticked := []LiveDialog{d[0]}
	ticked[0].Options = []LiveDialogOption{{Num: 1, Label: "a", Checkbox: true, Checked: true}}
	if DialogsVersion(ticked, nil) == was {
		t.Error("a ticked box left the version as it was")
	}
	if DialogsVersion(d, errors.New("pane gone")) == was {
		t.Error("a list read in part left the version as it was")
	}
	if DialogsVersion(nil, nil) == DialogsVersion([]LiveDialog{}, errors.New("x")) {
		t.Error("an unreadable list has the version of an empty one")
	}
}
