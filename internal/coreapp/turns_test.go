// SPDX-License-Identifier: AGPL-3.0-or-later

package coreapp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/al-maisan/anarchy/internal/caldav"
	"github.com/al-maisan/anarchy/internal/core"
	"github.com/al-maisan/anarchy/internal/syncapi"
)

const bootA, bootB = "0123456789abcdef0123456789abcdef", "fedcba9876543210fedcba9876543210"

// own is a turn context that its own deadline ends.
func own() (context.Context, context.CancelFunc) {
	return context.WithTimeoutCause(context.Background(), 100*time.Millisecond, core.ErrTurnDeadline)
}

// turnsRig is the rig with anna and a second tenant ben, the log kept.
func turnsRig(t *testing.T) (*rig, *Tenant, *bytes.Buffer) {
	t.Helper()
	g := newRig(t)
	g.app.Tenants = g.app.Tenants[:1] // without the broken one
	ben := g.addTenant("ben-222222")
	var log bytes.Buffer
	g.app.Log = &log
	return g, ben, &log
}

func (g *rig) state(t *testing.T, tn *Tenant) *tenantState {
	t.Helper()
	st, err := g.app.loadState(tn)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func (g *rig) runOnce(t *testing.T) core.Report {
	t.Helper()
	rep, err := g.app.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return rep
}

func generated(t *testing.T, g *rig, name string) int64 {
	t.Helper()
	st, _, ok := g.api.Tenant(name)
	if !ok {
		t.Fatalf("%s not in the api", name)
	}
	return st.GeneratedAt
}

// A broken event in A's calendar (an answer that breaks a parse rule):
// B is served in the same run; A fails, raises one "tenant failing" alert
// without its name, waits for its next slot refresh even with entries
// waiting, goes stale, and recovers by itself once the data is fixed.
func TestBrokenEventIsolated(t *testing.T) {
	g, ben, log := turnsRig(t)
	anna := g.app.Tenants[0]
	g.run(t)
	annaGen := generated(t, g, anna.Name)
	g.cal.err = fmt.Errorf("caldav: bad event: %w", caldav.ErrData)
	g.now = g.now.Add(g.app.Refresh)
	if rep := g.runOnce(t); rep.TurnErrs != 1 || rep.Turns != 2 {
		t.Fatalf("run: %+v", rep)
	}
	if generated(t, g, ben.Name) != g.now.UnixMilli() {
		t.Error("B was not served in the same run")
	}
	if generated(t, g, anna.Name) != annaGen {
		t.Error("A's slots moved without a refresh")
	}
	label := g.app.NoMail.Label(anna.Name)
	if n := strings.Count(log.String(), label+": alert tenant_failing:"); n != 1 || strings.Contains(log.String(), anna.Name) {
		t.Fatalf("%d alerts:\n%s", n, log)
	}
	if st := g.state(t, anna); st.WaitMS != g.now.UnixMilli() || st.Last {
		t.Errorf("marks: %+v", st)
	}
	// An entry waits; A gets no turn before its next slot refresh.
	nonce, _ := syncapi.NewNonce()
	if err := g.api.Add(&syncapi.Entry{Type: syncapi.TypeConfirm, Tenant: anna.Name, Nonce: nonce, Token: formOnlyToken()}); err != nil {
		t.Fatal(err)
	}
	reads := g.cal.reads
	g.now = g.now.Add(g.app.Refresh - time.Second)
	if rep := g.runOnce(t); rep.TurnErrs != 0 || g.cal.reads != reads {
		t.Errorf("before the next refresh: %+v, reads %d → %d", rep, reads, g.cal.reads)
	}
	g.now = g.now.Add(time.Second)
	if rep := g.runOnce(t); rep.TurnErrs != 1 || g.cal.reads == reads {
		t.Errorf("at the next refresh: %+v", rep)
	}
	if n := strings.Count(log.String(), "alert tenant_failing"); n != 1 {
		t.Errorf("the alert repeated within a day: %d", n)
	}
	g.cal.err = nil
	g.now = g.now.Add(g.app.Refresh)
	g.run(t)
	if generated(t, g, anna.Name) != g.now.UnixMilli() {
		t.Error("A did not recover")
	}
	if st := g.state(t, anna); st.ClockMS != 0 || st.Last {
		t.Errorf("marks after the recovery: %+v", st)
	}
}

// A panic in a turn counts like broken data.
func TestPanicFails(t *testing.T) {
	g, ben, log := turnsRig(t)
	g.cal.panics = true
	if rep := g.runOnce(t); rep.TurnErrs != 1 || rep.Turns != 2 {
		t.Fatalf("run: %+v", rep)
	}
	if !strings.Contains(log.String(), "alert tenant_failing") || g.state(t, g.app.Tenants[0]).WaitMS == 0 || generated(t, g, ben.Name) == 0 {
		t.Errorf("panic:\n%s", log)
	}
}

// A run killed while it was on A (the marker left) puts only A on hold:
// no turn, no mail, the page paused with "error", one alert without the
// name. The hold ends after one hour of the same boot, whatever the wall
// clock does, and at once after a reboot.
func TestKilledRunHold(t *testing.T) {
	g, ben, log := turnsRig(t)
	anna := g.app.Tenants[0]
	g.run(t)
	if err := os.WriteFile(filepath.Join(g.app.StateDir, "working"), []byte(anna.Name), 0o600); err != nil {
		t.Fatal(err)
	}
	reads := g.cal.reads
	paused := func() []string {
		st, _, _ := g.api.Tenant(anna.Name)
		return st.Paused
	}
	benReads := ben.Cal.(*fakeCal).reads
	check := func(what string, held bool, benDue ...bool) {
		t.Helper()
		g.now = g.now.Add(g.app.Refresh)
		rep := g.runOnce(t)
		if got := slices.Contains(paused(), PauseHold); got != held || (g.cal.reads != reads) == held || rep.TurnErrs != 0 {
			t.Errorf("%s: paused %v, reads %d → %d, held %v", what, paused(), reads, g.cal.reads, held)
		}
		if len(benDue) == 0 && ben.Cal.(*fakeCal).reads == benReads {
			t.Errorf("%s: B got no turn", what)
		}
		reads, benReads = g.cal.reads, ben.Cal.(*fakeCal).reads
	}
	check("first run after the kill", true)
	if n := strings.Count(log.String(), ": alert tenant_hold:"); n != 1 || strings.Contains(log.String(), anna.Name) {
		t.Fatalf("%d hold alerts:\n%s", n, log)
	}
	g.now = g.now.Add(-48 * time.Hour) // the wall clock jumps; the clock guard is not this test's
	if _, err := core.AcceptClock(g.app.StateDir, g.now); err != nil {
		t.Fatal(err)
	}
	g.app.Boot.Up += core.HoldFor - time.Second
	check("59 minutes later, the wall clock back two days", true, false) // B's last refresh is now in the future
	g.now = g.now.Add(96 * time.Hour)
	if _, err := core.AcceptClock(g.app.StateDir, g.now); err != nil {
		t.Fatal(err)
	}
	check("the wall clock forward four days", true)
	g.app.Boot.Up += time.Second
	check("one hour of boot time", false)
	if !strings.Contains(log.String(), ": hold ended") {
		t.Errorf("no end logged:\n%s", log)
	}
	// Killed again, then a reboot.
	if err := os.WriteFile(filepath.Join(g.app.StateDir, "working"), []byte(anna.Name), 0o600); err != nil {
		t.Fatal(err)
	}
	check("killed again", true)
	g.app.Boot = core.Boot{ID: bootB, Up: time.Minute}
	check("after a reboot", false)
}

// A held tenant's mails wait: a confirm mail due before the hold is not
// sent while it lasts, and goes out after.
func TestHoldNoMail(t *testing.T) {
	g, _, _ := turnsRig(t)
	anna := g.app.Tenants[0]
	g.run(t)
	_, enc, _ := g.data(t)
	ids, _ := enc.Expand()
	nonce, _ := syncapi.NewNonce()
	if err := g.api.Add(&syncapi.Entry{Type: syncapi.TypeBook, Tenant: anna.Name, Nonce: nonce, ID: "0f8fad5b-d9cb-469f-a165-70867728950e",
		Slot: ids[0], Name: "Guest", Email: "guest@example.net"}); err != nil {
		t.Fatal(err)
	}
	g.relay.unknown = 1 // the first try's outcome is lost: tried again after its back-off
	g.now = g.now.Add(time.Second)
	g.runOnce(t)
	if len(g.relay.mails) != 1 {
		t.Fatalf("first try: %d mails", len(g.relay.mails))
	}
	if err := os.WriteFile(filepath.Join(g.app.StateDir, "working"), []byte(anna.Name), 0o600); err != nil {
		t.Fatal(err)
	}
	g.now = g.now.Add(2 * time.Minute) // past the back-off
	g.runOnce(t)
	if len(g.relay.mails) != 1 {
		t.Errorf("held tenant: %d mails", len(g.relay.mails))
	}
	g.app.Boot.Up += core.HoldFor
	g.now = g.now.Add(time.Second)
	g.runOnce(t)
	if len(g.relay.mails) != 2 {
		t.Errorf("after the hold: %d mails", len(g.relay.mails))
	}
}

// Radicale stopped for 10 minutes: every turn fails, but nobody is paused,
// held or alerted, and nothing waits longer than a run.
func TestRadicaleDown(t *testing.T) {
	g, ben, log := turnsRig(t)
	g.run(t)
	g.cal.down = true
	ben.Cal.(*fakeCal).down = true
	for range 20 {
		g.now = g.now.Add(30 * time.Second)
		g.runOnce(t)
	}
	for _, tn := range g.app.Tenants {
		st, _, _ := g.api.Tenant(tn.Name)
		if len(st.Paused) != 0 {
			t.Errorf("%s paused: %v", tn.Name, st.Paused)
		}
		if m := g.state(t, tn); m.WaitMS != 0 || m.ClockMS != 0 || m.Last {
			t.Errorf("%s marks: %+v", tn.Name, m)
		}
	}
	if strings.Contains(log.String(), "alert") {
		t.Errorf("alerts:\n%s", log)
	}
	g.cal.down = false
	ben.Cal.(*fakeCal).down = false
	g.now = g.now.Add(30 * time.Second)
	g.run(t)
	for _, tn := range g.app.Tenants {
		if generated(t, g, tn.Name) != g.now.UnixMilli() {
			t.Errorf("%s not refreshed at once", tn.Name)
		}
	}
}

// After a read cut at its cap no other read starts in that run; the cut
// tenant waits for its next slot refresh and comes last until a read of it
// works.
func TestCutRead(t *testing.T) {
	g, ben, _ := turnsRig(t)
	anna := g.app.Tenants[0]
	cid := g.addTenant("cid-333333")
	g.run(t)
	if err := core.WriteRunState(g.app.StateDir, []byte(`{"next":0}`)); err != nil { // anna goes first
		t.Fatal(err)
	}
	g.cal.err = fmt.Errorf("caldav: %w", caldav.ErrCut)
	reads := map[*Tenant]int{}
	for _, tn := range g.app.Tenants {
		reads[tn] = tn.Cal.(*fakeCal).reads
	}
	g.now = g.now.Add(g.app.Refresh)
	rep := g.runOnce(t)
	if g.app.order[0] != anna || rep.TurnErrs != 1 || rep.Turns != 1 {
		t.Fatalf("order %v, report %+v", g.app.order, rep)
	}
	for _, tn := range []*Tenant{ben, cid} {
		if tn.Cal.(*fakeCal).reads != reads[tn] {
			t.Errorf("%s read after the cut", tn.Name)
		}
	}
	if st := g.state(t, anna); !st.Last || st.WaitMS != g.now.UnixMilli() {
		t.Errorf("marks: %+v", st)
	}
	g.now = g.now.Add(time.Minute)
	g.run(t)
	if g.app.order[len(g.app.order)-1] != anna {
		t.Errorf("cut tenant not last: %v", g.app.order)
	}
	for _, tn := range []*Tenant{ben, cid} {
		if generated(t, g, tn.Name) != g.now.UnixMilli() {
			t.Errorf("%s not served in the next run", tn.Name)
		}
	}
	g.cal.err = nil
	g.now = g.now.Add(g.app.Refresh)
	g.run(t)
	if st := g.state(t, anna); st.Last {
		t.Error("still last after a read worked")
	}
}

// The clock of unrefreshed slots: it starts at A's failed turn only if
// another tenant's slots were refreshed since A's previous try (so a shared
// outage starts none), raises "tenant failing" after 6 hours, at most once
// a day, and stops only when A's slots are refreshed.
func TestFailingClock(t *testing.T) {
	g, ben, log := turnsRig(t)
	anna := g.app.Tenants[0]
	g.run(t)
	g.cal.down = true
	ben.Cal.(*fakeCal).down = true
	g.now = g.now.Add(g.app.Refresh)
	g.runOnce(t)
	if st := g.state(t, anna); st.ClockMS != 0 {
		t.Fatal("a shared outage started the clock")
	}
	firstAlone := g.now.Add(g.app.Refresh)
	ben.Cal.(*fakeCal).down = false
	g.now = firstAlone
	g.runOnce(t) // B is refreshed after A failed
	g.now = g.now.Add(g.app.Refresh)
	g.runOnce(t)
	start := g.state(t, anna).ClockMS
	if start != firstAlone.UnixMilli() {
		t.Fatalf("clock %d, want A's first failed turn alone %d", start, firstAlone.UnixMilli())
	}
	for g.now.Sub(time.UnixMilli(start)) < 6*time.Hour-g.app.Refresh {
		g.now = g.now.Add(g.app.Refresh)
		g.runOnce(t)
	}
	if strings.Contains(log.String(), "alert tenant_failing") {
		t.Fatal("alert before 6 hours")
	}
	g.now = g.now.Add(g.app.Refresh)
	g.runOnce(t)
	if n := strings.Count(log.String(), "alert tenant_failing: slots unrefreshed for 6 hours"); n != 1 {
		t.Fatalf("%d alerts after 6 hours:\n%s", n, log)
	}
	for range 12 {
		g.now = g.now.Add(g.app.Refresh)
		g.runOnce(t)
	}
	if n := strings.Count(log.String(), "alert tenant_failing"); n != 1 {
		t.Errorf("repeated within a day: %d", n)
	}
	g.cal.down = false
	g.now = g.now.Add(g.app.Refresh)
	g.run(t)
	if st := g.state(t, anna); st.ClockMS != 0 {
		t.Error("clock not stopped by a refresh")
	}
}

// The deadline rule: a turn cut by its own deadline without progress
// fails and waits; one cut after progress, or cut by the end of the turns
// phase or a stop (whenever it started), is no error and goes on in the
// next run.
func TestTurnDeadline(t *testing.T) {
	for name, c := range map[string]struct {
		ctx      func() (context.Context, context.CancelFunc)
		progress bool
		fails    bool
	}{
		"own deadline, no progress": {own, false, true},
		"own deadline, progress":    {own, true, false},
		"phase ended": {func() (context.Context, context.CancelFunc) {
			phase, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			one, c := context.WithTimeoutCause(phase, core.TurnLimit, core.ErrTurnDeadline)
			return one, func() { c(); cancel() }
		}, false, false},
		"stop": {func() (context.Context, context.CancelFunc) {
			stop, cancel := context.WithCancel(context.Background())
			one, c := context.WithTimeoutCause(stop, core.TurnLimit, core.ErrTurnDeadline)
			time.AfterFunc(100*time.Millisecond, cancel)
			return one, func() { c(); cancel() }
		}, false, false},
	} {
		g, _, _ := turnsRig(t)
		anna := g.app.Tenants[0]
		g.run(t)
		g.now = g.now.Add(g.app.Refresh)
		var es []core.Pending
		if c.progress { // a new request is written before the refresh blocks
			_, enc, _ := g.data(t)
			ids, _ := enc.Expand()
			nonce, _ := syncapi.NewNonce()
			if err := g.api.Add(&syncapi.Entry{Type: syncapi.TypeBook, Tenant: anna.Name, Nonce: nonce, ID: "0f8fad5b-d9cb-469f-a165-70867728950e",
				Slot: ids[0], Name: "Guest", Email: "guest@example.net"}); err != nil {
				t.Fatal(err)
			}
			if _, err := g.app.intake.Pull(context.Background(), g.app.Sync); err != nil {
				t.Fatal(err)
			}
			w, _, _ := g.app.intake.Waiting()
			es = w[anna.Name]
		}
		g.cal.block = true
		ctx, cancel := c.ctx()
		err := g.app.marked(ctx, anna, es)
		cancel()
		if (err != nil) != c.fails || (g.state(t, anna).WaitMS != 0) != c.fails {
			t.Errorf("%s: %v, marks %+v", name, err, g.state(t, anna))
		}
	}
}

// A tenant whose refresh is due but that gets no turn (a cut earlier in
// the run, the turns phase over) runs the same clock: while another tenant
// is refreshed, it alerts after 6 hours, whatever the cause (design 3.16).
func TestStarvedTenantFails(t *testing.T) {
	g, ben, log := turnsRig(t)
	anna := g.app.Tenants[0]
	g.run(t)
	// In a run, ben goes first and is cut: anna gets no turn.
	if err := core.WriteRunState(g.app.StateDir, []byte(`{"next":1}`)); err != nil {
		t.Fatal(err)
	}
	ben.Cal.(*fakeCal).err = fmt.Errorf("caldav: %w", caldav.ErrCut)
	g.now = g.now.Add(g.app.Refresh)
	g.runOnce(t)
	if g.app.tried[anna.Name] || g.state(t, anna).FailedMS != g.now.UnixMilli() {
		t.Fatalf("anna: tried %v, marks %+v", g.app.tried[anna.Name], g.state(t, anna))
	}
	// From here, missed() alone: ben is refreshed each try, anna never.
	first := g.now.UnixMilli()
	for g.now.Sub(time.UnixMilli(first)) <= 6*time.Hour {
		g.now = g.now.Add(g.app.Refresh)
		g.app.states[ben.Name].RefreshedMS = g.now.UnixMilli()
		g.app.tried = map[string]bool{ben.Name: true}
		g.app.missed()
	}
	if st := g.state(t, anna); st.ClockMS != first {
		t.Errorf("clock %d, want %d", st.ClockMS, first)
	}
	if n := strings.Count(log.String(), "alert tenant_failing: slots unrefreshed for 6 hours"); n != 1 {
		t.Errorf("%d alerts:\n%s", n, log)
	}
	// Nobody refreshed (a shared outage): no clock.
	g2, _, log2 := turnsRig(t)
	g2.run(t)
	for range 100 {
		g2.now = g2.now.Add(g2.app.Refresh)
		g2.app.tried = map[string]bool{}
		g2.app.missed()
	}
	for _, tn := range g2.app.Tenants {
		if st := g2.state(t, tn); st.ClockMS != 0 {
			t.Errorf("%s: clock in a shared outage", tn.Name)
		}
	}
	if strings.Contains(log2.String(), "alert") {
		t.Errorf("alerts in a shared outage:\n%s", log2)
	}
}

// A kill during the send phase holds nobody (design 3.16): no marker is
// written while mails go out, so a killed send leaves none, and the next
// run holds no tenant.
func TestSendKillHoldsNobody(t *testing.T) {
	g, _, _ := turnsRig(t)
	anna := g.app.Tenants[0]
	g.run(t)
	_, enc, _ := g.data(t)
	ids, _ := enc.Expand()
	nonce, _ := syncapi.NewNonce()
	if err := g.api.Add(&syncapi.Entry{Type: syncapi.TypeBook, Tenant: anna.Name, Nonce: nonce, ID: "0f8fad5b-d9cb-469f-a165-70867728950e",
		Slot: ids[0], Name: "Guest", Email: "guest@example.net"}); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(g.app.StateDir, "working")
	g.relay.check = func() {
		if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("marker while a mail goes out: %v", err)
		}
	}
	g.now = g.now.Add(time.Second)
	g.runOnce(t)
	if len(g.relay.mails) != 1 {
		t.Fatalf("%d mails", len(g.relay.mails))
	}
	g.relay.check = nil
	g.now = g.now.Add(time.Second)
	g.runOnce(t)
	for _, tn := range g.app.Tenants {
		if _, err := os.Stat(filepath.Join(g.app.StateDir, "tenants", tn.Name, "hold.json")); !errors.Is(err, os.ErrNotExist) || g.app.held[tn.Name] {
			t.Errorf("%s held after the send phase: %v", tn.Name, err)
		}
	}
}
