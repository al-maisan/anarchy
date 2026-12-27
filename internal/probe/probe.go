// SPDX-License-Identifier: AGPL-3.0-or-later

// Package probe checks that a CalDAV server has the four features anarchy
// needs (design 4), with one fixed probe object in a bookings collection:
// calendar-query with time-range and server-side expand; PUT with
// If-None-Match: * and 412; PUT and DELETE with If-Match and ETags. It is
// run by `anarchy check` (design 3.5) at install and upgrade.
package probe

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/al-maisan/anarchy/internal/caldav"
)

// Name is the probe object's name in a bookings collection. The gone-event
// pass and `anarchy rebuild` skip it (design 3.5); request IDs are UUIDs,
// so no booking can have this name.
const Name = "anarchy-probe.ics"

// UID is the probe event's UID.
const UID = "anarchy-probe"

// The probe event is far in the past and transparent, so a probe left
// behind by a crash can never block a slot: two daily instances from here.
var first = time.Date(2000, 1, 3, 10, 0, 0, 0, time.UTC)

// Calendar is what the probe needs of a CalDAV client (*caldav.Client).
type Calendar interface {
	Query(ctx context.Context, collection string, from, to time.Time) ([]caldav.Event, error)
	Get(ctx context.Context, collection, name string) (*caldav.Object, error)
	Put(ctx context.Context, collection, name, data, ifMatch string) (string, error)
	Delete(ctx context.Context, collection, name, ifMatch string) error
}

func object(sequence int) string {
	return "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//anarchy//probe//EN\r\nBEGIN:VEVENT\r\n" +
		"UID:" + UID + "\r\nDTSTAMP:20000101T000000Z\r\nDTSTART:20000103T100000Z\r\n" +
		"DTEND:20000103T103000Z\r\nRRULE:FREQ=DAILY;COUNT=2\r\nTRANSP:TRANSPARENT\r\n" +
		fmt.Sprintf("SEQUENCE:%d\r\n", sequence) + "SUMMARY:anarchy probe\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
}

// Object is the probe event (sequence 0), for the root helper's write
// probe (design 3.17): far in the past and transparent, like this probe.
func Object() string { return object(0) }

// Ours: data is anarchy's probe object (it holds the line UID:anarchy-probe).
// Only such an object is ever deleted under the probe's name.
func Ours(data string) bool { return strings.Contains(data, "\r\nUID:"+UID+"\r\n") }

// remove deletes the probe object if it is there; a clean 404 is fine.
// The tenant user can write the bookings collection, so an object under
// this name that is not the probe (no line UID:anarchy-probe) is kept and
// stops the check.
func remove(ctx context.Context, c Calendar, coll string) error {
	o, err := c.Get(ctx, coll, Name)
	if errors.Is(err, caldav.ErrNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read probe: %w", err)
	}
	if !Ours(o.Data) {
		return errors.New(Name + " is not anarchy's probe; remove it by hand")
	}
	if err := c.Delete(ctx, coll, Name, o.ETag); err != nil && !errors.Is(err, caldav.ErrNotFound) {
		return fmt.Errorf("delete probe: %w", err)
	}
	return nil
}

// unexpected is the error of a step that had to be refused with the status
// want but got something else: success (got is nil) or another error.
func unexpected(step, want string, got error) error {
	if got == nil {
		return fmt.Errorf("%s: want %s, got success", step, want)
	}
	return fmt.Errorf("%s: want %s, got: %w", step, want, got)
}

// Run probes the four features in coll and leaves nothing behind: a probe
// left by an earlier run is removed first, and the probe is removed again
// at the end, also after a failed step.
func Run(ctx context.Context, c Calendar, coll string) (err error) {
	if err := remove(ctx, c, coll); err != nil {
		return fmt.Errorf("leftover: %w", err)
	}
	defer func() {
		// After a failed step; on success the probe is gone already (the
		// last step checks that). Should this fail too, the next check
		// removes the leftover first.
		if err != nil {
			_ = remove(context.WithoutCancel(ctx), c, coll) // err, the step's error, is the one to report
		}
	}()

	// PUT with If-None-Match: * creates; a second one gets 412.
	if _, err := c.Put(ctx, coll, Name, object(0), ""); err != nil {
		return fmt.Errorf("PUT If-None-Match: *: %w", err)
	}
	if _, err := c.Put(ctx, coll, Name, object(0), ""); !errors.Is(err, caldav.ErrPrecondition) {
		return unexpected("PUT If-None-Match: * over an existing object", "412", err)
	}

	// calendar-query with time-range and server-side expand: exactly the two
	// instances, in UTC, without RRULE (the parser refuses an RRULE).
	evs, err := c.Query(ctx, coll, first.Add(-time.Hour), first.Add(48*time.Hour))
	if errors.Is(err, caldav.ErrNotExpanded) {
		return errors.New("calendar-query: no server-side expand")
	}
	if err != nil {
		return fmt.Errorf("calendar-query: %w", err)
	}
	var got []time.Time
	for _, e := range evs {
		if e.UID == UID {
			if e.AllDay || !e.Transparent || e.End.Sub(e.Start) != 30*time.Minute {
				return errors.New("calendar-query: probe instance changed by the server")
			}
			got = append(got, e.Start)
		}
	}
	sort.Slice(got, func(i, j int) bool { return got[i].Before(got[j]) })
	if len(got) != 2 || !got[0].Equal(first) || !got[1].Equal(first.Add(24*time.Hour)) {
		return fmt.Errorf("calendar-query: want the 2 expanded instances, got %d", len(got))
	}

	// PUT and DELETE with If-Match: the current ETag works, an old one gets
	// 412, and the update changes the ETag.
	o1, err := c.Get(ctx, coll, Name)
	if err != nil {
		return fmt.Errorf("GET: %w", err)
	}
	if _, err := c.Put(ctx, coll, Name, object(1), o1.ETag); err != nil {
		return fmt.Errorf("PUT If-Match: %w", err)
	}
	o2, err := c.Get(ctx, coll, Name)
	if err != nil {
		return fmt.Errorf("GET: %w", err)
	}
	if o2.ETag == o1.ETag {
		return errors.New("PUT If-Match: the ETag did not change")
	}
	if _, err := c.Put(ctx, coll, Name, object(2), o1.ETag); !errors.Is(err, caldav.ErrPrecondition) {
		return unexpected("PUT with an old If-Match", "412", err)
	}
	if err := c.Delete(ctx, coll, Name, o1.ETag); !errors.Is(err, caldav.ErrPrecondition) {
		return unexpected("DELETE with an old If-Match", "412", err)
	}
	if err := c.Delete(ctx, coll, Name, o2.ETag); err != nil {
		return fmt.Errorf("DELETE If-Match: %w", err)
	}
	if _, err := c.Get(ctx, coll, Name); !errors.Is(err, caldav.ErrNotFound) {
		return unexpected("GET after DELETE", "404", err)
	}
	return nil
}
