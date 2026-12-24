// SPDX-License-Identifier: AGPL-3.0-or-later

package booking

import (
	"context"
	"errors"
	"time"

	"github.com/al-maisan/anarchy/internal/caldav"
	"github.com/al-maisan/anarchy/internal/core"
	"github.com/al-maisan/anarchy/internal/keys"
	"github.com/al-maisan/anarchy/internal/slotenc"
)

// The states and mails of a cancel (design 3.5 steps 1 and 5, 3.12).
const (
	Cancelling = "cancelling"
	Cancelled  = "cancelled"

	MailCancel       = "cancel"        // to the guest: METHOD:CANCEL, SEQUENCE + 1
	MailCancelNotice = "cancel_notice" // to the tenant: the booking was cancelled
	MailGoneNotice   = "gone_notice"   // to the tenant: the event is gone, the guest was not told
	MailCancelFailed = "cancel_failed" // to whoever cancelled: could not cancel, try again or reply

	cancelDeadline = 2 * time.Hour // a cancel that cannot reach CalDAV (3.12); never past the start
	goneMassLimit  = 2             // more gone events in one pass: change nothing (3.13)
)

// PauseGoneMass is the pause reason after a gone pass found more than
// goneMassLimit gone events (design 3.13).
const PauseGoneMass = "gone_mass"

// cancel applies a cancel entry (design 3.5 step 5): only from booked and
// before the start (by the entry's intake time); cancelling is written
// first, then the event is removed. The token is the guest's or the
// tenant's (host-cancel).
func (m *Machine) cancel(ctx context.Context, rs []*req, p core.Pending, rep *Report) error {
	r, tk := lookup(&m.T, rs, p.Entry.Token, rep)
	if r == nil {
		return nil
	}
	host := false
	if got, ok := keys.Verify(tk, p.Entry.Token, keys.Cancel, 0); !ok || got != r.ID {
		if got, ok := keys.Verify(tk, p.Entry.Token, keys.HostCancel, 0); !ok || got != r.ID {
			rep.drop("token")
			return nil
		}
		host = true
	}
	if start, _, ok := slotenc.Parse(r.d.Slot); r.State == Rescheduling && ok && p.At.Before(start) {
		if r.d.CancelPending { // a repeat: the first cancel stands, as outside a move
			rep.drop("state")
			return nil
		}
		r.d.CancelPending, r.d.CancelHost = true, host // runs once the move is decided (design 3.19 step 7)
		return m.save(r)
	}
	switch err := m.begin(r, p.At, host); {
	case errors.Is(err, ErrNotBooked), errors.Is(err, ErrStarted):
		rep.drop("state") // a repeat (also in cancelling), or too late
		return nil
	case err != nil:
		return err
	}
	return m.removeEvent(ctx, r, rep)
}

// The refusals of a cancel (design 3.5 step 5).
var (
	ErrNotBooked = errors.New("only a booked request can be cancelled")
	ErrStarted   = errors.New("the booking has started")
)

// begin starts a cancel: only from booked and before the start, as of at;
// cancelling is written first.
func (m *Machine) begin(r *req, at time.Time, host bool) error {
	start, _, ok := slotenc.Parse(r.d.Slot)
	switch {
	case r.State != Booked:
		return ErrNotBooked
	case !ok || !at.Before(start):
		return ErrStarted
	}
	r.State, r.d.CancelMS, r.d.CancelHost = Cancelling, m.Now().UnixMilli(), host
	return m.save(r)
}

// CancelRequest is the operator's cancel of one booking (`anarchy cancel
// --request`, design 3.16), run under core's lock: the rule of a cancel
// link, as of now, recorded as a host cancel (the guest is told the host
// cancelled; a failure mail goes to the tenant). It only writes
// cancelling: core's next turn of the tenant removes the event and marks
// the mails due, as for a cancel resumed after a crash.
func (m *Machine) CancelRequest(id string) error {
	r, err := m.Store.Load(id)
	if err != nil {
		return err
	}
	x, err := decode(r)
	if err != nil {
		return err
	}
	return m.begin(x, m.Now(), true)
}

