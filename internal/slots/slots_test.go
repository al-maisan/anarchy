// SPDX-License-Identifier: AGPL-3.0-or-later

package slots

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/al-maisan/anarchy/internal/caldav"
	"github.com/al-maisan/anarchy/internal/config"
	"github.com/al-maisan/anarchy/internal/slotenc"
)

var update = flag.Bool("update", false, "rewrite testdata/vectors.json")

func loc(t *testing.T, name string) *time.Location {
	t.Helper()
	l, err := time.LoadLocation(name)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// days builds weekly windows from config's own form and checks.
func days(t *testing.T, w config.Windows) [7][][2]int {
	t.Helper()
	d, err := w.Days()
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func params(t *testing.T, zone string, w config.Windows) Params {
	return Params{Loc: loc(t, zone), Days: days(t, w), Slot: 30 * time.Minute, Buffer: 10 * time.Minute, Horizon: 21 * 24 * time.Hour}
}

func local(t *testing.T, zone string, y int, m time.Month, d, h, min int) time.Time {
	return time.Date(y, m, d, h, min, 0, 0, loc(t, zone))
}

func ids(starts []time.Time, l *time.Location) []string {
	out := []string{}
	for _, s := range starts {
		out = append(out, s.In(l).Format("Mon 15:04"))
	}
	return out
}

func TestFree(t *testing.T) {
	const z = "Europe/Berlin"
	p := params(t, z, config.Windows{Mon: []string{"09:00-12:00"}})
	p.Horizon = 2 * 24 * time.Hour
	now := local(t, z, 2026, 12, 20, 12, 0) // a Sunday
	if got := ids(Free(p, now, nil), p.Loc); !reflect.DeepEqual(got, []string{"Mon 09:00", "Mon 09:30", "Mon 10:00", "Mon 10:30", "Mon 11:00", "Mon 11:30"}) {
		t.Errorf("empty calendar: %v", got)
	}
	// Busy 10:00-10:30, buffer 10 min: 09:30, 10:00 and 10:30 go.
	busy := []Interval{{local(t, z, 2026, 12, 21, 10, 0).UTC(), local(t, z, 2026, 12, 21, 10, 30).UTC()}}
	if got := ids(Free(p, now, busy), p.Loc); !reflect.DeepEqual(got, []string{"Mon 09:00", "Mon 11:00", "Mon 11:30"}) {
		t.Errorf("busy with buffer: %v", got)
	}
	// Minimum notice: at 08:50 with 1 h notice, 09:00 and 09:30 are too soon.
	p.MinNotice = time.Hour
	if got := ids(Free(p, local(t, z, 2026, 12, 21, 8, 50), nil), p.Loc); got[0] != "Mon 10:00" {
		t.Errorf("notice: %v", got)
	}
	// Horizon: a slot must end within it.
	p.MinNotice, p.Horizon = 0, 2*time.Hour
	if got := ids(Free(p, local(t, z, 2026, 12, 21, 9, 0), nil), p.Loc); !reflect.DeepEqual(got, []string{"Mon 09:00", "Mon 09:30", "Mon 10:00", "Mon 10:30"}) {
		t.Errorf("horizon: %v", got)
	}
	// A slot never crosses its window's end.
	p = params(t, z, config.Windows{Mon: []string{"09:00-10:15"}})
	p.Horizon = 2 * 24 * time.Hour
	if got := ids(Free(p, now, nil), p.Loc); len(got) != 2 {
		t.Errorf("window end: %v", got)
	}
}

// DST in the two zones of design 6: a full-day window of 30-minute slots.
// The skipped hour gives no slots; the repeated hour is offered once
// (slots follow the wall clock).
func TestDST(t *testing.T) {
	for _, c := range []struct {
		zone    string
		y       int
		m       time.Month
		d, want int
	}{
		{"Europe/Berlin", 2027, time.March, 28, 46},
		{"Europe/Berlin", 2026, time.October, 25, 48},
		{"America/New_York", 2027, time.March, 14, 46},
		{"America/New_York", 2026, time.November, 1, 48},
	} {
		day := time.Date(c.y, c.m, c.d, 0, 0, 0, 0, time.UTC).Weekday()
		w := config.Windows{}
		reflect.ValueOf(&w).Elem().Field((int(day) + 6) % 7).Set(reflect.ValueOf([]string{"00:00-24:00"}))
		p := params(t, c.zone, w)
		p.Buffer = 0
		now := local(t, c.zone, c.y, c.m, c.d-1, 12, 0)
		n := 0
		seen := map[time.Time]bool{}
		for _, s := range Free(p, now, nil) {
			if l := s.In(p.Loc); l.Day() == c.d {
				n++
				if seen[s] {
					t.Errorf("%s: slot %v twice", c.zone, s)
				}
				seen[s] = true
			}
		}
		if n != c.want {
			t.Errorf("%s %d-%02d-%02d: %d slots, want %d", c.zone, c.y, c.m, c.d, n, c.want)
		}
	}
}

func TestBusy(t *testing.T) {
	const z = "Europe/Berlin"
	l := loc(t, z)
	u := func(h int) time.Time { return time.Date(2026, 12, 21, h, 0, 0, 0, time.UTC) }
	evs := []caldav.Event{
		{Start: u(8), End: u(9)},
		{Start: u(10), End: u(11), Transparent: true},
		{Start: u(12), End: u(13), Cancelled: true},
		{AllDay: true, StartDate: time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC), EndDate: time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC)},
		{Start: u(14), End: u(14)}, // an instant blocks nothing
	}
	got := Busy(evs, l)
	if len(got) != 2 {
		t.Fatalf("got %v", got)
	}
	// The all-day event blocks the local day: 23:00 UTC to 23:00 UTC in winter.
	if want := (Interval{time.Date(2026, 12, 23, 23, 0, 0, 0, time.UTC), time.Date(2026, 12, 24, 23, 0, 0, 0, time.UTC)}); got[1] != want {
		t.Errorf("all-day: %v", got[1])
	}
	// Bookings count like the busy calendar; recurring events arrive as
	// expanded instances, each blocking its own time.
	p := params(t, z, config.Windows{Mon: []string{"09:00-12:00"}, Tue: []string{"09:00-12:00"}})
	p.Buffer, p.Horizon = 0, 3*24*time.Hour
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, l)
	cal := []caldav.Event{{Start: time.Date(2026, 12, 21, 8, 0, 0, 0, time.UTC), End: time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)}, {Start: time.Date(2026, 12, 22, 8, 0, 0, 0, time.UTC), End: time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)}}
	bookings := []caldav.Event{{Start: time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC), End: time.Date(2026, 12, 21, 10, 30, 0, 0, time.UTC)}}
	free := ids(Free(p, now, Busy(append(cal, bookings...), l)), l)
	// Berlin is UTC+1: the calendar blocks 09:00-10:00 local on both days,
	// the booking 11:00-11:30 local on Monday.
	want := []string{"Mon 10:00", "Mon 10:30", "Mon 11:30", "Tue 10:00", "Tue 10:30", "Tue 11:00", "Tue 11:30"}
	if !reflect.DeepEqual(free, want) {
		t.Errorf("calendar and bookings: %v, want %v", free, want)
	}
}

