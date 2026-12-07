package cmd

import (
	"context"
	"sync"
	"time"

	"github.com/ppf/dev/internal/selector"
)

// pageLimitsEvery is how often the page's requests may have Codex and agy asked.
const pageLimitsEvery = 5 * time.Minute

// pageLimits answers the manager page with the last known limits; only its requests have Codex and agy asked, behind the answer.
type pageLimits struct {
	read func(context.Context, selector.QuotaReader) (*selector.QuotaSnapshot, error)
	now  func() time.Time

	mu     sync.Mutex
	asking bool
	asked  time.Time
	last   *selector.QuotaSnapshot // what the last finished ask gave
}

func (p *pageLimits) limits() ([]selector.PoolLimits, error) {
	r, err := limitsReader()
	if err != nil {
		return nil, err
	}
	r.Now = p.now().Round(0) // the wall clock: the monotonic one stops while the Mac sleeps
	p.refresh(r)

	r.CacheOnly = true
	snap, err := p.read(context.Background(), r)
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.last != nil {
		for pool, q := range p.last.Pools {
			// The cache lacks why a read failed, and what could not be written; it is ahead with another dev's figures or a limit hit since.
			// Claude's is read anew each time
			if pool != "claude" && !snap.Pools[pool].At.After(p.last.FetchedAt) {
				snap.Pools[pool] = q
			}
		}
	}
	return snap.Limits(r.MinRemainingPct, r.Now), nil
}

// refresh asks Codex and agy in the background, unless that is under way or was done, failed or not, a short while ago.
func (p *pageLimits) refresh(r selector.QuotaReader) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.asking || r.Now.Sub(p.asked) < pageLimitsEvery {
		return
	}
	p.asking, p.asked = true, r.Now
	r.Windows = true
	go func() {
		// Each pool's Error says what failed; the error itself may hold account data
		snap, _ := p.read(context.Background(), r)
		p.mu.Lock()
		defer p.mu.Unlock()
		p.asking, p.last = false, snap
	}()
}
