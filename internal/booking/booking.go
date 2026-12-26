// SPDX-License-Identifier: AGPL-3.0-or-later

// Package booking is the booking state machine of anarchy-core (design 3.5
// steps 1–5, 3.13 state details): a new request, its confirm, the event
// write, the cancel, the gone-event pass and the resume after a crash. Mails are only marked as due here;
// the send phase sends them.
package booking

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/al-maisan/anarchy/internal/caldav"
	"github.com/al-maisan/anarchy/internal/core"
	"github.com/al-maisan/anarchy/internal/fields"
	"github.com/al-maisan/anarchy/internal/keys"
	"github.com/al-maisan/anarchy/internal/mail"
	"github.com/al-maisan/anarchy/internal/slotenc"
	"github.com/al-maisan/anarchy/internal/slots"
	"github.com/al-maisan/anarchy/internal/syncapi"
)

// The request states of this part of the machine.
const (
	New         = "new"
	ConfirmSent = "confirm_sent"
	Confirmed   = "confirmed"
	Booking     = "booking"
	Booked      = "booked"
	Expired     = "expired"
	Taken       = "taken"
	Failed      = "failed"
)

// The mails a request can have due (the send phase sends them and marks
// them "sent").
const (
	MailConfirm     = "confirm"      // to the guest: the confirm link
	MailBooked      = "booked"       // to the guest: the event and the links
	MailNotice      = "notice"       // to the tenant: the new booking
	MailTaken       = "taken"        // to the guest: no longer available
	MailFailed      = "failed"       // to the guest: could not be booked
	MailExpiredLink = "expired_link" // to the guest: the confirm link has expired
	MailReplaced    = "replaced"     // to the guest: the link was replaced by a newer request
)

const (
	noticeTolerance = 10 * time.Minute // on the minimum notice, at intake (3.5 step 2)
	confirmDeadline = 2 * time.Hour    // a confirmed request that cannot reach CalDAV (3.5 step 3)
)

// Data is the booking part of a request's state (core.Request.Data).
type Data struct {
	BookID          string              `json:"book_id"` // the browser's id, for the dedupe
	Slot            string              `json:"slot"`
	Name            string              `json:"name"`
	Email           string              `json:"email"`
	Note            string              `json:"note,omitempty"`
	ConfirmSentMS   int64               `json:"confirm_sent_ms,omitempty"`
	ConfirmMS       int64               `json:"confirm_ms,omitempty"` // intake time of the confirm
	Replaced        bool                `json:"replaced,omitempty"`
	VideoURL        string              `json:"video_url,omitempty"`
	Organizer       string              `json:"organizer,omitempty"`
	OrganizerName   string              `json:"organizer_name,omitempty"`
	Sequence        uint64              `json:"sequence"`
	Generation      uint64              `json:"generation"`
	RescheduleCount uint64              `json:"reschedule_count"`
	Mails           map[string]string   `json:"mails,omitempty"`           // kind → "due", "sent" or "ended" (never sent)
	Attempts        map[string]*Attempt `json:"attempts,omitempty"`        // kind → its attempt record (send.go)
	DNSTries        int                 `json:"dns_tries,omitempty"`       // domain checks that timed out
	EventDone       bool                `json:"event_done,omitempty"`      // retention: the booking event was deleted, was gone, or is not core's (retain.go)
	CancelMS        int64               `json:"cancel_ms,omitempty"`       // when cancelling began (its deadline, cancel.go)
	CancelHost      bool                `json:"cancel_host,omitempty"`     // the tenant cancelled (host-cancel link)
	Move            *Move               `json:"move,omitempty"`            // the move in rescheduling (reschedule.go)
	LastMove        *Move               `json:"last_move,omitempty"`       // the last successful move
	CancelPending   bool                `json:"cancel_pending,omitempty"`  // a cancel came during the move: run once it is decided
	MoveTries       []int64             `json:"move_tries,omitempty"`      // guest reschedule entries of the last day (ms)
	HostMoveTries   []int64             `json:"host_move_tries,omitempty"` // host reschedule entries of the last day (ms)
	Notified        map[string]int64    `json:"notified,omitempty"`        // move failure mail → when it was last made due (ms)
	Counted         []Count             `json:"counted,omitempty"`         // counted sends (limits.go)
}

