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