func TestEncodeVectors(t *testing.T) {
	type vector struct {
		Name    string          `json:"name"`
		Encoded slotenc.Encoded `json:"encoded"`
		IDs     []string        `json:"ids"`
	}
	const z = "Europe/Berlin"
	mk := func(name string, w config.Windows, busy []Interval) vector {
		p := params(t, z, w)
		p.Horizon = 7 * 24 * time.Hour
		free := Free(p, local(t, z, 2026, 12, 20, 12, 0), busy)
		var list []string
		for _, s := range free {
			list = append(list, slotenc.ID(s, p.Slot))
		}
		if list == nil {
			list = []string{}
		}
		return vector{name, slotenc.Encode(free, p.Slot), list}
	}
	got := []vector{
		mk("empty", config.Windows{}, nil),
		mk("one window", config.Windows{Mon: []string{"09:00-12:00"}}, nil),
		mk("gaps", config.Windows{Mon: []string{"09:00-12:00", "14:00-16:00"}, Wed: []string{"08:00-09:00"}},
			[]Interval{{time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC), time.Date(2026, 12, 21, 9, 30, 0, 0, time.UTC)}}),
	}
	const path = "../slotenc/testdata/vectors.json"
	if *update {
		b, _ := json.MarshalIndent(got, "", "  ")
		os.WriteFile(path, append(b, '\n'), 0o644)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var want []vector
	if err := json.Unmarshal(b, &want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("vectors changed:\n got %+v\nwant %+v", got, want)
	}
	for _, v := range want {
		exp, err := v.Encoded.Expand()
		if err != nil || !reflect.DeepEqual(exp, v.IDs) {
			t.Errorf("%s: expand %v, want %v (%v)", v.Name, exp, v.IDs, err)
		}
	}
}