// Calendar is what the machine needs of the CalDAV client.
type Calendar interface {
	Query(ctx context.Context, collection string, from, to time.Time) ([]caldav.Event, error)
	Get(ctx context.Context, collection, name string) (*caldav.Object, error)
	Put(ctx context.Context, collection, name, data, ifMatch string) (string, error)
	Delete(ctx context.Context, collection, name, ifMatch string) error
}

// Tenant is one tenant's settings as the machine needs them.
type Tenant struct {
	Name            string
	Title           string
	DisplayName     string // ORGANIZER's name
	Sender          string // ORGANIZER's address, stored per booking
	Busy, Bookings  string // collections
	Params          slots.Params
	ConfirmLifetime time.Duration
	VideoTemplate   string        // "" = no video rooms
	MaxMoves        int           // guest moves per booking (design 3.20)
	MoveNotice      time.Duration // notice for moving
	Masters         keys.Masters
	Epoch           int // the current epoch: new requests use it
	Caps            Caps
}

// Machine runs one tenant's turn.
type Machine struct {
	T      Tenant
	Store  *core.Store
	Cal    Calendar
	Now    func() time.Time
	NewID  func() (string, error)
	Done   func(hash string) error // deletes an intake copy (core.Intake.Done)
	Off    bool                    // new bookings off: the page is paused (design 3.18)
	NoMove bool                    // new moves off too: paused for a reason that stops moves (design 3.18)
	Free   []string                // the slots offered at the last refresh, nil without a slot list (the booking caps at confirm)
	Guard  Guard                   // the never-mail list and the service-wide address count
}

// Report counts what a turn did, and the alerts it raised (kinds only).
type Report struct {
	Added, Confirmed, Booked, Taken, Failed int
	Cancelled, Gone, NoMail, Moved, Unmoved int            // Unmoved: a move that ended at the old time
	Moving                                  int            // moves started (their target is now held)
	Dropped                                 map[string]int // by reason
	Alerts                                  []string
}

func (r *Report) drop(reason string) {
	if r.Dropped == nil {
		r.Dropped = map[string]int{}
	}
	r.Dropped[reason]++
}

type req struct {
	*core.Request
	d Data
}

func (m *Machine) load() ([]*req, error) { return loadAll(m.Store) }

// loadAll reads every request of a tenant; one unreadable file fails all,
// so nothing acts on a partial view of the tenant.
func loadAll(store *core.Store) ([]*req, error) {
	ids, err := store.IDs()
	if err != nil {
		return nil, err
	}
	var rs []*req
	for _, id := range ids {
		r, err := store.Load(id)
		if err != nil {
			return nil, err // never act on a partial view of the tenant
		}
		x, err := decode(r)
		if err != nil {
			return nil, err
		}
		rs = append(rs, x)
	}
	return rs, nil
}

