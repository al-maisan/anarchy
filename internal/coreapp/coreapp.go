// SPDX-License-Identifier: AGPL-3.0-or-later

// Package coreapp puts one anarchy-core run together (design 3.5, 3.16):
// the run engine of internal/core with the booking state machine per
// tenant, the slot refresh, the push of each tenant's public data and the
// send phase. cmd/anarchy loads the config and credentials and calls Run.
package coreapp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"sort"
	"time"

	"github.com/al-maisan/anarchy/internal/booking"
	"github.com/al-maisan/anarchy/internal/caldav"
	"github.com/al-maisan/anarchy/internal/config"
	"github.com/al-maisan/anarchy/internal/core"
	"github.com/al-maisan/anarchy/internal/keys"
	"github.com/al-maisan/anarchy/internal/mail"
	"github.com/al-maisan/anarchy/internal/slotenc"
	"github.com/al-maisan/anarchy/internal/slots"
	"github.com/al-maisan/anarchy/internal/syncapi"
)

// sendShare is a tenant's share of the send phase per run (design 3.16); a
// mail in flight is not cut by it.
const sendShare = 5 * time.Second

// Pause reasons set here (design 3.18). config: the settings or the
// service password do not fit, the page is off and its entries wait.
// clock: core saw a clock step (design 3.13), every page is off until
// `anarchy resume --accept-clock`. quota: the tenant's request files reached
// the state quota (design 3.16), new requests stop, the rest goes on.
// manual: the operator's `anarchy tenant pause`, new bookings off until
// `anarchy tenant resume`.
// error: the tenant is on hold after a killed run (design 3.16).
const (
	PauseConfig = "config"
	PauseClock  = "clock"
	PauseQuota  = "quota"
	PauseManual = "manual"
	PauseHold   = "error"
)

// Failing tenants (design 3.16): the clock of slots that stay unrefreshed,
// and how often a tenant's "tenant failing" alert may repeat.
const (
	failingAfter = 6 * time.Hour
	failingEvery = 24 * time.Hour
)

// Limits are the global numbers of design 3.18 and 3.20.
type Limits struct {
	ConfirmDay, TotalDay int // the global mail budgets
	AddressDay           int // service-wide confirm mails per address per day
	// UnreadConfirmDay and UnreadTotalDay are what the global budgets count
	// for a tenant whose request files cannot be read (the [defaults]
	// numbers, or the tenant's own if higher): fail closed.
	UnreadConfirmDay, UnreadTotalDay int
	// TrustedProxy and ClientIPHeader turn on the api's per-IP limits
	// (design 3.1); they go to the api with every tenant's limits.
	TrustedProxy   bool
	ClientIPHeader string
}

// Sync is the sync API as a run needs it (syncapi.Client has it).
type Sync interface {
	core.Source
	PushSummary(ctx context.Context, p *syncapi.Public) ([]string, error)
	Push(ctx context.Context, p *syncapi.Public) error
}

// Tenant is one tenant of the run.
type Tenant struct {
	Name     string
	Err      error // the settings or the service password do not fit: page off, entries wait
	Settings config.Settings
	Book     booking.Tenant
	Cal      booking.Calendar
}

// App is one run's parts.
type App struct {
	StateDir string
	BaseURL  string // public_base_url without a trailing slash
	Host     string // public_host: the api answers only for it (design 3.15)
	IDDomain string
	Refresh  time.Duration     // slot refresh (design 3.20)
	Quota    int               // request files per tenant (core.state_quota)
	Retain   booking.Retention // the operator's times; Events comes from each tenant's keep_events
	Tenants  []*Tenant         // the active and deleting tenants of the tenant list, sorted by name
	Sync     Sync
	Relay    booking.Mailer
	DNS      mail.Resolver
	NoMail   *keys.NoMail
	Now      func() time.Time
	Boot     core.Boot // this run's boot, for the holds of killed runs
	NewID    func() (string, error)
	Log      io.Writer // counts and tenant labels only
	Limits   Limits
	// SMTPDownAfter is alerts.smtp_down_mails: sends in a row the relay
	// fails before "SMTP down" goes on (design 3.14).
	SMTPDownAfter int

	// BadFiles are the tenant files whose name is not a tenant name: no
	// page, not in the summary (#101). Untrusted file names: Run logs only
	// their count; anarchy check prints them escaped.
	BadFiles []string
	// Unlisted are the tenant files with a tenant name that is not in the
	// tenant list, Adding the tenants whose tenant add has not finished:
	// no page, not in the summary; Run logs only their counts.
	Unlisted, Adding []string

	intake *core.Intake
	shared *shared
	budget *booking.Budget // this run's mail budgets, set by the push
	order  []*Tenant
	pushed map[string]bool // tenants whose data the api holds as of this run's push
	clock  bool            // this run saw a clock step: it only tells the api
	held   map[string]bool // tenants on hold after a killed run
	states map[string]*tenantState
	cut    bool            // a calendar read was cut at its cap: no more turns in this run
	tried  map[string]bool // tenants that got a turn in this run
	run    runState        // run.json
}

