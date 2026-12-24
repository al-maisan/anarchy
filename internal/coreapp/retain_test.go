// SPDX-License-Identifier: AGPL-3.0-or-later

package coreapp

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/al-maisan/anarchy/internal/config"
	"github.com/al-maisan/anarchy/internal/core"
	"github.com/al-maisan/anarchy/internal/syncapi"
)

const day = 24 * time.Hour

// oldExpired plants an expired request whose retention time has passed at
// g.now + after.
func oldExpired(t *testing.T, g *rig, id string, intake time.Time) {
	t.Helper()
	d, _ := json.Marshal(map[string]any{"book_id": "0f8fad5b-d9cb-469f-a165-70867728950e", "slot": "2027-01-05T09:00Z/30",
		"name": "G", "email": "g@example.net", "sequence": 0, "generation": 0, "reschedule_count": 0})
	if err := mustStore(t, g).Save(&core.Request{ID: id, Epoch: 1, State: "expired", IntakeMS: intake.UnixMilli(), Data: d}); err != nil {
		t.Fatal(err)
	}
}

func exists(g *rig, id string) bool {
	_, err := os.Stat(filepath.Join(g.app.StateDir, "tenants", anna, "requests", id+".json"))
	return err == nil
}

func addBook(t *testing.T, g *rig, slot string) {
	t.Helper()
	nonce, _ := syncapi.NewNonce()
	if err := g.api.Add(&syncapi.Entry{Type: syncapi.TypeBook, Tenant: anna, Nonce: nonce, ID: "1b4e28ba-2fa1-41d2-883f-0016d3cca427",
		Slot: slot, Name: "Guest", Email: "guest@example.net"}); err != nil {
		t.Fatal(err)
	}
}

// A clock step forward or back pauses every page and changes nothing:
// no intake, no clean-up; the pause holds until it is accepted.
func TestClockStep(t *testing.T) {
	for name, step := range map[string]time.Duration{"forward": core.ClockJump + time.Minute, "back": -time.Minute} {
		g := newRig(t)
		g.run(t)
		_, enc, _ := g.data(t)
		ids, _ := enc.Expand()
		const old = "6ba7b810-9dad-41d1-80b4-00c04fd430c8"
		oldExpired(t, g, old, g.now.Add(-10*day))
		addBook(t, g, ids[0])
		g.app.Tenants[0].Settings.Title = "Changed" // new data that a working run would push
		g.app.Limits.ConfirmDay = 0                 // and a new pause reason it would store
		before, _ := os.ReadFile(filepath.Join(g.app.StateDir, "tenants", anna, "core.json"))
		g.now = g.now.Add(step)
		for i := 0; i < 2; i++ { // and the next run, with a sane step, too
			rep, err := g.app.Run(context.Background())
			if err != nil || strings.Join(rep.PhasesOrder, ",") != "push" || rep.PushErr != nil {
				t.Fatalf("%s: run %+v %v", name, rep, err)
			}
			st, _, _ := g.api.Tenant(anna)
			if !slices.Contains(st.Paused, PauseClock) {
				t.Errorf("%s: not paused: %+v", name, st)
			}
			if bst, _, _ := g.api.Tenant("bob-a1b2c3"); !slices.Contains(bst.Paused, PauseClock) {
				t.Errorf("%s: other tenant not paused: %+v", name, bst)
			}
			if !exists(g, old) {
				t.Fatalf("%s: deleted in a run with a clock step", name)
			}
			if es, _ := os.ReadDir(filepath.Join(g.app.StateDir, "incoming")); len(es) != 0 {
				t.Errorf("%s: intake in a run with a clock step", name)
			}
			if len(g.relay.mails) != 0 || g.app.budget != nil {
				t.Errorf("%s: mail or a mail budget in a run with a clock step", name)
			}
			if after, _ := os.ReadFile(filepath.Join(g.app.StateDir, "tenants", anna, "core.json")); string(after) != string(before) {
				t.Errorf("%s: tenant state changed in a run with a clock step", name)
			}
			g.now = g.now.Add(time.Minute)
		}
		if _, err := core.AcceptClock(g.app.StateDir, g.now); err != nil {
			t.Fatal(err)
		}
		g.now = g.now.Add(6 * time.Minute) // the slot refresh, and with it the clean-up, is due
		g.run(t)
		if st, _, _ := g.api.Tenant(anna); slices.Contains(st.Paused, PauseClock) {
			t.Errorf("%s: still paused after accept", name)
		}
		if exists(g, old) {
			t.Errorf("%s: not cleaned up after accept", name)
		}
	}
}

