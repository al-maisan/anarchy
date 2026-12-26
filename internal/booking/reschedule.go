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
	"github.com/al-maisan/anarchy/internal/slots"
)

// The state, actors and mails of a move (design 3.19).
const (
	Rescheduling = "rescheduling"

	ActorGuest = "guest"
	ActorHost  = "host"

	MailMoved           = "moved"            // to the guest: METHOD:REQUEST with the new SEQUENCE, the new links
	MailMovedNotice     = "moved_notice"     // to the tenant: moved from … to …, the tenant's links
	MailMoveFailed      = "move_failed"      // to the mover: not moved, the original time stands
	MailMoveReply       = "move_reply"       // to the mover: the event is at another time, please reply
	MailMoveUnconfirmed = "move_unconfirmed" // to the mover: the move could not be confirmed yet
	MailMoveLate        = "move_late"        // to the link's holder: too late to move
	MailMoveMax         = "move_max"         // to the guest: moved the most times allowed
	MailMoveOld         = "move_old"         // to the link's holder: an old link, use the latest mail
	MailMoveGone        = "move_gone"        // to the guest: the booking no longer exists
	hostMail            = "_host"            // suffix: the same mail to the tenant (a host move or link)

	movePuts     = 3             // PUTs per move
	moveDeadline = 2 * time.Hour // after the start of a move; never past the old or the new start
	moveTries    = 5             // reschedule entries per request per day, guest and host each
	oldLinks     = 3             // older generations whose links get the "use your latest mail" mail
	mailDay      = 24 * time.Hour
)

// Move is a move in rescheduling, or the last move done (only From, To
// and Actor are kept then).
type Move struct {
	From        string `json:"from"`
	To          string `json:"to"`
	ETag        string `json:"etag,omitempty"`
	PutAttempts int    `json:"put_attempts,omitempty"` // counted before each PUT
	StartedMS   int64  `json:"started_ms,omitempty"`
	Actor       string `json:"actor"`          // ActorGuest or ActorHost
	Late        bool   `json:"late,omitempty"` // past the deadline: the mail and the alert are out
}

// moveLink finds which reschedule link t is: how many generations it is
// behind gen (0..oldLinks) and whether it is the tenant's.
func moveLink(tk []byte, t, id string, gen uint64) (back uint64, host, ok bool) {
	for back = 0; back <= oldLinks && back <= gen; back++ {
		for _, p := range []keys.Purpose{keys.Reschedule, keys.HostReschedule} {
			if got, ok := keys.Verify(tk, t, p, gen-back); ok && got == id {
				return back, p == keys.HostReschedule, true
			}
		}
	}
	return 0, false, false
}

// reschedule applies a reschedule entry (design 3.19 steps 1–4): token,
// checks, a GET of the event, a fresh busy read, the state write, one PUT
// with If-Match. Failures that the mover must hear of get one mail per
// kind per request per day; the rest is dropped silently (no oracle).
func (m *Machine) reschedule(ctx context.Context, rs []*req, p core.Pending, rep *Report) error {
	r, tk := lookup(&m.T, rs, p.Entry.Token, rep)
	if r == nil {
		return nil
	}
	back, host, ok := moveLink(tk, p.Entry.Token, r.ID, r.d.Generation)
	if !ok {
		rep.drop("token")
		return nil
	}
	actor := ActorGuest
	if host {
		actor = ActorHost
	}
	now := m.Now()
	switch {
	case m.NoMove:
		rep.drop("paused")
		return nil
	case r.State != Booked: // a move or a cancel under way, or not (or no longer) booked
		rep.drop("state")
		return nil
	case back == 1 && r.d.LastMove != nil && r.d.LastMove.To == p.Entry.Slot:
		rep.drop("repeat") // a repeat of the last move
		return nil
	case !try(tries(&r.d, host), now):
		rep.drop("tries")
		return nil
	}
	start, _, _ := slotenc.Parse(r.d.Slot)
	refuse := ""
	switch {
	case back > 0:
		refuse = MailMoveOld
	case !now.Add(m.T.MoveNotice).Before(start):
		refuse = MailMoveLate
	case !host && r.d.RescheduleCount >= uint64(max(m.T.MaxMoves, 0)):
		refuse = MailMoveMax
	}
	if refuse != "" {
		notify(&r.d, refuse, actor, now)
		rep.drop(refuse)
		return m.save(r)
	}
	to, slot, ok := slotenc.Parse(p.Entry.Slot)
	if !ok || p.Entry.Slot == r.d.Slot || !m.slotOffered(p.Entry.Slot, now) {
		rep.drop("slot") // the slot is no longer offered: no mail (the page says so)
		return m.save(r)
	}
	o, ev, err := m.readEvent(ctx, r)
	switch {
	case errors.Is(err, caldav.ErrNotFound):
		rep.drop("event_gone") // the gone pass decides, with its mass check
		return m.save(r)
	case errors.Is(err, errUnreadable) || err == nil && !at(ev, r.d.Slot):
		notify(&r.d, MailMoveReply, actor, now) // the event is not at the booked time
		rep.drop("event_time")
		return m.save(r)
	case err != nil:
		notify(&r.d, MailMoveFailed, actor, now)
		rep.drop("caldav")
		return m.save(r)
	}
	free, err := m.free(ctx, rs, r, to, slot)
	if err != nil {
		notify(&r.d, MailMoveFailed, actor, now)
		rep.drop("caldav")
		return m.save(r)
	}
	if !free {
		rep.drop("taken") // no mail: the page says "the time may be taken"
		return m.save(r)
	}
	// The calendar reads take time: check both starts again by the clock
	// now, so no move begins that could send no PUT.
	switch late := m.Now(); {
	case !late.Add(m.T.MoveNotice).Before(start):
		notify(&r.d, MailMoveLate, actor, late)
		rep.drop(MailMoveLate)
		return m.save(r)
	case !late.Before(to):
		rep.drop("slot") // started: no mail, as for a slot no longer offered
		return m.save(r)
	}
	r.State = Rescheduling
	r.d.Move = &Move{From: r.d.Slot, To: p.Entry.Slot, ETag: o.ETag, PutAttempts: 1, StartedMS: now.UnixMilli(), Actor: actor}
	if err := m.save(r); err != nil {
		return err
	}
	rep.Moving++
	return m.movePut(ctx, r, rep)
}