// removeEvent removes the event of a request in cancelling (also when it
// is resumed): GET first; 404 → already gone; DELETE with If-Match, one
// retry with the new ETag after a 412. Any other error: no change, up to
// the deadline.
func (m *Machine) removeEvent(ctx context.Context, r *req, rep *Report) error {
	for try := 0; try < 2; try++ {
		o, err := m.Cal.Get(ctx, m.T.Bookings, r.ID+".ics")
		switch {
		case errors.Is(err, caldav.ErrNotFound):
			return m.cancelled(r, rep)
		case err != nil:
			return m.cancelWait(r, rep)
		}
		err = m.Cal.Delete(ctx, m.T.Bookings, r.ID+".ics", o.ETag)
		switch {
		case err == nil, errors.Is(err, caldav.ErrNotFound):
			return m.cancelled(r, rep)
		case !errors.Is(err, caldav.ErrPrecondition):
			return m.cancelWait(r, rep)
		}
	}
	return m.cancelWait(r, rep) // a second 412: tried again in the next run
}

// cancelled ends a cancel: the guest's METHOD:CANCEL mail (SEQUENCE + 1)
// and the tenant's notice.
func (m *Machine) cancelled(r *req, rep *Report) error {
	r.State = Cancelled
	r.d.Sequence++
	due(&r.d, MailCancel)
	due(&r.d, MailCancelNotice)
	rep.Cancelled++
	return m.save(r)
}

// cancelWait keeps a request in cancelling until its deadline: 2 hours
// after the cancel, never past the start. Then it goes back to booked (the
// event still exists), with a mail to whoever cancelled and an alert
// (design 3.12).
func (m *Machine) cancelWait(r *req, rep *Report) error {
	start, _, ok := slotenc.Parse(r.d.Slot)
	deadline := time.UnixMilli(r.d.CancelMS).Add(cancelDeadline)
	if ok && start.Before(deadline) {
		deadline = start
	}
	if m.Now().Before(deadline) {
		return nil
	}
	r.State = Booked
	if r.d.Mails == nil {
		r.d.Mails = map[string]string{}
	}
	r.d.Mails[MailCancelFailed] = "due" // once per failed cancel
	rep.Alerts = append(rep.Alerts, "cancel_deadline")
	return m.save(r)
}

// Gone is the gone-event pass (design 3.5 step 1, 3.13). seen holds the
// UIDs of the slot refresh's read of the bookings collection; each booked
// or cancelling request with a future start that is not in it is checked
// with one GET, and only a clean 404 counts. More than goneMassLimit gone
// in one pass change nothing and return PauseGoneMass.
func (m *Machine) Gone(ctx context.Context, seen map[string]bool) (Report, string, error) {
	var rep Report
	rs, err := m.load()
	if err != nil {
		return rep, "", err
	}
	now := m.Now()
	var gone []*req
	for _, r := range rs {
		start, _, ok := slotenc.Parse(r.d.Slot)
		if (r.State != Booked && r.State != Cancelling) || !ok || !start.After(now) || seen[r.ID] {
			continue
		}
		if ctx.Err() != nil {
			return rep, "", nil // the rest in the next pass; nothing changed yet
		}
		if _, err := m.Cal.Get(ctx, m.T.Bookings, r.ID+".ics"); errors.Is(err, caldav.ErrNotFound) {
			gone = append(gone, r)
		}
	}
	if len(gone) > goneMassLimit {
		rep.Alerts = append(rep.Alerts, PauseGoneMass)
		return rep, PauseGoneMass, nil
	}
	for _, r := range gone {
		if r.State == Cancelling { // the guest asked for it: the normal cancel mails
			err = m.cancelled(r, &rep)
		} else { // the tenant removed it: only the tenant is told
			r.State = Cancelled
			due(&r.d, MailGoneNotice)
			rep.Gone++
			err = m.save(r)
		}
		if err != nil {
			return rep, "", err
		}
	}
	return rep, "", nil
}