// A full quota drops new book entries and pauses new bookings ("quota");
// once the clean-up frees room the pause clears.
func TestQuota(t *testing.T) {
	g := newRig(t)
	g.app.Quota = 2
	g.run(t)
	_, enc, _ := g.data(t)
	ids, _ := enc.Expand()
	oldExpired(t, g, "6ba7b810-9dad-41d1-80b4-00c04fd430c8", g.now.Add(-time.Hour))
	oldExpired(t, g, "6ba7b811-9dad-41d1-80b4-00c04fd430c8", g.now.Add(-time.Hour))
	addBook(t, g, ids[0])
	g.now = g.now.Add(6 * time.Minute)
	g.run(t)
	if n, _ := mustStore(t, g).IDs(); len(n) != 2 {
		t.Fatalf("request files %d, want 2", len(n))
	}
	if es, _ := os.ReadDir(filepath.Join(g.app.StateDir, "incoming")); len(es) != 0 {
		t.Error("the dropped entry still waits")
	}
	if st, _, _ := g.api.Tenant(anna); strings.Join(st.Paused, ",") != PauseQuota {
		t.Errorf("paused %v, want quota", st.Paused)
	}
	if len(g.relay.mails) != 0 {
		t.Error("a confirm mail for a dropped entry")
	}
	g.now = g.now.Add(2 * day)
	g.run(t)
	if st, _, _ := g.api.Tenant(anna); len(st.Paused) != 0 {
		t.Errorf("paused %v after the clean-up", st.Paused)
	}
}

// Room for one more: one of two book entries is taken, the other dropped.
func TestQuotaRoom(t *testing.T) {
	g := newRig(t)
	g.app.Quota = 2
	g.run(t)
	_, enc, _ := g.data(t)
	ids, _ := enc.Expand()
	oldExpired(t, g, "6ba7b810-9dad-41d1-80b4-00c04fd430c8", g.now.Add(-time.Hour))
	addBook(t, g, ids[0])
	nonce, _ := syncapi.NewNonce()
	if err := g.api.Add(&syncapi.Entry{Type: syncapi.TypeBook, Tenant: anna, Nonce: nonce, ID: "2b4e28ba-2fa1-41d2-883f-0016d3cca427",
		Slot: ids[1], Name: "Other", Email: "other@example.net"}); err != nil {
		t.Fatal(err)
	}
	g.now = g.now.Add(time.Minute)
	g.run(t)
	if n, _ := mustStore(t, g).IDs(); len(n) != 2 {
		t.Fatalf("request files %d, want 2", len(n))
	}
	if st, _, _ := g.api.Tenant(anna); strings.Join(st.Paused, ",") != PauseQuota {
		t.Errorf("paused %v, want quota", st.Paused)
	}
}

// The privacy note names the days until the booking data is gone, or
// nothing when the tenant keeps its events.
func TestKeepDays(t *testing.T) {
	for keep, want := range map[time.Duration]float64{0: 0, 7 * day: 30, 90 * day: 30} {
		g := newRig(t)
		g.app.Tenants[0].Settings.KeepEvents = config.Duration(keep)
		g.run(t)
		if _, _, cfg := g.data(t); cfg["keep_days"] != want {
			t.Errorf("keep_events %v: keep_days %v, want %v", keep, cfg["keep_days"], want)
		}
	}
	g := newRig(t)
	g.app.Retain.Requests = 36 * time.Hour
	g.app.Tenants[0].Settings.KeepEvents = config.Duration(day)
	g.run(t)
	if _, _, cfg := g.data(t); cfg["keep_days"] != 2.0 {
		t.Errorf("36 h: keep_days %v, want 2", cfg["keep_days"])
	}
}

// A run without quota or retention times refuses to start.
func TestRunNeedsRetention(t *testing.T) {
	g := newRig(t)
	g.app.Quota = 0
	if _, err := g.app.Run(context.Background()); err == nil {
		t.Error("ran without a quota")
	}
}

// Each run prunes the unusable log, also when nothing new comes.
func TestRunPrunesUnusable(t *testing.T) {
	g := newRig(t)
	p := filepath.Join(g.app.StateDir, "unusable.log")
	if err := os.WriteFile(p, []byte(g.now.Add(-31*day).Format(time.RFC3339)+" malformed aa\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	g.run(t)
	if b, _ := os.ReadFile(p); len(b) != 0 {
		t.Errorf("unusable log after the run: %q", b)
	}
}