type fakeQuerier map[string]struct {
	evs []caldav.Event
	err error
}

func (f fakeQuerier) Query(_ context.Context, c string, _, _ time.Time) ([]caldav.Event, error) {
	return f[c].evs, f[c].err
}

func TestRefresh(t *testing.T) {
	const z = "Europe/Berlin"
	p := params(t, z, config.Windows{Mon: []string{"09:00-10:00"}})
	p.Buffer, p.Horizon = 0, 2*24*time.Hour
	now := local(t, z, 2026, 12, 20, 12, 0)
	booked := caldav.Event{UID: "b1", Start: time.Date(2026, 12, 21, 8, 0, 0, 0, time.UTC), End: time.Date(2026, 12, 21, 8, 30, 0, 0, time.UTC)}
	busy := caldav.Event{UID: "c1", Start: time.Date(2026, 12, 22, 8, 0, 0, 0, time.UTC), End: time.Date(2026, 12, 22, 8, 30, 0, 0, time.UTC)}
	enc, seen, reason, err := Refresh(context.Background(), fakeQuerier{"a/calendar": {evs: []caldav.Event{busy}}, "a/bookings": {evs: []caldav.Event{booked}}}, "a/calendar", "a/bookings", p, now, nil)
	if got, _ := enc.Expand(); err != nil || reason != "" || len(got) != 1 || got[0] != "2026-12-21T08:30Z/30" {
		t.Fatalf("got %v %q %v", got, reason, err)
	}
	// The gone pass gets the UIDs of the bookings read only.
	if len(seen) != 1 || !seen["b1"] {
		t.Errorf("seen %v, want only the bookings' UID b1", seen)
	}
	// A held slot (the target of a move) is busy too.
	held := []Interval{{time.Date(2026, 12, 21, 8, 30, 0, 0, time.UTC), time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)}}
	enc, _, _, _ = Refresh(context.Background(), fakeQuerier{"a/calendar": {evs: []caldav.Event{busy}}, "a/bookings": {evs: []caldav.Event{booked}}}, "a/calendar", "a/bookings", p, now, held)
	if got, _ := enc.Expand(); len(got) != 0 {
		t.Errorf("held slot offered: %v", got)
	}
	for _, c := range []string{"a/calendar", "a/bookings"} {
		q := fakeQuerier{"a/calendar": {}, "a/bookings": {}}
		q[c] = struct {
			evs []caldav.Event
			err error
		}{nil, caldav.ErrNotExpanded}
		enc, _, reason, err := Refresh(context.Background(), q, "a/calendar", "a/bookings", p, now, nil)
		if got, _ := enc.Expand(); !errors.Is(err, caldav.ErrNotExpanded) || reason != PauseNoExpand || len(got) != 0 {
			t.Errorf("%s not expanded: %v %q %v", c, got, reason, err)
		}
	}
	q := fakeQuerier{"a/calendar": {err: errors.New("down")}, "a/bookings": {}}
	if enc, seen, reason, err := Refresh(context.Background(), q, "a/calendar", "a/bookings", p, now, nil); err == nil || reason != "" || len(enc.Runs) != 0 || seen != nil {
		t.Errorf("server down: %v %q %v", enc, reason, err)
	}
}
