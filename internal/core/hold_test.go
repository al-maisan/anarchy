// SPDX-License-Identifier: AGPL-3.0-or-later

package core

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

const bootA, bootB = "0123456789abcdef0123456789abcdef", "fedcba9876543210fedcba9876543210"

func markerOf(t *testing.T, dir string) (string, bool) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, markerFile))
	if errors.Is(err, os.ErrNotExist) {
		return "", false
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(b), true
}

// Each turn runs under the marker with its tenant's name; a turn Due
// refuses is not run, not counted and writes no marker; no marker is left
// after a run.
func TestRunMarker(t *testing.T) {
	in, dir := newIntake(t)
	var ran []string
	r := Run(context.Background(), time.Now(), Phases{
		Intake: in, Source: &fakeAPI{},
		Order: func() []string { return []string{"bob-a1b2c3", anna} },
		Due:   func(tenant string, _ []Pending) bool { return tenant == anna },
		Turn: func(_ context.Context, tenant string, _ []Pending) error {
			if m, ok := markerOf(t, dir); !ok || m != tenant {
				t.Errorf("turn of %s under marker %q (%v)", tenant, m, ok)
			}
			ran = append(ran, tenant)
			return nil
		},
		Push: func(context.Context) error { return nil },
		Send: func(context.Context) error { return nil },
	})
	if len(ran) != 1 || ran[0] != anna || r.Turns != 1 || r.TurnErrs != 0 {
		t.Errorf("ran %v, report %+v", ran, r)
	}
	if m, ok := markerOf(t, dir); ok {
		t.Errorf("marker %q left after the run", m)
	}
}

// A run killed during a turn leaves the marker; the next run takes it.
// A marker without a tenant name is removed and reported.
func TestTakeMarker(t *testing.T) {
	dir := t.TempDir()
	var held []string
	hold := func(n string) error { held = append(held, n); return nil }
	if n, err := TakeMarker(dir, hold); n != "" || err != nil || held != nil {
		t.Fatalf("no marker: %q %v %v", n, err, held)
	}
	m := newMarker(context.Background(), dir, time.Second)
	if err := m.Begin(anna); err != nil {
		t.Fatal(err)
	}
	// killed here: no End(). A hold that cannot be written keeps the marker.
	if n, err := TakeMarker(dir, func(string) error { return errors.New("disk full") }); n != "" || err == nil {
		t.Fatalf("failed hold: %q %v", n, err)
	}
	if m, ok := markerOf(t, dir); !ok || m != anna {
		t.Fatalf("marker lost with the failed hold: %q %v", m, ok)
	}
	if n, err := TakeMarker(dir, hold); n != anna || err != nil || len(held) != 1 || held[0] != anna {
		t.Fatalf("killed run: %q %v %v", n, err, held)
	}
	if _, ok := markerOf(t, dir); ok {
		t.Error("marker not removed")
	}
	for name, write := range map[string]func(p string) error{
		"bad name": func(p string) error { return os.WriteFile(p, []byte("Anna/../x"), 0o600) },
		"empty":    func(p string) error { return os.WriteFile(p, nil, 0o600) },
		"too long": func(p string) error { return os.WriteFile(p, make([]byte, maxMarker+1), 0o600) },
		"symlink":  func(p string) error { return os.Symlink(filepath.Join(dir, "elsewhere"), p) },
	} {
		if err := write(filepath.Join(dir, markerFile)); err != nil {
			t.Fatal(err)
		}
		if n, err := TakeMarker(dir, hold); n != "" || !errors.Is(err, ErrBadMarker) || len(held) != 1 {
			t.Errorf("%s: %q %v", name, n, err)
		}
		if _, err := os.Lstat(filepath.Join(dir, markerFile)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: marker not removed: %v", name, err)
		}
	}
}

