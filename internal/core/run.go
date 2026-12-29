// SPDX-License-Identifier: AGPL-3.0-or-later

package core

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// The run budget of design 3.12 and 3.16: phases end at these offsets from
// the start of the run; after the budget no new work starts.
const (
	PullUntil  = 10 * time.Second
	TurnsUntil = 30 * time.Second
	PushUntil  = 45 * time.Second // a slow api cannot hold the run until systemd kills it
	SendUntil  = 55 * time.Second
	TurnLimit  = 10 * time.Second // one tenant's turn
	pullRetry  = 5 * time.Second  // one more try after a failed pull, within the pull phase
)

// ErrTurnDeadline is the cause of a turn's context that its own deadline
// (TurnLimit) ended; the end of the turns phase or a stop has another.
var ErrTurnDeadline = errors.New("turn deadline")

// Phases are the four parts of a run, plugged in by the caller. Turn is
// called once per tenant (in Order) that Due accepts (nil: every one),
// with its waiting entries; it does calendar work and state changes only,
// never mail. Push runs after all
// turns, so the api knows new request IDs before any mail with a link goes
// out (design 3.13); Send runs last.
type Phases struct {
	Intake *Intake
	Source Source
	Order  func() []string // tenants in this run's (rotating) order
	Due    func(tenant string, entries []Pending) bool
	Turn   func(ctx context.Context, tenant string, entries []Pending) error
	Push   func(ctx context.Context) error
	Send   func(ctx context.Context) error
}

// Report says what a run did; it holds counts only.
type Report struct {
	Pull        PullStats
	PullErr     error
	Unreadable  int // copies in incoming/ that could not be read, or not removed (core prints the count)
	TempRemoved int // temp files a killed run left
	TempErr     error
	Turns       int
	TurnErrs    int
	PushErr     error
	SendErr     error
	PhasesOrder []string
}

// Run does one run, under the caller's lock: temp files of a killed run
// are removed, then pull and intake, the tenant turns, the push, the send
// phase, in this order, each bounded by the budget. A failing phase does
// not stop the later ones; a failing turn ends that turn only.
func Run(ctx context.Context, start time.Time, p Phases) Report {
	var r Report
	until := func(d time.Duration) (context.Context, context.CancelFunc) {
		return context.WithDeadline(ctx, start.Add(d))
	}

	// 0. Temp files a killed run left; the caller holds the lock.
	r.TempRemoved, r.TempErr = RemoveTemp(p.Intake.stateDir)

	// 1. Pull and intake; a failed pull is tried once more.
	r.PhasesOrder = append(r.PhasesOrder, "pull")
	pctx, cancel := until(PullUntil)
	st, err := p.Intake.Pull(pctx, p.Source)
	if err != nil && pctx.Err() == nil {
		rctx, rcancel := context.WithTimeout(pctx, pullRetry)
		var m PullStats
		m, err = p.Intake.Pull(rctx, p.Source)
		st.Added, st.Unusable, st.OverCap = st.Added+m.Added, st.Unusable+m.Unusable, st.OverCap+m.OverCap
		rcancel()
	}
	cancel()
	r.Pull, r.PullErr = st, err

	// 2. Tenant turns until second 30, each at most TurnLimit, each under
	// the marker of a killed run.
	r.PhasesOrder = append(r.PhasesOrder, "turns")
	waiting, unreadable, err := p.Intake.Waiting()
	r.Unreadable = unreadable
	if err != nil {
		r.TurnErrs++
	}
	m := newMarker(ctx, p.Intake.stateDir, TurnLimit)
	tctx, cancel := until(TurnsUntil)
	for _, t := range p.Order() {
		if tctx.Err() != nil {
			break // the rest waits for the next run
		}
		if p.Due != nil && !p.Due(t, waiting[t]) {
			continue
		}
		r.Turns++
		if err := m.Begin(t); err != nil {
			r.TurnErrs++ // without its marker a hang would not be caught: no turn
			continue
		}
		one, c := context.WithTimeoutCause(tctx, TurnLimit, ErrTurnDeadline)
		err := safeTurn(one, p.Turn, t, waiting[t])
		c()
		if err != nil {
			r.TurnErrs++
		}
		if err := m.End(); err != nil {
			r.TurnErrs++
		}
	}
	cancel()
	m.Stop()

	// 3. Push until second 45; Push stops at its first failed call.
	r.PhasesOrder = append(r.PhasesOrder, "push")
	pctx, cancel = until(PushUntil)
	if pctx.Err() == nil {
		r.PushErr = p.Push(pctx)
	} else {
		r.PushErr = errors.New("push skipped: past its deadline")
	}
	cancel()

	// 4. Send phase until second 55. No mail goes out if the push failed:
	// the api may not know the new request IDs yet (design 3.13).
	r.PhasesOrder = append(r.PhasesOrder, "send")
	if r.PushErr != nil {
		r.SendErr = errors.New("send skipped: push failed")
		return r
	}
	sctx, cancel := until(SendUntil)
	if sctx.Err() == nil {
		r.SendErr = p.Send(sctx)
	}
	cancel()
	return r
}

// marker keeps the "working on" marker of design 3.16: written before a
// tenant's turn, removed at its end; on a stop signal (ctx done) it is
// removed at once when no turn runs or the turn is younger than its limit.
// So only a run stopped while a turn was past its limit (the time limit, a
// crash, the OOM killer) leaves it. The send phase has none: a kill there
// holds nobody.
type marker struct {
	dir   string
	limit time.Duration // the turn deadline
	mu    sync.Mutex
	since time.Time // start of the running turn; zero when none
	done  chan struct{}
}

// newMarker watches ctx for a stop; limit is the turn's own limit. Call
// Stop when the phase ends.
func newMarker(ctx context.Context, dir string, limit time.Duration) *marker {
	m := &marker{dir: dir, limit: limit, done: make(chan struct{})}
	go func() {
		select {
		case <-ctx.Done():
			m.mu.Lock()
			if m.since.IsZero() || time.Since(m.since) < m.limit {
				_ = removeMarker(m.dir) // best effort: a marker left holds the tenant for at most an hour
			}
			m.mu.Unlock()
		case <-m.done:
		}
	}()
	return m
}

// Begin writes the marker before a tenant's work.
func (m *marker) Begin(tenant string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := writeMarker(m.dir, tenant); err != nil {
		return err
	}
	m.since = time.Now()
	return nil
}

// End removes it after the work.
func (m *marker) End() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.since = time.Time{}
	return removeMarker(m.dir)
}

// Stop ends the watch.
func (m *marker) Stop() { close(m.done) }

// safeTurn runs one turn and turns a panic into an error, so one tenant's
// broken data cannot stop the others (design 3.16).
func safeTurn(ctx context.Context, turn func(context.Context, string, []Pending) error, tenant string, es []Pending) (err error) {
	defer func() {
		if v := recover(); v != nil {
			err = fmt.Errorf("turn %s: panic", tenant)
		}
	}()
	return turn(ctx, tenant, es)
}
