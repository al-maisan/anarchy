// SPDX-License-Identifier: AGPL-3.0-or-later

// Package slots computes a tenant's free slots from its weekly windows and
// its busy times, and encodes them compactly for the push (design 3.5
// step 1, 3.20).
package slots

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/al-maisan/anarchy/internal/caldav"
)

// Interval is a busy time [Start, End) in UTC.
type Interval struct{ Start, End time.Time }

// Busy turns events into busy intervals: transparent and cancelled events
// are skipped; an all-day event blocks its dates from local midnight to
// local midnight in the tenant's zone.
func Busy(events []caldav.Event, loc *time.Location) []Interval {
	var out []Interval
	for _, e := range events {
		if e.Transparent || e.Cancelled {
			continue
		}
		if e.AllDay {
			s, t := e.StartDate, e.EndDate
			out = append(out, Interval{
				time.Date(s.Year(), s.Month(), s.Day(), 0, 0, 0, 0, loc).UTC(),
				time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, loc).UTC(),
			})
		} else if e.End.After(e.Start) {
			out = append(out, Interval{e.Start, e.End})
		}
	}
	return out
}

// merge sorts intervals and joins the ones that overlap or touch.
func merge(in []Interval) []Interval {
	s := append([]Interval(nil), in...)
	sort.Slice(s, func(i, j int) bool { return s[i].Start.Before(s[j].Start) })
	var out []Interval
	for _, iv := range s {
		if n := len(out); n > 0 && !iv.Start.After(out[n-1].End) {
			if iv.End.After(out[n-1].End) {
				out[n-1].End = iv.End
			}
			continue
		}
		out = append(out, iv)
	}
	return out
}

// Params are a tenant's slot settings.
type Params struct {
	Loc       *time.Location
	Days      [7][][2]int // per weekday (Sunday first), [start, end) minutes of the day
	Slot      time.Duration
	Buffer    time.Duration
	MinNotice time.Duration
	Horizon   time.Duration
}