// On a stop signal the marker goes at once when no turn runs or the turn
// is younger than its deadline; it stays when the turn is past it (a hang
// the time limit will kill).
func TestMarkerStopSignal(t *testing.T) {
	for name, c := range map[string]struct {
		turn  bool
		after time.Duration
		left  bool
	}{
		"no turn":    {false, 0, false},
		"young turn": {true, 0, false},
		"old turn":   {true, 150 * time.Millisecond, true},
	} {
		dir := t.TempDir()
		ctx, cancel := context.WithCancel(context.Background())
		m := newMarker(ctx, dir, 100*time.Millisecond)
		if err := writeMarker(dir, anna); err != nil { // as a turn that ended without removing it
			t.Fatal(err)
		}
		if c.turn {
			if err := m.Begin(anna); err != nil {
				t.Fatal(err)
			}
		}
		time.Sleep(c.after)
		cancel()
		time.Sleep(100 * time.Millisecond) // the watcher acts at once
		if _, ok := markerOf(t, dir); ok != c.left {
			t.Errorf("%s: marker left %v, want %v", name, ok, c.left)
		}
		m.Stop()
	}
}

// A hold lasts HoldFor of the same boot and ends at once in another boot;
// only boot time counts. A record that does not parse, or that shows the
// same boot going back, starts the hold again (fail closed).
func TestHold(t *testing.T) {
	dir := t.TempDir()
	at := func(id string, up time.Duration) Boot { return Boot{ID: id, Up: up} }
	held := func(b Boot) (bool, bool) {
		t.Helper()
		h, e, err := Held(dir, anna, b)
		if err != nil {
			t.Fatal(err)
		}
		return h, e
	}
	if h, _ := held(at(bootA, time.Hour)); h {
		t.Fatal("held without a record")
	}
	if err := PutHold(dir, anna, at(bootA, 10*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if h, e := held(at(bootA, 10*time.Minute+HoldFor-time.Millisecond)); !h || e {
		t.Errorf("before the hour: held %v ended %v", h, e)
	}
	if h, e := held(at(bootA, 10*time.Minute+HoldFor)); h || !e {
		t.Errorf("after the hour: held %v ended %v", h, e)
	}
	if h, e := held(at(bootA, 10*time.Minute+HoldFor)); h || e {
		t.Errorf("after it ended: held %v ended %v", h, e)
	}
	if err := PutHold(dir, anna, at(bootA, 10*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if h, e := held(at(bootB, time.Minute)); h || !e {
		t.Errorf("another boot: held %v ended %v", h, e)
	}
	rec := filepath.Join(dir, "tenants", anna, holdFile)
	for name, body := range map[string]string{
		"not JSON":      "x",
		"unknown field": `{"boot_id":"` + bootA + `","up_ms":1,"x":1}`,
		"bad boot ID":   `{"boot_id":"ABC","up_ms":1}`,
		"negative":      `{"boot_id":"` + bootA + `","up_ms":-1}`,
		"going back":    `{"boot_id":"` + bootA + `","up_ms":7200000}`,
	} {
		if err := os.WriteFile(rec, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if h, _ := held(at(bootA, time.Hour)); !h {
			t.Errorf("%s: not held", name)
		}
		if h, _ := held(at(bootA, 2*time.Hour-time.Millisecond)); !h {
			t.Errorf("%s: the new hold ended early", name)
		}
		if h, e := held(at(bootA, 2*time.Hour)); h || !e {
			t.Errorf("%s: the new hold did not end after an hour", name)
		}
	}
	if err := PutHold(dir, "../x", at(bootA, 0)); err == nil {
		t.Error("hold for a bad name")
	}
}

func TestNewBoot(t *testing.T) {
	for _, id := range []string{"", bootA[:31], bootA + "0", "0123456789ABCDEF0123456789abcdef", "01234567-89ab-cdef-0123-456789abcdef"} {
		if _, err := NewBoot(id); err == nil {
			t.Errorf("boot ID %q accepted", id)
		}
	}
	b, err := NewBoot(bootA)
	if err != nil || b.ID != bootA || b.Up <= 0 {
		t.Fatalf("%+v %v", b, err)
	}
	b2, _ := NewBoot(bootA)
	if b2.Up < b.Up {
		t.Error("boot time went back")
	}
}
