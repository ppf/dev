package serve

import (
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
		got := ComputeStreamVersion(nil, 0, nil, 0, "idle", v.context, v.clear)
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