// runState is run.json: the rotating start and "SMTP down".
type runState struct {
	Next int       `json:"next"`
	SMTP smtpState `json:"smtp"`
}

// readRun reads run.json; a missing file is the first run. A malformed one
// stops the run.
func readRun(dir string) (runState, error) {
	var st runState
	switch b, err := core.ReadRunState(dir); {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return st, err
	default:
		if json.Unmarshal(b, &st) != nil || st.Next < 0 || !st.SMTP.valid() {
			return st, errors.New("run.json is malformed")
		}
	}
	return st, nil
}

func (a *App) writeRun() error {
	b, err := json.Marshal(a.run)
	if err != nil {
		return err
	}
	return core.WriteRunState(a.StateDir, b)
}

// Run does one run (the caller holds core's lock).
func (a *App) Run(ctx context.Context) (core.Report, error) {
	if a.Quota < 1 || a.Retain.Requests <= 0 || a.Retain.Unconfirmed <= 0 || a.SMTPDownAfter < 1 {
		return core.Report{}, errors.New("state quota, retention times and the SMTP down count must be set")
	}
	if n := len(a.BadFiles); n > 0 {
		fmt.Fprintf(a.Log, "anarchy core: tenant files with a bad name: %d, no page (see anarchy check)\n", n)
	}
	if n := len(a.Unlisted); n > 0 {
		fmt.Fprintf(a.Log, "anarchy core: tenant files not in the tenant list: %d, no page (see anarchy check)\n", n)
	}
	if n := len(a.Adding); n > 0 {
		fmt.Fprintf(a.Log, "anarchy core: tenants whose tenant add has not finished: %d, no page (see anarchy check)\n", n)
	}
	a.cut, a.tried = false, map[string]bool{}
	if err := a.holds(); err != nil {
		return core.Report{}, err
	}
	ok, err := core.CheckClock(a.StateDir, a.Now())
	if err != nil {
		return core.Report{}, err
	}
	a.clock = !ok
	if !ok {
		// Nothing changes in such a run (design 3.13): no intake, no turns,
		// no clean-up, no mail; the api is told that every page is paused.
		fmt.Fprintf(a.Log, "anarchy core: alert clock_step: run `anarchy resume --accept-clock` after checking the clock\n")
		return core.Report{PhasesOrder: []string{"push"}, PushErr: a.push(ctx)}, nil
	}
	known := map[string]*Tenant{}
	for _, t := range a.Tenants {
		known[t.Name] = t
	}
	in, err := core.NewIntake(a.StateDir, func(n string) bool { return known[n] != nil }, a.Now)
	if err != nil {
		return core.Report{}, err
	}
	a.intake = in
	if err := in.PruneUnusable(); err != nil {
		fmt.Fprintf(a.Log, "anarchy core: unusable log not pruned\n")
	}
	if a.shared, err = loadShared(a.StateDir, a.NoMail, a.Limits.AddressDay, a.Now()); err != nil {
		return core.Report{}, err
	}
	if a.order, err = a.rotate(); err != nil {
		return core.Report{}, err
	}
	names := make([]string, len(a.order))
	for i, t := range a.order {
		names[i] = t.Name
	}
	rep := core.Run(ctx, a.Now(), core.Phases{
		Intake: in,
		Source: a.Sync,
		Order:  func() []string { return names },
		Due:    func(name string, es []core.Pending) bool { return a.due(known[name], es) },
		Turn: func(ctx context.Context, name string, es []core.Pending) error {
			err := a.marked(ctx, known[name], es)
			if err != nil {
				// The error may hold the tenant's name (a CalDAV URL): logs carry
				// labels and counts only (design 3.8, 3.14).
				fmt.Fprintf(a.Log, "anarchy core: %s: turn failed\n", a.NoMail.Label(name))
				if errors.Is(err, core.ErrOlderState) || errors.Is(err, core.ErrNewerState) { // e.g. a forgotten migrate (design 3.5)
					fmt.Fprintf(a.Log, "anarchy core: %s: alert state_version\n", a.NoMail.Label(name))
				}
			}
			return err
		},
		Push: func(ctx context.Context) error {
			a.missed() // after the turns, before the push carries the states
			return a.push(ctx)
		},
		Send: a.send,
	})
	return rep, nil
}

