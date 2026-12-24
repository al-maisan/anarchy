// SPDX-License-Identifier: AGPL-3.0-or-later

package booking

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/al-maisan/anarchy/internal/caldav"
	"github.com/al-maisan/anarchy/internal/core"
	"github.com/al-maisan/anarchy/internal/slotenc"
)

// Retention is how long a tenant's data is kept (design 3.20).
type Retention struct {
	Requests    time.Duration // request state after the slot (retention.requests)
	Unconfirmed time.Duration // an expired request after its intake (retention.unconfirmed)
	Events      time.Duration // the booking event after the slot; 0 = keep it (keep_events)
}

// RetainReport counts what a clean-up did.
type RetainReport struct {
	States, Events int      // deleted
	Alerts         []string // kinds only
}

// Retain is the clean-up of design 3.5 step 7, in the tenant's turn and
// never in a run that saw a clock step (the caller checks that). It
// deletes, each only once its time has passed:
//   - an expired request, Unconfirmed after its intake;
//   - a booking event, Events after the slot, but no later than its
//     request state goes (core can find and check the event only through
//     that state): fetched first, deleted only when it is the one core
//     wrote (one event, UID = request ID, core's mark of the stored state)
//     and only with If-Match on the ETag it read; without the key of the
//     request's epoch the event and the state wait;
//   - a booked, taken, failed or cancelled request, Requests after the
//     slot, a booked one only after its event is done (a cancelled one has
//     no event left: the cancel removed it, or it was gone).
//
// A request in cancelling is never deleted: its event may still be there.
// Nor is one the limits still count (held, limits.go): the counts are
// derived from the request files.
//
// Requests in any other state are never touched. One unreadable request
// stops the whole clean-up of the tenant (no action on a partial view).
func Retain(ctx context.Context, t *Tenant, store *core.Store, cal Calendar, now time.Time, ret Retention) (RetainReport, error) {
	var rep RetainReport
	if ret.Requests <= 0 || ret.Unconfirmed <= 0 || ret.Events < 0 {
		return rep, errors.New("retention: bad times")
	}
	rs, err := loadAll(store)
	if err != nil {
		return rep, err
	}
	for _, r := range rs {
		if ctx.Err() != nil {
			return rep, nil // the rest waits for the next turn
		}
		var end time.Time
		if r.State == Booked || r.State == Taken || r.State == Failed || r.State == Cancelled {
			start, slot, ok := slotenc.Parse(r.d.Slot)
			if !ok {
				rep.Alerts = append(rep.Alerts, "retain_bad_slot")
				continue // never delete what cannot be dated
			}
			end = start.Add(slot)
		}
		held := held(r, now) // the limits still count it: its file stays
		switch r.State {
		case Expired:
			if !held && !now.Before(time.UnixMilli(r.IntakeMS).Add(ret.Unconfirmed)) {
				if err := store.Delete(r.ID); err != nil {
					return rep, err
				}
				rep.States++
			}
		case Taken, Failed, Cancelled:
			if !held && !now.Before(end.Add(ret.Requests)) {
				if err := store.Delete(r.ID); err != nil {
					return rep, err
				}
				rep.States++
			}
		case Booked:
			if ret.Events != 0 && !r.d.EventDone && !now.Before(end.Add(min(ret.Events, ret.Requests))) {
				res, err := deleteEvent(ctx, t, cal, r, now)
				if err != nil {
					return rep, err
				}
				switch res {
				case eventChanged:
					continue // changed since the read: next turn
				case eventDeleted:
					rep.Events++
				case eventNotOurs:
					rep.Alerts = append(rep.Alerts, "retain_event_kept")
				case eventNoKey:
					rep.Alerts = append(rep.Alerts, "retain_event_nokey")
					continue // core's own event: it and the state wait for the key
				}
				r.d.EventDone = true
				if err := saveReq(store, r); err != nil {
					return rep, err
				}
			}
			if !held && !now.Before(end.Add(ret.Requests)) && (ret.Events == 0 || r.d.EventDone) {
				if err := store.Delete(r.ID); err != nil {
					return rep, err
				}
				rep.States++
			}
		}
	}
	return rep, nil
}

type eventResult int

const (
	eventDeleted eventResult = iota
	eventGone                // 404: deleted by someone else
	eventNotOurs             // not the event core wrote: kept
	eventNoKey               // no master key for the request's epoch: cannot be checked yet
	eventChanged             // 412: changed since the read; tried again later
)

// deleteEvent deletes a booked request's event when it is the one core
// wrote, with If-Match on the ETag it read.
func deleteEvent(ctx context.Context, t *Tenant, cal Calendar, r *req, now time.Time) (eventResult, error) {
	ev, err := eventOf(t, r, now)
	if err != nil {
		return eventNoKey, nil // no key for its epoch (retired or missing)
	}
	name := r.ID + ".ics"
	obj, err := cal.Get(ctx, t.Bookings, name)
	if errors.Is(err, caldav.ErrNotFound) {
		return eventGone, nil
	}
	if err != nil {
		return 0, err
	}
	evs, err := caldav.ParseCalendar(obj.Data)
	if err != nil || len(evs) != 1 || evs[0].UID != r.ID || !hasLine(obj.Data, "X-ANARCHY-MARK:"+ev.Mark) {
		return eventNotOurs, nil
	}
	switch err := cal.Delete(ctx, t.Bookings, name, obj.ETag); {
	case err == nil:
		return eventDeleted, nil
	case errors.Is(err, caldav.ErrNotFound):
		return eventGone, nil
	case errors.Is(err, caldav.ErrPrecondition):
		return eventChanged, nil
	default:
		return 0, err
	}
}

// hasLine reports whether data holds want as one whole content line: at
// the start of a line, not continued by a folded line.
func hasLine(data, want string) bool {
	lines := strings.Split(strings.ReplaceAll(data, "\r\n", "\n"), "\n")
	for i, l := range lines {
		if l == want && (i+1 == len(lines) || !strings.HasPrefix(lines[i+1], " ") && !strings.HasPrefix(lines[i+1], "\t")) {
			return true
		}
	}
	return false
}
