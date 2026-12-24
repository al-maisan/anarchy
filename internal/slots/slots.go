// SPDX-License-Identifier: AGPL-3.0-or-later

// Package slots computes a tenant's free slots from its weekly windows and
// its busy times (design 3.5 step 1, 3.20); package slotenc encodes them.
package slots

import (
	"context"
	"errors"
	"sort"
	"time"

	"github.com/al-maisan/anarchy/internal/caldav"
	"github.com/al-maisan/anarchy/internal/slotenc"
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

// PauseNoExpand is the pause reason when the server left recurrences
// unexpanded (design 3.5 step 1).
const PauseNoExpand = "no_expand"

// Querier reads one collection (caldav.Client does).
type Querier interface {
	Query(ctx context.Context, collection string, from, to time.Time) ([]caldav.Event, error)
}

// ReadMargin widens every busy read on both sides: the server matches an
// all-day event by its dates as UTC days, zones are up to 14 h from UTC,
// and Busy moves the dates to the tenant's zone. The buffer is covered too.
const ReadMargin = 24 * time.Hour

// Refresh reads the busy calendar and the bookings collection (one report
// each) and returns the tenant's free slots, encoded, and the UIDs found
// in the bookings collection (for the gone-event pass, design 3.13). If
// either answer is not expanded it returns no slots and the pause reason
// PauseNoExpand; any other error returns no slots and no reason (the page
// goes stale). The UIDs are nil unless both reads worked. held are busy
// too: the slots core's requests hold outside the calendar (the target of
// a move, design 3.19).
func Refresh(ctx context.Context, q Querier, busyCollection, bookingsCollection string, p Params, now time.Time, held []Interval) (slotenc.Encoded, map[string]bool, string, error) {
	from, to := now.Add(-ReadMargin), now.Add(p.Horizon+ReadMargin)
	var events []caldav.Event
	seen := map[string]bool{}
	for i, c := range []string{busyCollection, bookingsCollection} {
		evs, err := q.Query(ctx, c, from, to)
		if errors.Is(err, caldav.ErrNotExpanded) {
			return slotenc.Encode(nil, p.Slot), nil, PauseNoExpand, err
		}
		if err != nil {
			return slotenc.Encode(nil, p.Slot), nil, "", err
		}
		events = append(events, evs...)
		for _, e := range evs {
			if i == 1 {
				seen[e.UID] = true
			}
		}
	}
	return slotenc.Encode(Free(p, now, append(Busy(events, p.Loc), held...)), p.Slot), seen, "", nil
}