// holds turns the marker of a killed run into a hold of its tenant and
// finds the tenants on hold (design 3.16). A hold that cannot be read
// holds (fail closed).
func (a *App) holds() error {
	name, err := core.TakeMarker(a.StateDir, func(n string) error { return core.PutHold(a.StateDir, n, a.Boot) })
	switch {
	case errors.Is(err, core.ErrBadMarker):
		fmt.Fprintf(a.Log, "anarchy core: %v\n", err)
	case err != nil:
		return err
	case name != "":
		fmt.Fprintf(a.Log, "anarchy core: %s: alert tenant_hold: a killed run was working on it; nothing is done for it for 1 hour (boot time) or until a reboot\n", a.NoMail.Label(name))
	}
	a.held = map[string]bool{}
	for _, t := range a.Tenants {
		held, ended, err := core.Held(a.StateDir, t.Name, a.Boot)
		if err != nil {
			fmt.Fprintf(a.Log, "anarchy core: %s: hold record unreadable: held\n", a.label(t))
			held = true
		}
		if ended {
			fmt.Fprintf(a.Log, "anarchy core: %s: hold ended\n", a.label(t))
		}
		a.held[t.Name] = held
	}
	return nil
}

// rotate gives this run's order of the working tenants that are not on
// hold: a start that moves by one each run (design 3.16), kept in
// run.json; the tenants whose last read was cut come last, in the same
// rotation, so a cold calendar cannot end the reads of the others every
// time. It loads their states.
func (a *App) rotate() ([]*Tenant, error) {
	a.states = map[string]*tenantState{}
	var good, last []*Tenant
	for _, t := range a.Tenants {
		if t.Err != nil || a.held[t.Name] {
			continue
		}
		st, err := a.loadState(t)
		if err == nil {
			a.states[t.Name] = st
		}
		if err == nil && st.Last {
			last = append(last, t)
		} else {
			good = append(good, t) // a broken state: its turn reports it
		}
	}
	st, err := readRun(a.StateDir)
	if err != nil {
		return nil, err
	}
	a.run = st
	if len(good)+len(last) == 0 {
		return nil, nil
	}
	turn := func(ts []*Tenant) []*Tenant {
		if len(ts) == 0 {
			return nil
		}
		k := st.Next % len(ts)
		return append(append([]*Tenant{}, ts[k:]...), ts[:k]...)
	}
	out := append(turn(good), turn(last)...)
	a.run.Next = (st.Next + 1) % (len(good) + len(last))
	return out, a.writeRun()
}

// tenantState is core's own small state of a tenant (design 3.16: what
// must survive between the oneshot runs): the last slot refresh, its
// result and the hash of the last data push the api took.
type tenantState struct {
	RefreshedMS int64           `json:"refreshed_ms"`
	Slots       slotenc.Encoded `json:"slots"`
	Pause       string          `json:"pause,omitempty"`
	Quota       bool            `json:"quota,omitempty"`     // the request files reached the state quota
	GoneMass    bool            `json:"gone_mass,omitempty"` // a gone pass found too many (design 3.13); kept until accepted (#35)
	Manual      bool            `json:"manual,omitempty"`    // the operator's pause (anarchy tenant pause)
	Pushed      string          `json:"pushed,omitempty"`
	Limits      []string        `json:"limits,omitempty"` // pause reasons from the limits, as of the last push
	// The small marks of failing turns (design 3.16).
	WaitMS    int64 `json:"wait_ms,omitempty"`    // the last turn that failed so that it waits for the next slot refresh
	FailedMS  int64 `json:"failed_ms,omitempty"`  // the last failed turn since the last slot refresh; 0: none
	Last      bool  `json:"last,omitempty"`       // a read of it was cut: tried last until one works
	ClockMS   int64 `json:"clock_ms,omitempty"`   // start of the clock of unrefreshed slots; 0: off
	FailingMS int64 `json:"failing_ms,omitempty"` // the last "tenant failing" alert
}

// paused lists the pause reasons kept in the tenant's state, sorted; each
// reason has one source, so none appears twice.
func (st *tenantState) paused() []string {
	ps := slices.Clone(st.Limits)
	for _, p := range []struct {
		on     bool
		reason string
	}{{st.Pause != "", st.Pause}, {st.Quota, PauseQuota}, {st.GoneMass, booking.PauseGoneMass}, {st.Manual, PauseManual}} {
		if p.on {
			ps = append(ps, p.reason)
		}
	}
	sort.Strings(ps)
	return ps
}

