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
	"sort"
	"time"

	"github.com/al-maisan/anarchy/internal/booking"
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

// PauseConfig is the pause reason of a tenant whose settings or service
// password do not fit (design 3.18): its page is off, its entries wait.
const PauseConfig = "config"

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
	IDDomain string
	Refresh  time.Duration // slot refresh (design 3.20)
	Tenants  []*Tenant     // every tenant file, sorted by name
	Sync     Sync
	Relay    booking.Mailer
	DNS      mail.Resolver
	NoMail   *keys.NoMail
	Now      func() time.Time
	NewID    func() (string, error)
	Log      io.Writer // counts and tenant labels only

	intake *core.Intake
	order  []*Tenant
	pushed map[string]bool // tenants whose data the api holds as of this run's push
}

// Run does one run (the caller holds core's lock).
func (a *App) Run(ctx context.Context) (core.Report, error) {
	known := map[string]*Tenant{}
	for _, t := range a.Tenants {
		known[t.Name] = t
	}
	in, err := core.NewIntake(a.StateDir, func(n string) bool { return known[n] != nil }, a.Now)
	if err != nil {
		return core.Report{}, err
	}
	a.intake = in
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
		Turn: func(ctx context.Context, name string, es []core.Pending) error {
			err := a.turn(ctx, known[name], es)
			if err != nil {
				// The error may hold the tenant's name (a CalDAV URL): logs carry
				// labels and counts only (design 3.8, 3.14).
				fmt.Fprintf(a.Log, "anarchy core: %s: turn failed\n", a.NoMail.Label(name))
			}
			return err
		},
		Push: a.push,
		Send: a.send,
	})
	return rep, nil
}

// rotate gives this run's order of the working tenants: a start that moves
// by one each run (design 3.16), kept in run.json.
func (a *App) rotate() ([]*Tenant, error) {
	var good []*Tenant
	for _, t := range a.Tenants {
		if t.Err == nil {
			good = append(good, t)
		}
	}
	var st struct {
		Next int `json:"next"`
	}
	switch b, err := core.ReadRunState(a.StateDir); {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return nil, err
	default:
		if json.Unmarshal(b, &st) != nil || st.Next < 0 {
			return nil, errors.New("run.json is malformed")
		}
	}
	if len(good) == 0 {
		return nil, nil
	}
	k := st.Next % len(good)
	out := append(append([]*Tenant{}, good[k:]...), good[:k]...)
	st.Next = (k + 1) % len(good)
	b, _ := json.Marshal(st)
	return out, core.WriteRunState(a.StateDir, b)
}

// tenantState is core's own small state of a tenant (design 3.16: what
// must survive between the oneshot runs): the last slot refresh, its
// result and the hash of the last data push the api took.
type tenantState struct {
	RefreshedMS int64           `json:"refreshed_ms"`
	Slots       slotenc.Encoded `json:"slots"`
	Pause       string          `json:"pause,omitempty"`
	Pushed      string          `json:"pushed,omitempty"`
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
	return st, nil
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
// or entries wait. The booking machine first (requests in booking are
// resumed before new work), then the slot refresh; a booking refreshes at
// once, so the page drops the slot.
func (a *App) turn(ctx context.Context, t *Tenant, es []core.Pending) error {
	if t == nil || t.Err != nil {
		return nil // page off: its entries wait
	}
	st, err := a.loadState(t)
	if err != nil {
		return err
	}
	now := a.Now()
	due := now.Sub(time.UnixMilli(st.RefreshedMS)) >= a.Refresh
	if !due && len(es) == 0 {
		return nil
	}
	store, err := a.store(t)
	if err != nil {
		return err
	}
	m := booking.Machine{T: t.Book, Store: store, Cal: t.Cal, Now: a.Now, NewID: a.NewID, Done: a.intake.Done}
	rep, err := m.Turn(ctx, es)
	for _, al := range rep.Alerts {
		fmt.Fprintf(a.Log, "anarchy core: %s: alert %s\n", a.label(t), al)
	}
	if err != nil {
		return err
	}
	if !due && rep.Booked == 0 {
		return nil
	}
	enc, pause, err := slots.Refresh(ctx, t.Cal, t.Book.Busy, t.Book.Bookings, t.Book.Params, a.Now())
	switch {
	case pause != "": // the server did not expand: no slots, page paused (design 3.5 step 1)
		fmt.Fprintf(a.Log, "anarchy core: %s: alert %s\n", a.label(t), pause)
	case err != nil:
		return err // the page goes stale; tried again next run
	}
	st.RefreshedMS, st.Slots, st.Pause = a.Now().UnixMilli(), enc, pause
	return a.saveState(t, st)
}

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
	sum := &syncapi.Public{Kind: "summary", CoreTime: a.Now().UnixMilli(), Tenants: []syncapi.TenantState{}}
	states := map[*Tenant]*tenantState{}
	for _, t := range a.Tenants {
		ts := syncapi.TenantState{Name: t.Name, Paused: []string{}}
		if t.Err != nil {
			ts.Paused = append(ts.Paused, PauseConfig)
		} else {
			// One tenant's broken state must not stop the push of the others
			// (design 3.16): it gets no data push and goes stale.
			if st, err := a.loadState(t); err != nil {
				fmt.Fprintf(a.Log, "anarchy core: %s: state unreadable\n", a.label(t))
			} else {
				states[t] = st
				ts.GeneratedAt = st.RefreshedMS
				if st.Pause != "" {
					ts.Paused = append(ts.Paused, st.Pause)
				}
			}
		}
		sum.Tenants = append(sum.Tenants, ts)
	}
	a.pushed = map[string]bool{}
	noData, err := a.Sync.PushSummary(ctx, sum)
	if err != nil {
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

// tenantData is one tenant's data push: the slots, the public config and
// the request IDs that may still get a confirm.
func (a *App) tenantData(t *Tenant, st *tenantState) (*syncapi.Public, error) {
	s := &t.Settings
	data, err := json.Marshal(struct {
		Slots  slotenc.Encoded `json:"slots"`
		Config publicConfig    `json:"config"`
	}{st.Slots, publicConfig{Title: s.Title, DisplayName: s.DisplayName, TimeZone: s.TimeZone, PrivacyHost: s.PrivacyHost}})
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
	return &syncapi.Public{Kind: "tenant", Name: t.Name, Data: data, Limits: json.RawMessage(`{}`), KnownIDs: ids}, nil
}

// send is the send phase: the tenants in this run's order, each up to its
// share. A relay that refuses the session ends the phase.
func (a *App) send(ctx context.Context) error {
	var first error
	for _, t := range a.order {
		if ctx.Err() != nil {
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
			IDDomain: a.IDDomain, NoMail: a.NoMail, Store: store, Relay: a.Relay, DNS: a.DNS, Now: a.Now}
		rep, err := o.Send(ctx, a.Now().Add(sendShare))
		if rep.Sent+rep.Unknown+rep.Ended > 0 {
			fmt.Fprintf(a.Log, "anarchy core: %s: mails sent %d, unknown %d, ended %d\n", a.label(t), rep.Sent, rep.Unknown, rep.Ended)
		}
		for _, al := range rep.Alerts {
			fmt.Fprintf(a.Log, "anarchy core: %s: alert %s\n", a.label(t), al)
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