// tries is the entry list of the guest or the host: each has its own
// moveTries, so neither can use up the other's (design 3.19 step 1).
func tries(d *Data, host bool) *[]int64 {
	if host {
		return &d.HostMoveTries
	}
	return &d.MoveTries
}

// try counts a reschedule entry: at most moveTries per list per day.
func try(list *[]int64, now time.Time) bool {
	keep := (*list)[:0]
	for _, ms := range *list {
		if now.Sub(time.UnixMilli(ms)) < mailDay {
			keep = append(keep, ms)
		}
	}
	*list = keep
	if len(keep) >= moveTries {
		return false
	}
	*list = append(*list, now.UnixMilli())
	return true
}

// notify makes a move failure mail due, to the tenant for a host move or
// link: at most one per kind per request per day.
func notify(d *Data, kind, actor string, now time.Time) {
	if actor == ActorHost && kind != MailMoveMax && kind != MailMoveGone {
		kind += hostMail
	}
	if last, ok := d.Notified[kind]; d.Mails[kind] == "due" || ok && now.Sub(time.UnixMilli(last)) < mailDay {
		return
	}
	if d.Notified == nil {
		d.Notified = map[string]int64{}
	}
	d.Notified[kind] = now.UnixMilli()
	rearm(d, kind)
}

// rearm makes a mail due again, also one sent before. A mail still due
// keeps its attempt record: a send in flight is still counted (budgets)
// and backs off; the newest state goes out.
func rearm(d *Data, kind string) {
	if d.Mails == nil {
		d.Mails = map[string]string{}
	}
	d.Mails[kind] = "due"
}

var errUnreadable = errors.New("not one readable event of this request")

// readEvent GETs a request's event: exactly one event, the request's UID,
// a timed event, and an ETag for the If-Match.
func (m *Machine) readEvent(ctx context.Context, r *req) (*caldav.Object, caldav.Event, error) {
	o, err := m.Cal.Get(ctx, m.T.Bookings, r.ID+".ics")
	if err != nil {
		return nil, caldav.Event{}, err
	}
	evs, err := caldav.ParseCalendar(o.Data)
	if err != nil || len(evs) != 1 || evs[0].UID != r.ID || evs[0].AllDay || o.ETag == "" {
		return nil, caldav.Event{}, errUnreadable
	}
	return o, evs[0], nil
}

// at reports whether an event is at a slot: the same start and end.
func at(e caldav.Event, slot string) bool {
	s, l, ok := slotenc.Parse(slot)
	return ok && e.Start.Equal(s) && e.End.Equal(s.Add(l))
}

// target is the request as it is once its move is done: the new slot,
// sequence and generation + 1, and a guest move counted.
func target(r *req) *req {
	d := r.d
	d.Slot = d.Move.To
	d.Sequence++
	d.Generation++
	if d.Move.Actor != ActorHost {
		d.RescheduleCount++
	}
	return &req{r.Request, d}
}

// movePut writes the whole event of the target state with If-Match. Its
// callers check the starts (reschedule) or the deadline (moveDecide).
func (m *Machine) movePut(ctx context.Context, r *req, rep *Report) error {
	data, err := m.event(target(r))
	if err != nil {
		return err
	}
	if _, err := m.Cal.Put(ctx, m.T.Bookings, r.ID+".ics", data, r.d.Move.ETag); err == nil {
		return m.moved(ctx, r, rep)
	}
	return m.moveDecide(ctx, r, rep)
}