func (a *App) loadState(t *Tenant) (*tenantState, error) {
	st := &tenantState{Slots: slotenc.Encode(nil, t.Book.Params.Slot)}
	b, err := core.ReadTenantState(a.StateDir, t.Name)
	if errors.Is(err, os.ErrNotExist) {
		return st, nil
	}
	if err != nil {
		return nil, err
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err := d.Decode(st); err != nil {
		return nil, fmt.Errorf("%s: core.json is malformed", a.label(t))
	}
	if _, err := st.Slots.Expand(); err != nil {
		return nil, fmt.Errorf("%s: core.json holds bad slots", a.label(t))
	}
	// A mark later than now (the clock was set back and the step accepted,
	// design 3.13) must not stop work or alerts until the clock catches
	// up: the refresh is due, a wait ends, an alert may come again; the
	// failure marks start now.
	now := a.Now().UnixMilli()
	for _, ms := range []*int64{&st.RefreshedMS, &st.WaitMS, &st.FailingMS} {
		if *ms > now {
			*ms = 0
		}
	}
	for _, ms := range []*int64{&st.FailedMS, &st.ClockMS} {
		if *ms > now {
			*ms = now
		}
	}
	return st, nil
}

// SetManual sets (on) or clears the operator's pause of a configured
// tenant whose settings load; the caller holds core's lock. It reports
// whether the state changed; the next run's push tells the api.
func (a *App) SetManual(name string, on bool) (bool, error) {
	i := slices.IndexFunc(a.Tenants, func(t *Tenant) bool { return t.Name == name })
	if i < 0 {
		return false, errors.New("not a configured tenant")
	}
	t := a.Tenants[i]
	if t.Err != nil {
		return false, fmt.Errorf("its settings do not load, fix them first: %w", t.Err)
	}
	st, err := a.loadState(t)
	if err != nil || st.Manual == on {
		return false, err
	}
	st.Manual = on
	return true, a.saveState(t, st)
}

func (a *App) saveState(t *Tenant, st *tenantState) error {
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	return core.WriteTenantState(a.StateDir, t.Name, b)
}

func (a *App) label(t *Tenant) string { return a.NoMail.Label(t.Name) }

func (a *App) store(t *Tenant) (*core.Store, error) { return core.OpenStore(a.StateDir, t.Name) }

// turn is one tenant's turn (design 3.16): when its slot refresh is due
// or entries wait. The booking machine first (requests in booking,
// cancelling and rescheduling are resumed before new work), then the slot
// refresh and the gone-event pass on its read; a booking, a cancel, a
// started or decided move and a move whose event was gone refresh at
// once, so the page drops or offers the slots.
//
// It returns the request files written or deleted and whether the slot
// data was written: the progress of design 3.16.
func (a *App) turn(ctx context.Context, t *Tenant, st *tenantState, es []core.Pending) (writes int, refreshed bool, err error) {
	now := a.Now()
	due := now.Sub(time.UnixMilli(st.RefreshedMS)) >= a.Refresh
	if !due && len(es) == 0 {
		return 0, false, nil
	}
	store, err := a.store(t)
	if err != nil {
		return 0, false, err
	}
	defer func() { writes = store.Writes() }()
	return 0, false, a.turnOn(ctx, t, st, store, es, due, &refreshed)
}

func (a *App) turnOn(ctx context.Context, t *Tenant, st *tenantState, store *core.Store, es []core.Pending, due bool, refreshed *bool) error {
	var err error
	if es, err = a.quota(t, store, es); err != nil {
		return err
	}
	// New bookings stop under any pause reason, moves under those that
	// also hide the slots (design 3.18).
	paused := st.paused()
	// The share cap at confirm needs the slot list of the last refresh;
	// without one (a paused refresh, a broken list) it is not checked
	// there; the push checks it at the next good refresh.
	var free []string // nil: no slot list
	if st.Pause == "" {
		free, _ = st.Slots.Expand() // nil when broken
	}
	m := booking.Machine{T: t.Book, Store: store, Cal: t.Cal, Now: a.Now, NewID: a.NewID, Done: a.intake.Done,
		Off: len(paused) > 0, NoMove: !syncapi.Moves(paused), Free: free, Guard: a.shared}
	rep, err := m.Turn(ctx, es)
	for _, al := range rep.Alerts {
		fmt.Fprintf(a.Log, "anarchy core: %s: alert %s\n", a.label(t), al)
	}
	if err != nil {
		return err
	}
	full, err := a.full(store)
	if err != nil {
		return err
	}
	if !due && rep.Booked+rep.Cancelled+rep.Moving+rep.Moved+rep.Unmoved+rep.Gone == 0 {
		if full != st.Quota {
			st.Quota = full
			return a.saveState(t, st)
		}
		return nil
	}
	held, err := booking.Held(store)
	if err != nil {
		return err
	}
	enc, seen, pause, err := slots.Refresh(ctx, t.Cal, t.Book.Busy, t.Book.Bookings, t.Book.Params, a.Now(), held)
	switch {
	case pause != "": // the server did not expand: no slots, page paused (design 3.5 step 1)
		fmt.Fprintf(a.Log, "anarchy core: %s: alert %s\n", a.label(t), pause)
	case err != nil:
		return err // the page goes stale; tried again next run
	}
	st.RefreshedMS, st.Slots, st.Pause, st.Quota = a.Now().UnixMilli(), enc, pause, full
	st.Last, st.ClockMS, st.FailedMS, st.WaitMS = false, 0, 0, 0 // a read of it worked; its slots are fresh
	if err := a.saveState(t, st); err != nil {
		return err
	}
	*refreshed = true
	if err := a.gone(ctx, t, &m, st, seen); err != nil {
		return err
	}
	if !due {
		return nil
	}
	return a.retain(ctx, t, store, st)
}

// due reports whether a tenant gets a turn (design 3.16): when its slot
// refresh is due or entries wait. Never while its settings do not load,
// while it is on hold, or after a read in this run was cut (the cold cache
// rule). After a failed turn that waits, entries wait for the next slot
// refresh too.
func (a *App) due(t *Tenant, es []core.Pending) bool {
	if t == nil || t.Err != nil || a.held[t.Name] || a.cut {
		return false
	}
	st := a.states[t.Name]
	if st == nil {
		return true // its state does not load: the turn reports it
	}
	if a.Now().Sub(time.UnixMilli(max(st.RefreshedMS, st.WaitMS))) >= a.Refresh {
		return true
	}
	return len(es) > 0 && st.WaitMS == 0
}

var errPanic = errors.New("panic")

// marked runs one turn and keeps the marks of design 3.16. A parse error,
// a cap, a panic, a call cut at its cap and a deadline hit without
// progress end the turn, which then waits for the next slot refresh; a cut
// also ends the run's reads and puts the tenant last. A turn that ran out
// of time after progress, or that the end of the turns phase or a stop
// cut short, is no error: it goes on in the next run. Any other error
// (Radicale down, a state file) is tried again in the next run. The clock
// of unrefreshed slots starts at a failed turn when another tenant's slots
// were refreshed before this tenant's next failed turn: so it starts at
// the first failed turn of a tenant that fails alone, and never in an
// outage that every tenant shares.
func (a *App) marked(ctx context.Context, t *Tenant, es []core.Pending) (err error) {
	a.tried[t.Name] = true
	st := a.states[t.Name]
	if st == nil {
		_, err := a.loadState(t)
		return err
	}
	var writes int
	var refreshed bool
	func() {
		defer func() {
			if v := recover(); v != nil {
				err = errPanic
			}
		}()
		writes, refreshed, err = a.turn(ctx, t, st, es)
	}()
	if err == nil {
		return nil
	}
	cut, data := errors.Is(err, caldav.ErrCut), errors.Is(err, caldav.ErrData) || errors.Is(err, errPanic)
	late := ctx.Err() != nil && !cut
	switch {
	case late && (writes > 0 || refreshed):
		return nil // progress: it resumes from the recorded state
	case late && !errors.Is(context.Cause(ctx), core.ErrTurnDeadline):
		return nil // not its own deadline: the phase ended or a stop came
	}
	if cut || data || late {
		st.WaitMS = a.Now().UnixMilli()
	}
	if cut {
		a.cut, st.Last = true, true
	}
	a.failed(t, st, data)
	if serr := a.saveState(t, st); serr != nil {
		return errors.Join(err, serr)
	}
	return err
}

// failed keeps the clock of unrefreshed slots at a try that did not
// refresh the tenant's slots (a failed turn, or a due turn that did not
// run) and raises "tenant failing" (at most once a day) for broken data
// or a panic, or after 6 hours on the clock.
func (a *App) failed(t *Tenant, st *tenantState, data bool) {
	now := a.Now().UnixMilli()
	if st.ClockMS == 0 && st.FailedMS != 0 && a.refreshedSince(t.Name, st.FailedMS) {
		st.ClockMS = st.FailedMS
	}
	st.FailedMS = now
	why := ""
	switch {
	case data:
		why = "its calendar data breaks a rule, or a panic"
	case st.ClockMS != 0 && now-st.ClockMS >= failingAfter.Milliseconds():
		why = "slots unrefreshed for 6 hours"
	}
	if why != "" {
		a.failing(t, st, why)
	}
}

// failing raises "tenant failing" for why, at most once in 24 hours; it
// reports whether it did (st changed).
func (a *App) failing(t *Tenant, st *tenantState, why string) bool {
	now := a.Now().UnixMilli()
	if now-st.FailingMS < failingEvery.Milliseconds() {
		return false
	}
	st.FailingMS = now
	fmt.Fprintf(a.Log, "anarchy core: %s: alert tenant_failing: %s\n", a.label(t), why)
	return true
}

// missed runs the clock for the tenants whose slot refresh was due but
// that got no turn in this run (after a cut, or the turns phase ended
// first): a tenant that never gets its turn is failing too, whatever the
// cause (design 3.16).
func (a *App) missed() {
	for _, t := range a.order {
		st := a.states[t.Name]
		if st == nil || a.tried[t.Name] || a.Now().Sub(time.UnixMilli(max(st.RefreshedMS, st.WaitMS))) < a.Refresh {
			continue
		}
		a.failed(t, st, false)
		if err := a.saveState(t, st); err != nil {
			fmt.Fprintf(a.Log, "anarchy core: %s: state unreadable\n", a.label(t))
		}
	}
}

// refreshedSince reports whether another tenant's slots were refreshed
// after ms.
func (a *App) refreshedSince(name string, ms int64) bool {
	for n, st := range a.states {
		if n != name && st.RefreshedMS > ms {
			return true
		}
	}
	return false
}

// gone runs the gone-event pass (design 3.13) on the refresh's read of the
// bookings; none without a clean read, or while gone_mass waits for the
// operator. A mass gone sets gone_mass.
func (a *App) gone(ctx context.Context, t *Tenant, m *booking.Machine, st *tenantState, seen map[string]bool) error {
	if seen == nil || st.GoneMass {
		return nil
	}
	gr, mass, err := m.Gone(ctx, seen)
	for _, al := range gr.Alerts {
		if al == booking.PauseGoneMass {
			al += ": " + goneMassClear
		}
		fmt.Fprintf(a.Log, "anarchy core: %s: alert %s\n", a.label(t), al)
	}
	if err != nil || mass == "" {
		return err
	}
	st.GoneMass = true
	return a.saveState(t, st)
}

// quota keeps a tenant's request files within the state quota (design
// 3.16): book entries beyond the room left are dropped and counted (its
// page is off for new bookings, so these are only the ones in flight);
// every other entry goes on, so booked requests still change state. A
// dropped entry does not wait: it would hold a place in incoming/ that the
// tenant's confirms need.
func (a *App) quota(t *Tenant, store *core.Store, es []core.Pending) ([]core.Pending, error) {
	ids, err := store.IDs()
	if err != nil {
		return nil, err
	}
	room, dropped := a.Quota-len(ids), 0
	var keep []core.Pending
	for _, p := range es {
		if p.Entry.Type == syncapi.TypeBook {
			if room <= 0 {
				if err := a.intake.Done(p.Hash); err != nil {
					return nil, err
				}
				dropped++
				continue
			}
			room--
		}
		keep = append(keep, p)
	}
	if dropped > 0 {
		fmt.Fprintf(a.Log, "anarchy core: %s: %d book entries dropped: quota\n", a.label(t), dropped)
	}
	return keep, nil
}

// full reports whether the tenant's request files fill the quota.
func (a *App) full(store *core.Store) (bool, error) {
	ids, err := store.IDs()
	return len(ids) >= a.Quota, err
}

// retain is the clean-up (design 3.5 step 7) at the slot refresh, after
// the slot data is written; a clean-up that frees room clears the quota
// pause at once.
func (a *App) retain(ctx context.Context, t *Tenant, store *core.Store, st *tenantState) error {
	ret := a.Retain
	ret.Events = t.Settings.KeepEvents.D()
	rep, err := booking.Retain(ctx, &t.Book, store, t.Cal, a.Now(), ret)
	if rep.States+rep.Events > 0 {
		fmt.Fprintf(a.Log, "anarchy core: %s: deleted %d request files, %d events\n", a.label(t), rep.States, rep.Events)
	}
	for _, al := range rep.Alerts {
		fmt.Fprintf(a.Log, "anarchy core: %s: alert %s\n", a.label(t), al)
	}
	if err != nil {
		return err
	}
	full, err := a.full(store)
	if err != nil || full == st.Quota {
		return err
	}
	st.Quota = full
	return a.saveState(t, st)
}

// goneMassClear is the step the gone_mass alert names, until `anarchy
// gone --apply` exists (#35); examples/README.md has the commands.
const goneMassClear = `restore the missing events, then remove "gone_mass" from tenants/<name>/core.json in the state directory as anarchy-core with core's lock held, see examples/README.md`

// publicConfig is what the pages read from GET /api/<name>/config
// (design 3.2, web/README.md).
type publicConfig struct {
	Title       string `json:"title"`
	DisplayName string `json:"display_name"`
	TimeZone    string `json:"time_zone"`
	PrivacyHost string `json:"privacy_host"`
	KeepDays    int    `json:"keep_days"`
}

// push sends the summary, then the data of each tenant whose data changed
// or that the api does not hold (after its restart). It stops at the first
// failed call (design 3.16).
func (a *App) push(ctx context.Context) error {
	sum := &syncapi.Public{Kind: "summary", CoreTime: a.Now().UnixMilli(), Host: a.Host, Tenants: []syncapi.TenantState{}}
	states := map[*Tenant]*tenantState{}
	sums := map[*Tenant]booking.Summary{}
	if a.clock { // a run that changes nothing (design 3.13): no budget, no new reasons
		a.budget = nil
		a.loadStates(states)
	} else if err := a.newBudget(states, sums); err != nil {
		return err
	}
	for _, t := range a.Tenants {
		ts := syncapi.TenantState{Name: t.Name, Paused: []string{}}
		if a.clock {
			ts.Paused = append(ts.Paused, PauseClock)
		}
		if a.held[t.Name] {
			ts.Paused = append(ts.Paused, PauseHold)
		}
		st := states[t]
		if st != nil && !a.clock {
			if err := a.limits(t, st, sums[t]); err != nil {
				fmt.Fprintf(a.Log, "anarchy core: %s: state unreadable\n", a.label(t))
				delete(states, t)
				st = nil
			}
		}
		switch {
		case t.Err != nil:
			ts.Paused = append(ts.Paused, PauseConfig)
		case st != nil:
			ts.GeneratedAt = st.RefreshedMS
			ts.Paused = append(ts.Paused, st.paused()...)
		}
		sum.Tenants = append(sum.Tenants, ts)
	}
	a.pushed = map[string]bool{}
	noData, err := a.Sync.PushSummary(ctx, sum)
	if err != nil || a.clock {
		return err
	}
	missing := map[string]bool{}
	for _, n := range noData {
		missing[n] = true
	}
	for _, t := range a.Tenants {
		st := states[t]
		if st == nil {
			continue
		}
		p, err := a.tenantData(t, st)
		if err != nil {
			fmt.Fprintf(a.Log, "anarchy core: %s: state unreadable\n", a.label(t))
			continue
		}
		b, err := json.Marshal(p)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(b)
		h := hex.EncodeToString(sum[:])
		if h == st.Pushed && !missing[t.Name] {
			a.pushed[t.Name] = true
			continue
		}
		if err := a.Sync.Push(ctx, p); err != nil {
			return err
		}
		a.pushed[t.Name] = true
		st.Pushed = h
		if err := a.saveState(t, st); err != nil {
			return err
		}
	}
	return nil
}

// loadStates loads the states of the tenants that are on, for a push that
// changes nothing.
func (a *App) loadStates(states map[*Tenant]*tenantState) {
	for _, t := range a.Tenants {
		if t.Err != nil {
			continue
		}
		if st, err := a.loadState(t); err != nil {
			fmt.Fprintf(a.Log, "anarchy core: %s: state unreadable\n", a.label(t))
		} else {
			states[t] = st
		}
	}
}

// newBudget builds the run's mail budgets (design 3.18) and the states of
// the tenants that may send. The global budgets count the request files of
// every tenant directory: also of a tenant that is off or no longer
// configured. One tenant's broken state must not stop the others (design
// 3.16): it gets no data push and goes stale; if its request files cannot
// be read, the global budgets count it as a full day.
func (a *App) newBudget(states map[*Tenant]*tenantState, sums map[*Tenant]booking.Summary) error {
	a.budget = booking.NewBudget(a.Limits.ConfirmDay, a.Limits.TotalDay)
	names, err := core.RequestDirs(a.StateDir)
	if err != nil {
		return err
	}
	dirs := map[string]bool{}
	for _, n := range names {
		dirs[n] = true
	}
	for _, t := range a.Tenants {
		known := dirs[t.Name]
		delete(dirs, t.Name)
		if t.Err != nil && !known {
			continue // no request files (its name may not even be a tenant name)
		}
		s, err := a.summarize(t.Name)
		if err != nil {
			fmt.Fprintf(a.Log, "anarchy core: %s: state unreadable\n", a.label(t))
			a.budget.AddGlobal(a.unread(t))
			continue
		}
		var st *tenantState
		if t.Err == nil {
			if st, err = a.loadState(t); err != nil {
				fmt.Fprintf(a.Log, "anarchy core: %s: state unreadable\n", a.label(t))
			}
		}
		if st == nil {
			a.budget.AddGlobal(s)
			continue
		}
		states[t], sums[t] = st, s
		a.budget.Add(t.Name, t.Settings.ConfirmMailsDay, t.Settings.MailsDay, s)
	}
	for _, n := range names {
		if !dirs[n] {
			continue
		}
		s, err := a.summarize(n)
		if err != nil {
			fmt.Fprintf(a.Log, "anarchy core: %s: state unreadable\n", a.NoMail.Label(n))
			s = a.unread(nil)
		}
		a.budget.AddGlobal(s)
	}
	return nil
}

// unread is what the global budgets count for a tenant whose request
// files cannot be read: a full day (t is nil for one not configured).
func (a *App) unread(t *Tenant) booking.Summary {
	s := booking.Summary{ConfirmMails: a.Limits.UnreadConfirmDay, Mails: a.Limits.UnreadTotalDay}
	if t != nil && t.Err == nil {
		s.ConfirmMails = max(s.ConfirmMails, t.Settings.ConfirmMailsDay)
		s.Mails = max(s.Mails, t.Settings.MailsDay)
	}
	return s
}

func (a *App) summarize(name string) (booking.Summary, error) {
	store, err := core.OpenStore(a.StateDir, name)
	if err != nil {
		return booking.Summary{}, err
	}
	return booking.Summarize(store, a.Now())
}

// limits sets a tenant's pause reasons from the limits (design 3.18):
// each is set while its cap is reached and cleared on its own when it is
// not. A newly set reason is an alert.
func (a *App) limits(t *Tenant, st *tenantState, s booking.Summary) error {
	rs := a.budget.Reasons(t.Name)
	free, err := st.Slots.Expand()
	if err != nil {
		return err
	}
	if booking.BookingsCapped(s, free, t.Book.Caps) {
		rs = append(rs, "bookings_cap")
	}
	sort.Strings(rs)
	was := map[string]bool{}
	for _, r := range st.Limits {
		was[r] = true
	}
	for _, r := range rs {
		if !was[r] {
			fmt.Fprintf(a.Log, "anarchy core: %s: alert %s\n", a.label(t), r)
		}
	}
	if slices.Equal(rs, st.Limits) {
		return nil
	}
	st.Limits = rs
	return a.saveState(t, st)
}

// tenantData is one tenant's data push: the slots, the public config, the
// api-only limits (design 3.12) and the request IDs that may still get a
// confirm.
func (a *App) tenantData(t *Tenant, st *tenantState) (*syncapi.Public, error) {
	s := &t.Settings
	data, err := json.Marshal(struct {
		Slots  slotenc.Encoded `json:"slots"`
		Config publicConfig    `json:"config"`
	}{st.Slots, publicConfig{Title: s.Title, DisplayName: s.DisplayName, TimeZone: s.TimeZone, PrivacyHost: s.PrivacyHost, KeepDays: a.keepDays(t)}})
	if err != nil {
		return nil, err
	}
	store, err := a.store(t)
	if err != nil {
		return nil, err
	}
	ids, err := booking.Known(store, a.Now(), t.Book.ConfirmLifetime, syncapi.MaxKnownIDs)
	if err != nil {
		return nil, err
	}
	limits, err := json.Marshal(syncapi.Limits{Rates: s.Rates(), TrustedProxy: a.Limits.TrustedProxy, ClientIPHeader: a.Limits.ClientIPHeader})
	if err != nil {
		return nil, err
	}
	return &syncapi.Public{Kind: "tenant", Name: t.Name, Data: data, Limits: limits, KnownIDs: ids}, nil
}

// keepDays is what the privacy note says (design 3.8): the days after the
// meeting until the request state and the booking event are deleted. The
// event goes no later than the state (booking.Retain). A tenant that keeps
// its events (keep_events = 0) gets 0: the page then names no time.
func (a *App) keepDays(t *Tenant) int {
	if t.Settings.KeepEvents.D() == 0 {
		return 0
	}
	const day = 24 * time.Hour
	return int((a.Retain.Requests + day - 1) / day)
}

// send is the send phase: the tenants in this run's order (none on hold),
// each up to its share. A relay that refuses the session ends the phase;
// while "SMTP down" is on only one test mail goes out (watch). No marker:
// a send phase cut by a kill holds nobody (design 3.16), as a hang there is
// the relay's, and each mail has its own limit. The day's service-wide
// address counts and "SMTP down" are written at its end.
func (a *App) send(ctx context.Context) (err error) {
	w := &watch{st: &a.run.SMTP, after: a.SMTPDownAfter, log: a.Log}
	defer func() {
		if ferr := a.shared.flush(); err == nil {
			err = ferr
		}
		if w.changed {
			if werr := a.writeRun(); err == nil {
				err = werr
			}
		}
	}()
	var first error
	for _, t := range a.order {
		if ctx.Err() != nil || w.Blocked(a.Now()) {
			break
		}
		if !a.pushed[t.Name] {
			continue // the api may not know this tenant's request IDs (design 3.13)
		}
		store, err := a.store(t)
		if err != nil {
			return err
		}
		reply := t.Settings.ReplyTo
		if reply == "" {
			reply = t.Book.Sender
		}
		o := booking.Outbox{T: t.Book, Notice: t.Settings.NoticeAddress, ReplyTo: reply, BaseURL: a.BaseURL,
			IDDomain: a.IDDomain, NoMail: a.NoMail, Store: store, Relay: a.Relay, DNS: a.DNS, Now: a.Now,
			Budget: a.budget, Guard: a.shared, Watch: w}
		rep, err := o.Send(ctx, a.Now().Add(sendShare))
		if rep.Sent+rep.Unknown+rep.Ended+rep.Waiting > 0 {
			fmt.Fprintf(a.Log, "anarchy core: %s: mails sent %d, unknown %d, ended %d (never-mail %d, past %d, stale %d, address cap %d), over budget %d\n",
				a.label(t), rep.Sent, rep.Unknown, rep.Ended, rep.NoMail, rep.Past, rep.Stale, rep.AddressCap, rep.Waiting)
		}
		for _, al := range rep.Alerts {
			fmt.Fprintf(a.Log, "anarchy core: %s: alert %s\n", a.label(t), al)
		}
		if st := a.states[t.Name]; rep.Panics > 0 && st != nil {
			// A panic while one of its mails was built counts against the
			// tenant (design 3.16); it is no failed turn, so no clock.
			if a.failing(t, st, "a panic while one of its mails was built") {
				if serr := a.saveState(t, st); serr != nil && first == nil {
					first = fmt.Errorf("%s: state: %w", a.label(t), serr)
				}
			}
		}
		if errors.Is(err, booking.ErrRelay) {
			return err
		}
		if err != nil && first == nil {
			first = fmt.Errorf("%s: %w", a.label(t), err)
		}
	}
	return first
}

// Sorted sorts tenants by name (Run expects them sorted).
func Sorted(ts []*Tenant) []*Tenant {
	sort.Slice(ts, func(i, j int) bool { return ts[i].Name < ts[j].Name })
	return ts
}
