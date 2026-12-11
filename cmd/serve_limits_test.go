package cmd

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ppf/dev/internal/selector"
	"github.com/ppf/dev/internal/serve"
)

// The page's requests have Codex and agy asked at most every 5 minutes, one ask at a time, and never wait for it.
func TestPageLimits(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	withConfig(t, "[selector]\nmin_remaining_pct = 50\n")
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		pool := func(left float64, at time.Time, why string) selector.PoolQuota {
			return selector.PoolQuota{Known: true, RemainingPct: left, At: at, Error: why,
				Week: &selector.Window{RemainingPct: left, At: at, Source: selector.SourceAgy}}
		}
		var mu sync.Mutex
		var asks []time.Duration
		takes := 3 * time.Second
		cached := pool(30, start.Add(-time.Hour), "")
		// What an ask gives, and whether it is cached too
		answer := func(time.Time) (selector.PoolQuota, bool) {
			return pool(30, start.Add(-time.Hour), "agy usage failed"), false
		}

		p := &pageLimits{now: time.Now, read: func(_ context.Context, r selector.QuotaReader) (*selector.QuotaSnapshot, error) {
			mu.Lock()
			defer mu.Unlock()
			if r.CacheOnly {
				return &selector.QuotaSnapshot{FetchedAt: r.Now, Pools: map[string]selector.PoolQuota{"agy-gemini": cached, "claude": {}}}, nil
			}
			if !r.Windows || r.MinRemainingPct != 50 {
				t.Errorf("asked with %+v; want windows and the configured threshold", r)
			}
			asks = append(asks, time.Since(start))
			q, saved := answer(r.Now)
			mu.Unlock()
			time.Sleep(takes)
			mu.Lock()
			if saved {
				cached = q
			}
			return &selector.QuotaSnapshot{FetchedAt: r.Now, Pools: map[string]selector.PoolQuota{"agy-gemini": q, "claude": {Error: "once"}}}, errors.New("me@example.com: no")
		}}
		want := func(what string, left float64, why string) {
			t.Helper()
			began := time.Now()
			all, err := p.limits()
			if err != nil || len(all) != 5 {
				t.Fatalf("%s: limits = %+v, %v", what, all, err)
			}
			if d := time.Since(began); d != 0 {
				t.Errorf("%s: the request took %s", what, d)
			}
			if g := all[2]; g.Error != why || *g.Week.RemainingPct != left {
				t.Errorf("%s: %v left, error %q; want %v, %q", what, *g.Week.RemainingPct, g.Error, left, why)
			}
			if all[0].Error != "" {
				t.Errorf("%s: Claude's error of the ask stays: %q", what, all[0].Error)
			}
			synctest.Wait()
		}
		wantAsks := func(want ...time.Duration) {
			t.Helper()
			mu.Lock()
			defer mu.Unlock()
			if !slices.Equal(asks, want) {
				t.Errorf("asks at %v, want %v", asks, want)
			}
		}

		want("the first answer", 30, "")
		want("while the ask runs", 30, "")
		time.Sleep(4 * time.Second)
		want("after a failed ask", 30, "agy usage failed")
		time.Sleep(4 * time.Minute)
		want("within 5 minutes", 30, "agy usage failed")
		mu.Lock()
		cached = pool(25, time.Now(), "")
		// Only partly read, or not saved: not in the cache
		answer = func(now time.Time) (selector.PoolQuota, bool) { return pool(20, now, ""), false }
		mu.Unlock()
		want("another dev was answered", 25, "")
		wantAsks(0)

		time.Sleep(time.Minute)
		second := time.Since(start)
		want("as the next ask begins", 25, "")
		time.Sleep(4 * time.Second)
		want("figures the cache lacks", 20, "")
		wantAsks(0, second)

		// With no page open nothing is asked; an ask that takes long has no second one beside it
		time.Sleep(time.Hour)
		wantAsks(0, second)
		mu.Lock()
		takes, answer = 10*time.Minute, func(now time.Time) (selector.PoolQuota, bool) { return pool(10, now, ""), true }
		mu.Unlock()
		third := time.Since(start)
		want("an hour later", 20, "")
		time.Sleep(6 * time.Minute)
		want("a long ask", 20, "")
		wantAsks(0, second, third)
		time.Sleep(5 * time.Minute)
		fourth := time.Since(start)
		want("after a good ask", 10, "")
		wantAsks(0, second, third, fourth)
		time.Sleep(takes)
	})
}

// dev serve's own reader: an unreadable agy on PATH, so no real tool is asked.
func TestServeConfigLimits(t *testing.T) {
	bin := t.TempDir()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("CODEX_HOME", t.TempDir())
	t.Setenv("PATH", bin)
	if err := os.WriteFile(filepath.Join(bin, "agy"), []byte("#!/bin/sh\necho no\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	limits := serveConfig(io.Discard, t.TempDir(), serve.Loopback).ManagerLimits
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		all, err := limits()
		if err != nil || len(all) != 5 {
			t.Fatalf("limits = %+v, %v", all, err)
		}
		if all[1].Error != "" && all[2].Error != "" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("no word of the failed ask: %+v", all)
		}
	}
}