// Free returns the UTC starts of the free slots, sorted. A slot lies
// inside one window (stepping by the slot length from the window's start),
// starts at least MinNotice after now, ends at most Horizon after now, and
// keeps Buffer away from every busy interval. A local time that does not
// exist (the hour skipped at a DST change) gives no slot.
func Free(p Params, now time.Time, busy []Interval) []time.Time {
	from, to := now.Add(p.MinNotice), now.Add(p.Horizon)
	merged := merge(busy)
	step := int(p.Slot / time.Minute)
	var out []time.Time
	// Walk the tenant's local dates from today to the horizon's last day;
	// day only carries the date (its zone does not matter).
	date := func(t time.Time) time.Time {
		l := t.In(p.Loc)
		return time.Date(l.Year(), l.Month(), l.Day(), 0, 0, 0, 0, time.UTC)
	}
	for day, last := date(now), date(to); !day.After(last); day = day.AddDate(0, 0, 1) {
		y, m, d := day.Date()
		for _, w := range p.Days[day.Weekday()] {
			winEnd := time.Date(y, m, d, 0, w[1], 0, 0, p.Loc)
			for t := w[0]; t+step <= w[1]; t += step {
				start := time.Date(y, m, d, 0, t, 0, 0, p.Loc)
				if ls := start.In(p.Loc); ls.Hour()*60+ls.Minute() != t || ls.Day() != d {
					continue // this local time does not exist today
				}
				end := start.Add(p.Slot)
				if end.After(winEnd) || start.Before(from) || end.After(to) || overlaps(merged, start.Add(-p.Buffer), end.Add(p.Buffer)) {
					continue
				}
				out = append(out, start.UTC())
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Before(out[j]) })
	return out
}

// overlaps reports whether [s, e) meets one of the sorted, disjoint
// intervals.
func overlaps(merged []Interval, s, e time.Time) bool {
	i := sort.Search(len(merged), func(i int) bool { return merged[i].End.After(s) })
	return i < len(merged) && merged[i].Start.Before(e)
}

// ID is the slot ID: the UTC start to the minute and the length in minutes.
func ID(start time.Time, slot time.Duration) string {
	return fmt.Sprintf("%s/%d", start.UTC().Format("2006-01-02T15:04Z"), int(slot/time.Minute))
}

// Encoded is the compact form of a slot list (design 3.5): runs of
// consecutive slots, each [first start in minutes after Base, count];
// slots in a run follow each other by Len minutes.
type Encoded struct {
	Base string   `json:"base"` // "2006-01-02T15:04Z"; empty when there are no slots
	Len  int      `json:"len"`
	Runs [][2]int `json:"runs"`
}

// Encode turns sorted slot starts into runs.
func Encode(starts []time.Time, slot time.Duration) Encoded {
	e := Encoded{Len: int(slot / time.Minute), Runs: [][2]int{}}
	if len(starts) == 0 {
		return e
	}
	base := starts[0].UTC()
	e.Base = base.Format("2006-01-02T15:04Z")
	for i, s := range starts {
		off := int(s.Sub(base) / time.Minute)
		if n := len(e.Runs); n > 0 && i > 0 && s.Sub(starts[i-1]) == slot {
			e.Runs[n-1][1]++
			continue
		}
		e.Runs = append(e.Runs, [2]int{off, 1})
	}
	return e
}

// maxExpand caps how many slots an Encoded may expand to (the settings
// check keeps real lists far below, design 3.20).
const maxExpand = 20000

// Expand turns runs back into slot IDs; it is the reference for the web
// app's expansion (shared test vectors in testdata/vectors.json).
func (e Encoded) Expand() ([]string, error) {
	if len(e.Runs) == 0 {
		return []string{}, nil
	}
	base, err := time.Parse("2006-01-02T15:04Z", e.Base)
	if err != nil || e.Len < 10 || e.Len > 240 {
		return nil, errors.New("slots: bad base or length")
	}
	var out []string
	last := -1
	for _, r := range e.Runs {
		if r[0] <= last || r[1] < 1 || len(out)+r[1] > maxExpand {
			return nil, errors.New("slots: runs not increasing or too many slots")
		}
		for k := 0; k < r[1]; k++ {
			out = append(out, ID(base.Add(time.Duration(r[0]+k*e.Len)*time.Minute), time.Duration(e.Len)*time.Minute))
		}
		last = r[0] + (r[1]-1)*e.Len
	}
	return out, nil
}

// MarshalJSON keeps runs as an empty array, not null.
func (e Encoded) MarshalJSON() ([]byte, error) {
	type plain Encoded
	if e.Runs == nil {
		e.Runs = [][2]int{}
	}
	return json.Marshal(plain(e))
}

// PauseNoExpand is the pause reason when the server left recurrences
// unexpanded (design 3.5 step 1).
const PauseNoExpand = "no_expand"

// Querier reads one collection (caldav.Client does).
type Querier interface {
	Query(ctx context.Context, collection string, from, to time.Time) ([]caldav.Event, error)
}

// Refresh reads the busy calendar and the bookings collection (one report
// each) and returns the tenant's free slots, encoded. If either answer is
// not expanded it returns no slots and the pause reason PauseNoExpand; any
// other error returns no slots and no reason (the page goes stale).
func Refresh(ctx context.Context, q Querier, busyCollection, bookingsCollection string, p Params, now time.Time) (Encoded, string, error) {
	// A day more on both sides, so all-day events and the buffer are seen.
	from, to := now.Add(-24*time.Hour), now.Add(p.Horizon+24*time.Hour)
	var events []caldav.Event
	for _, c := range []string{busyCollection, bookingsCollection} {
		evs, err := q.Query(ctx, c, from, to)
		if errors.Is(err, caldav.ErrNotExpanded) {
			return Encode(nil, p.Slot), PauseNoExpand, err
		}
		if err != nil {
			return Encode(nil, p.Slot), "", err
		}
		events = append(events, evs...)
	}
	return Encode(Free(p, now, Busy(events, p.Loc)), p.Slot), "", nil
}