func decode(r *core.Request) (*req, error) {
	var d Data
	dec := json.NewDecoder(bytes.NewReader(r.Data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&d); err != nil || (r.State == Rescheduling) != (d.Move != nil) {
		return nil, fmt.Errorf("request %s: malformed booking data", r.ID)
	}
	return &req{r, d}, nil
}

func (m *Machine) save(r *req) error { return saveReq(m.Store, r) }

func saveReq(store *core.Store, r *req) error {
	b, err := json.Marshal(r.d)
	if err != nil {
		return err
	}
	r.Data = b
	return store.Save(r.Request)
}

func due(d *Data, kind string) {
	if d.Mails == nil {
		d.Mails = map[string]string{}
	}
	if _, ok := d.Mails[kind]; !ok { // each mail at most once
		d.Mails[kind] = "due"
	}
}

// Sent records a mail as sent; the confirm mail moves the request to
// confirm_sent and starts the link's lifetime (design 3.5 step 2).
func Sent(r *core.Request, kind string, at time.Time) error {
	var d Data
	if json.Unmarshal(r.Data, &d) != nil {
		return errors.New("booking: malformed booking data")
	}
	if d.Mails[kind] != "due" {
		return errors.New("booking: mail not due")
	}
	markSent(&r.State, &d, kind, at)
	b, err := json.Marshal(d)
	r.Data = b
	return err
}

func markSent(state *string, d *Data, kind string, at time.Time) {
	d.Mails[kind] = "sent"
	delete(d.Attempts, kind)
	if kind == MailConfirm && *state == New {
		*state, d.ConfirmSentMS = ConfirmSent, at.UnixMilli()
	}
}

// Turn is one tenant's turn: resume the requests in booking, cancelling
// and rescheduling, then the waiting confirmed ones (in confirm order),
// then apply the new entries, then expire unconfirmed requests.
func (m *Machine) Turn(ctx context.Context, entries []core.Pending) (Report, error) {
	var rep Report
	rs, err := m.load()
	if err != nil {
		return rep, err
	}
	for _, r := range rs {
		var err error
		switch r.State {
		case Booking:
			err = m.resume(ctx, rs, r, &rep)
		case Cancelling:
			err = m.removeEvent(ctx, r, &rep)
		case Rescheduling:
			err = m.moveDecide(ctx, r, &rep)
		}
		if err != nil {
			return rep, err
		}
	}
	var waiting []*req
	for _, r := range rs {
		if r.State == Confirmed {
			waiting = append(waiting, r)
		}
	}
	sort.SliceStable(waiting, func(i, j int) bool { return waiting[i].d.ConfirmMS < waiting[j].d.ConfirmMS })
	for _, r := range waiting {
		if err := m.book(ctx, rs, r, &rep); err != nil {
			return rep, err
		}
	}
	for _, p := range entries {
		if ctx.Err() != nil {
			break // the rest waits for the next run
		}
		var err error
		switch p.Entry.Type {
		case syncapi.TypeBook:
			rs, err = m.newRequest(rs, p, &rep)
		case syncapi.TypeConfirm:
			err = m.confirm(ctx, rs, p, &rep)
		case syncapi.TypeCancel:
			err = m.cancel(ctx, rs, p, &rep)
		case syncapi.TypeNoMail:
			err = m.noMail(p, &rep)
		case syncapi.TypeReschedule:
			err = m.reschedule(ctx, rs, p, &rep)
		default:
			// A type core does not know (the intake checks the types): dropped
			// and counted, so it cannot fill incoming/ and block the bookings.
			rep.drop("type")
		}
		if err != nil {
			return rep, err
		}
		if err := m.Done(p.Hash); err != nil {
			return rep, err
		}
	}
	now := m.Now()
	for _, r := range rs {
		if r.State == ConfirmSent && now.After(time.UnixMilli(r.d.ConfirmSentMS).Add(m.T.ConfirmLifetime)) {
			r.State = Expired
			if err := m.save(r); err != nil {
				return rep, err
			}
		}
	}
	return rep, nil
}

// newRequest checks a book entry again (design 3.7, 3.5 step 2) and stores
// a new request; it replaces the open request of the same address.
func (m *Machine) newRequest(rs []*req, p core.Pending, rep *Report) ([]*req, error) {
	e := p.Entry
	for _, r := range rs {
		if r.d.BookID == e.ID && r.d.Email == e.Email && r.d.Slot == e.Slot {
			rep.drop("repeat")
			return rs, nil
		}
	}
	reason := ""
	switch {
	case !m.slotOffered(e.Slot, p.At.Add(-noticeTolerance)):
		reason = "slot"
	case fields.Text(e.Name, 100) != nil:
		reason = "name"
	case fields.Address(e.Email) != nil:
		reason = "email"
	case e.Note != "" && fields.Text(e.Note, 500) != nil:
		reason = "note"
	}
	if reason == "" {
		reason = m.limit(rs, e.Email, p.At)
	}
	if reason != "" {
		rep.drop(reason)
		return rs, nil
	}
	// Replace first, then save the new one: after a crash in between, the
	// copy is applied again and is no repeat yet.
	key := fields.AddressKey(e.Email)
	for _, r := range rs {
		if (r.State == New || r.State == ConfirmSent) && fields.AddressKey(r.d.Email) == key {
			r.State, r.d.Replaced = Expired, true
			if err := m.save(r); err != nil {
				return rs, err
			}
		}
	}
	id, err := m.NewID()
	if err != nil {
		return rs, err
	}
	n := &req{&core.Request{ID: id, Epoch: m.T.Epoch, State: New, IntakeMS: p.At.UnixMilli()},
		Data{BookID: e.ID, Slot: e.Slot, Name: e.Name, Email: e.Email, Note: e.Note}}
	due(&n.d, MailConfirm)
	if err := m.save(n); err != nil {
		return rs, err
	}
	rep.Added++
	return append(rs, n), nil
}

// slotOffered: the slot is one of the tenant's slots as of at (busy times
// are checked at confirm). A new request passes at less the intake
// tolerance on the minimum notice.
func (m *Machine) slotOffered(id string, at time.Time) bool {
	start, slot, ok := slotenc.Parse(id)
	if !ok || slot != m.T.Params.Slot {
		return false
	}
	for _, s := range slots.Free(m.T.Params, at, nil) {
		if s.Equal(start) {
			return true
		}
	}
	return false
}

// confirm applies a confirm entry (design 3.5 step 3). A confirm counts by
// the time its entry was taken in.
func (m *Machine) confirm(ctx context.Context, rs []*req, p core.Pending, rep *Report) error {
	r, tk := lookup(&m.T, rs, p.Entry.Token, rep)
	if r == nil {
		return nil
	}
	if got, ok := keys.Verify(tk, p.Entry.Token, keys.Confirm, 0); !ok || got != r.ID {
		rep.drop("token")
		return nil
	}
	if r.State == ConfirmSent && p.At.After(time.UnixMilli(r.d.ConfirmSentMS).Add(m.T.ConfirmLifetime)) {
		r.State = Expired
	}
	if r.State == New && r.d.Mails[MailConfirm] == "due" {
		// The mail went out but core stopped before recording it: the
		// valid token proves it was sent. Record it now, so it is not sent
		// again, and take the click.
		r.State, r.d.ConfirmSentMS, r.d.Mails[MailConfirm] = ConfirmSent, p.At.UnixMilli(), "sent"
	}
	switch r.State {
	case ConfirmSent:
		if reason := m.overCap(rs, r, p.At); reason != "" {
			r.State = Failed
			due(&r.d, MailFailed)
			rep.Failed++
			rep.drop(reason)
			return m.save(r)
		}
		r.State, r.d.ConfirmMS = Confirmed, p.At.UnixMilli()
		if err := m.save(r); err != nil {
			return err
		}
		rep.Confirmed++
		return m.book(ctx, rs, r, rep)
	case Expired:
		if r.d.Replaced {
			due(&r.d, MailReplaced)
		} else {
			due(&r.d, MailExpiredLink)
		}
		return m.save(r)
	}
	rep.drop("state") // a repeat, or a request that was never mailed
	return nil
}

// lookup finds the request of a link token and the tenant key of its
// epoch; nil (counted as dropped) for an unknown ID or a retired epoch.
// The caller verifies the MAC.
func lookup(t *Tenant, rs []*req, token string, rep *Report) (*req, []byte) {
	id, _, ok := keys.ParseToken(token)
	for _, r := range rs {
		if ok && r.ID == id {
			tk, err := t.Masters.TenantKey(r.Epoch, t.Name)
			if err != nil {
				rep.drop("epoch") // a retired epoch
				return nil, nil
			}
			return r, tk
		}
	}
	rep.drop("unknown_id")
	return nil, nil
}

// book checks a confirmed request's slot with a fresh read and, if it is
// free, writes booking and the event (the check and the PUT always go
// together).
func (m *Machine) book(ctx context.Context, rs []*req, r *req, rep *Report) error {
	start, slot, ok := slotenc.Parse(r.d.Slot)
	if !ok {
		return fmt.Errorf("request %s: bad slot in state", r.ID)
	}
	free, err := m.free(ctx, rs, r, start, slot)
	if err != nil { // CalDAV down: wait, up to the deadline
		if m.pastDeadline(r) {
			return m.fail(r, rep, "booking_deadline")
		}
		return nil
	}
	if !free {
		r.State = Taken
		due(&r.d, MailTaken)
		rep.Taken++
		return m.save(r)
	}
	if m.T.VideoTemplate != "" && r.d.VideoURL == "" {
		tk, err := m.T.Masters.TenantKey(r.Epoch, m.T.Name)
		if err != nil {
			return err
		}
		room, err := keys.Room(tk, r.ID)
		if err != nil {
			return err
		}
		r.d.VideoURL = strings.Replace(m.T.VideoTemplate, "{room}", room, 1)
	}
	if r.d.Organizer == "" {
		r.d.Organizer, r.d.OrganizerName = m.T.Sender, m.T.DisplayName
	}
	r.State = Booking
	if err := m.save(r); err != nil {
		return err
	}
	return m.put(ctx, r, rep)
}

// free: the slot lies in a weekly window, starts in the future (Free with
// no notice), and keeps the buffer away from busy times, events in the
// bookings collection other than r's own, and the slots of the tenant's
// other requests in booking, booked, cancelling (its event still exists)
// or rescheduling (both slots).
func (m *Machine) free(ctx context.Context, rs []*req, r *req, start time.Time, slot time.Duration) (bool, error) {
	now := m.Now()
	p := m.T.Params
	// Free below keeps only what really overlaps the slot and its buffer.
	from, to := start.Add(-p.Buffer-slots.ReadMargin), start.Add(slot+p.Buffer+slots.ReadMargin)
	var busy []slots.Interval
	for _, c := range []string{m.T.Busy, m.T.Bookings} {
		evs, err := m.Cal.Query(ctx, c, from, to)
		if err != nil {
			return false, err
		}
		var keep []caldav.Event
		for _, e := range evs {
			if c != m.T.Bookings || e.UID != r.ID {
				keep = append(keep, e)
			}
		}
		busy = append(busy, slots.Busy(keep, p.Loc)...)
	}
	for _, o := range rs {
		if o != r {
			busy = append(busy, holds(o)...)
		}
	}
	p.MinNotice, p.Horizon = 0, start.Sub(now)+slot
	for _, s := range slots.Free(p, now, busy) {
		if s.Equal(start) {
			return true, nil
		}
	}
	return false, nil
}

// holds are the slots a request holds outside the calendar's own events.
func holds(r *req) []slots.Interval {
	var ids []string
	switch r.State {
	case Booking, Booked, Cancelling:
		ids = []string{r.d.Slot}
	case Rescheduling:
		ids = []string{r.d.Slot, r.d.Move.To}
	}
	var out []slots.Interval
	for _, id := range ids {
		if s, l, ok := slotenc.Parse(id); ok {
			out = append(out, slots.Interval{Start: s, End: s.Add(l)})
		}
	}
	return out
}

// event builds the whole event from the state (design 3.5 step 4).
func (m *Machine) event(r *req) (string, error) {
	ev, err := eventOf(&m.T, r, m.Now())
	if err != nil {
		return "", err
	}
	return ev.ICS("")
}

// eventOf is the event of a request, with core's mark; the bookings
// collection and the mails carry the same one.
func eventOf(t *Tenant, r *req, now time.Time) (*mail.Event, error) {
	start, slot, ok := slotenc.Parse(r.d.Slot)
	if !ok {
		return nil, errors.New("bad slot in state")
	}
	tk, err := t.Masters.TenantKey(r.Epoch, t.Name)
	if err != nil {
		return nil, err
	}
	mark, err := keys.Mark(tk, r.Epoch, keys.MarkFields{ID: r.ID, Email: r.d.Email, Start: start, End: start.Add(slot),
		Sequence: r.d.Sequence, Generation: r.d.Generation, RescheduleCount: r.d.RescheduleCount,
		Name: r.d.Name, VideoURL: r.d.VideoURL, Organizer: r.d.Organizer, Note: r.d.Note})
	if err != nil {
		return nil, err
	}
	sum, desc := mail.EventText(t.Title, r.d.Name, r.d.Email, r.d.Note)
	return &mail.Event{UID: r.ID, OrganizerName: r.d.OrganizerName, Organizer: r.d.Organizer,
		AttendeeName: r.d.Name, Attendee: r.d.Email, Start: start, End: start.Add(slot),
		Sequence: int(r.d.Sequence), Generation: r.d.Generation, MoveCount: r.d.RescheduleCount, Summary: sum, Description: desc, VideoURL: r.d.VideoURL,
		Note: r.d.Note, Mark: mark, Stamp: now}, nil
}

// put writes the event of a request in booking with If-None-Match: *.
func (m *Machine) put(ctx context.Context, r *req, rep *Report) error {
	data, err := m.event(r)
	if err != nil {
		return err
	}
	_, err = m.Cal.Put(ctx, m.T.Bookings, r.ID+".ics", data, "")
	switch {
	case err == nil:
		return m.booked(r, rep)
	case errors.Is(err, caldav.ErrPrecondition):
		return m.resume(ctx, nil, r, rep) // an object exists: whose?
	}
	return nil // unknown outcome: stays in booking, resumed with a GET
}

func (m *Machine) booked(r *req, rep *Report) error {
	r.State = Booked
	due(&r.d, MailBooked)
	due(&r.d, MailNotice)
	rep.Booked++
	return m.save(r)
}

// resume decides a request in booking by a GET (design 3.5 step 3, 3.13
// (a)): the same UID → booked; 404 → back to confirmed and check again;
// another UID → failed; any other error → no change. rs nil: after a 412,
// where a 404 cannot be trusted to mean "free" in the same breath.
func (m *Machine) resume(ctx context.Context, rs []*req, r *req, rep *Report) error {
	o, err := m.Cal.Get(ctx, m.T.Bookings, r.ID+".ics")
	switch {
	case errors.Is(err, caldav.ErrNotFound) && rs != nil:
		if m.pastDeadline(r) { // a clean 404: no PUT worked, so failing is safe
			return m.fail(r, rep, "booking_deadline")
		}
		r.State = Confirmed
		if err := m.save(r); err != nil {
			return err
		}
		return m.book(ctx, rs, r, rep)
	case err != nil:
		return nil
	}
	evs, perr := caldav.ParseCalendar(o.Data)
	if perr != nil || len(evs) != 1 {
		rep.Alerts = append(rep.Alerts, "booking_unreadable")
		return nil // cannot tell whose it is: no change
	}
	if evs[0].UID == r.ID {
		return m.booked(r, rep)
	}
	return m.fail(r, rep, "booking_uid_conflict")
}

// pastDeadline: a confirmed request that could not be booked within
// confirmDeadline of its confirm.
func (m *Machine) pastDeadline(r *req) bool {
	return m.Now().After(time.UnixMilli(r.d.ConfirmMS).Add(confirmDeadline))
}

func (m *Machine) fail(r *req, rep *Report, alert string) error {
	r.State = Failed
	due(&r.d, MailFailed)
	rep.Failed++
	rep.Alerts = append(rep.Alerts, alert)
	return m.save(r)
}