// moveDecide decides a move by the event's time only (design 3.19 steps 5
// and 6; also the resume after a crash): at the target → moved; at the old
// time → PUT again with the ETag just read, at most movePuts in all and
// before the deadline, else back to the old slot; at a third time → back
// to the old slot (in the state) with "please reply"; a clean 404 →
// cancelled. Without a clean GET the request stays.
func (m *Machine) moveDecide(ctx context.Context, r *req, rep *Report) error {
	mv := r.d.Move
	o, ev, err := m.readEvent(ctx, r)
	switch {
	case errors.Is(err, caldav.ErrNotFound):
		return m.moveGone(r, rep)
	case errors.Is(err, errUnreadable):
		rep.Alerts = append(rep.Alerts, "move_unreadable")
		return m.moveWait(r, rep)
	case err != nil:
		return m.moveWait(r, rep)
	case at(ev, mv.To):
		return m.moved(ctx, r, rep)
	case !at(ev, mv.From):
		return m.moveEnd(ctx, r, rep, MailMoveReply)
	case mv.PutAttempts < movePuts && m.Now().Before(m.moveDeadline(r)):
		mv.ETag = o.ETag
		mv.PutAttempts++
		if err := m.save(r); err != nil {
			return err
		}
		return m.movePut(ctx, r, rep)
	}
	return m.moveEnd(ctx, r, rep, MailMoveFailed)
}

// moveDeadline: no PUT once either slot has started (a PUT into a started
// target would move the booking into the past, its mails dropped as past).
func (m *Machine) moveDeadline(r *req) time.Time {
	d := time.UnixMilli(r.d.Move.StartedMS).Add(moveDeadline)
	for _, id := range []string{r.d.Move.From, r.d.Move.To} {
		if s, _, ok := slotenc.Parse(id); ok && s.Before(d) {
			d = s
		}
	}
	return d
}

// moveWait keeps a request in rescheduling; past the deadline once one
// mail to the mover and an alert. It stays until a clean GET decides, also
// past the old start: the PUT may have worked.
func (m *Machine) moveWait(r *req, rep *Report) error {
	mv := r.d.Move
	if mv.Late || m.Now().Before(m.moveDeadline(r)) {
		return nil
	}
	mv.Late = true
	notify(&r.d, MailMoveUnconfirmed, mv.Actor, m.Now())
	rep.Alerts = append(rep.Alerts, "move_unconfirmed")
	return m.save(r)
}

// moved ends a move at the target: the new state and both mails.
func (m *Machine) moved(ctx context.Context, r *req, rep *Report) error {
	mv := r.d.Move
	r.d = target(r).d
	r.d.Move, r.d.LastMove = nil, &Move{From: mv.From, To: mv.To, Actor: mv.Actor}
	r.State = Booked
	rearm(&r.d, MailMoved)
	rearm(&r.d, MailMovedNotice)
	rep.Moved++
	return m.moveDone(ctx, r, rep)
}

// moveEnd ends a move at the old slot, with a mail to the mover.
func (m *Machine) moveEnd(ctx context.Context, r *req, rep *Report, kind string) error {
	actor := r.d.Move.Actor
	r.d.Move, r.State = nil, Booked
	notify(&r.d, kind, actor, m.Now())
	rep.Unmoved++
	return m.moveDone(ctx, r, rep)
}

// moveDone saves a decided move; a cancel that came during it runs now.
func (m *Machine) moveDone(ctx context.Context, r *req, rep *Report) error {
	if !r.d.CancelPending {
		return m.save(r)
	}
	r.d.CancelPending = false
	r.State, r.d.CancelMS = Cancelling, m.Now().UnixMilli()
	if err := m.save(r); err != nil {
		return err
	}
	return m.removeEvent(ctx, r, rep)
}

// moveGone: the event is gone (clean 404) during a move: cancelled. The
// guest is told for a guest move; for a host move the tenant gets the
// notice of design 3.5 step 1.
func (m *Machine) moveGone(r *req, rep *Report) error {
	actor := r.d.Move.Actor
	r.d.Move, r.d.CancelPending, r.State = nil, false, Cancelled
	if actor == ActorHost {
		due(&r.d, MailGoneNotice)
	} else {
		due(&r.d, MailMoveGone)
	}
	rep.Gone++
	return m.save(r)
}

// Held lists the slots a tenant's requests hold outside the calendar's own
// events (the target of a move): busy in the pushed slots (design 3.19).
func Held(store *core.Store) ([]slots.Interval, error) {
	rs, err := loadAll(store)
	if err != nil {
		return nil, err
	}
	var out []slots.Interval
	for _, r := range rs {
		out = append(out, holds(r)...)
	}
	return out, nil
}
