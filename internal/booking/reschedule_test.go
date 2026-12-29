// SPDX-License-Identifier: AGPL-3.0-or-later

package booking

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/al-maisan/anarchy/internal/caldav"
	"github.com/al-maisan/anarchy/internal/core"
	"github.com/al-maisan/anarchy/internal/keys"
	"github.com/al-maisan/anarchy/internal/slotenc"
	"github.com/al-maisan/anarchy/internal/syncapi"
)

const (
	slotB = "2027-01-05T11:00Z/30"
	slotC = "2027-01-05T13:00Z/30"
)

var errLost = errors.New("lost") // a PUT that stored the event, then the answer was lost

// moveCal answers the next If-Match PUTs with putErrs (a 412 also changes
// the ETag; errLost stores first) and runs hook before each answer; qhook
// runs at each query (a slow calendar); crash panics at the named call, as
// if core stopped there.
type moveCal struct {
	*fakeCal
	putErrs []error
	ifMatch []string
	hook    func()
	qhook   func()
	crash   string // "query", "put" (before it stores) or "put_after" (after it stores)
	badGet  string // the GET of this object fails (not a 404)
}

func (c *moveCal) Get(ctx context.Context, coll, name string) (*caldav.Object, error) {
	if name == c.badGet {
		return nil, errors.New("503")
	}
	return c.fakeCal.Get(ctx, coll, name)
}

func (c *moveCal) Query(ctx context.Context, coll string, from, to time.Time) ([]caldav.Event, error) {
	if c.crash == "query" && coll == "anna/calendar" {
		panic("crash")
	}
	if c.qhook != nil {
		c.qhook()
	}
	return c.fakeCal.Query(ctx, coll, from, to)
}

func (c *moveCal) Put(ctx context.Context, coll, name, data, ifMatch string) (string, error) {
	if ifMatch == "" {
		return c.fakeCal.Put(ctx, coll, name, data, ifMatch)
	}
	c.ifMatch = append(c.ifMatch, ifMatch)
	switch c.crash {
	case "put":
		panic("crash")
	case "put_after":
		c.objs[name] = data
		panic("crash")
	}
	if c.hook != nil {
		c.hook()
	}
	if len(c.putErrs) > 0 {
		err := c.putErrs[0]
		c.putErrs = c.putErrs[1:]
		switch err {
		case errLost:
			c.objs[name] = data
		case caldav.ErrPrecondition:
			c.etag++
		}
		return "", err
	}
	if _, ok := c.objs[name]; !ok {
		return "", caldav.ErrNotFound
	}
	c.objs[name] = data
	return `"9"`, nil
}

// moveRig is a rig whose calendar is a moveCal, with 2 guest moves and a
// notice for moving of one hour.
func moveRig(t *testing.T) (*rig, *moveCal) {
	g := newRig(t)
	c := &moveCal{fakeCal: g.cal}
	g.m.Cal = c
	g.m.T.MaxMoves, g.m.T.MoveNotice = 2, time.Hour
	return g, c
}

func (g *rig) moveEntry(t *testing.T, r *req, p keys.Purpose, gen uint64, slot string) core.Pending {
	t.Helper()
	tk, _ := g.m.T.Masters.TenantKey(r.Epoch, g.m.T.Name)
	tok, err := keys.Token(tk, r.ID, p, gen)
	if err != nil {
		t.Fatal(err)
	}
	return g.entry(syncapi.Entry{Type: syncapi.TypeReschedule, Token: tok, Slot: slot})
}

// crashTurn runs a turn that panics at the moveCal's crash point.
func (g *rig) crashTurn(t *testing.T, ps ...core.Pending) {
	t.Helper()
	defer func() {
		if recover() == nil {
			t.Fatal("no crash")
		}
	}()
	g.m.Turn(context.Background(), ps)
}

// eventAt reports the time of the stored event as a slot ID ("" if none).
func (g *rig) eventAt(t *testing.T, r *req) string {
	t.Helper()
	d, ok := g.cal.objs[r.ID+".ics"]
	if !ok {
		return ""
	}
	evs, err := caldav.ParseCalendar(d)
	if err != nil || len(evs) != 1 {
		t.Fatalf("stored event: %v", err)
	}
	return slotenc.ID(evs[0].Start, evs[0].End.Sub(evs[0].Start))
}

// setEvent moves the stored event to slot, as a tenant's app might.
func (g *rig) setEvent(t *testing.T, r *req, slot string) {
	t.Helper()
	d := g.cal.objs[r.ID+".ics"]
	from, _, _ := slotenc.Parse(r.d.Slot)
	to, _, _ := slotenc.Parse(slot)
	f := func(x time.Time) string { return x.UTC().Format("20060102T150405Z") }
	d = strings.Replace(d, "DTSTART:"+f(from), "DTSTART:"+f(to), 1)
	d = strings.Replace(d, "DTEND:"+f(from.Add(30*time.Minute)), "DTEND:"+f(to.Add(30*time.Minute)), 1)
	g.cal.objs[r.ID+".ics"] = d
}

func (g *rig) wantMoved(t *testing.T, r *req, slot string, gen, count uint64) {
	t.Helper()
	got := g.byEmail(t, r.d.Email)
	wantState(t, got, Booked, MailMoved, MailMovedNotice)
	if got.d.Slot != slot || got.d.Generation != gen || got.d.Sequence != gen || got.d.RescheduleCount != count || got.d.Move != nil {
		t.Errorf("after the move: slot %s gen %d seq %d count %d move %+v", got.d.Slot, got.d.Generation, got.d.Sequence, got.d.RescheduleCount, got.d.Move)
	}
	if at := g.eventAt(t, got); at != slot {
		t.Errorf("event at %s, want %s", at, slot)
	}
	ev, err := eventOf(&g.m.T, got, g.now)
	if err != nil || !hasLine(g.cal.objs[got.ID+".ics"], "X-ANARCHY-MARK:"+ev.Mark) {
		t.Errorf("event lacks the mark of the new state: %v", err)
	}
}

// A guest move and a host move: one PUT with If-Match on the ETag read,
// the new slot, sequence and generation + 1 in state, event and mark; the
// guest's moves are counted, the host's are not; both mails due.
func TestMove(t *testing.T) {
	for _, p := range []keys.Purpose{keys.Reschedule, keys.HostReschedule} {
		g, c := moveRig(t)
		r := g.booked(t, "guest@example.net", slotA)
		rep := g.turn(t, g.moveEntry(t, r, p, 0, slotB))
		count := uint64(1)
		if p == keys.HostReschedule {
			count = 0
		}
		g.wantMoved(t, r, slotB, 1, count)
		got := g.byEmail(t, "guest@example.net")
		actor := map[keys.Purpose]string{keys.Reschedule: ActorGuest, keys.HostReschedule: ActorHost}[p]
		if rep.Moved != 1 || len(c.ifMatch) != 1 || c.ifMatch[0] != `"1"` || got.d.LastMove == nil ||
			*got.d.LastMove != (Move{From: slotA, To: slotB, Actor: actor}) || !strings.Contains(g.cal.objs[r.ID+".ics"], "X-ANARCHY-GENERATION:1") {
			t.Errorf("%s: %+v, If-Match %v, last %+v", p, rep, c.ifMatch, got.d.LastMove)
		}
	}
}

// Tokens: a token of another purpose on the reschedule route (cancel,
// host-cancel, confirm), a forged MAC, another tenant's key, another request's token and a
// generation too old are dropped silently; a link of an older generation
// (up to 3 back) gets "use your latest mail", once a day; the last move
// repeated with its link (one back, same slot) is dropped silently.
func TestMoveToken(t *testing.T) {
	g, c := moveRig(t)
	r := g.booked(t, "guest@example.net", slotA)
	other := g.booked(t, "other@example.net", slotC)
	tk, _ := g.m.T.Masters.TenantKey(r.Epoch, g.m.T.Name)
	bad := []core.Pending{g.moveEntry(t, r, keys.Cancel, 0, slotB), g.moveEntry(t, r, keys.HostCancel, 0, slotB),
		g.moveEntry(t, r, keys.Confirm, 0, slotB), g.moveEntry(t, other, keys.Reschedule, 0, slotB)}
	forged, _ := keys.Token(append(append([]byte{}, tk...), 1)[1:], r.ID, keys.Reschedule, 0)
	bobKey, _ := g.m.T.Masters.TenantKey(r.Epoch, "bob-222222") // another tenant's key, same master and epoch
	bob, _ := keys.Token(bobKey, r.ID, keys.Reschedule, 0)
	bad = append(bad, g.entry(syncapi.Entry{Type: syncapi.TypeReschedule, Token: forged, Slot: slotB}),
		g.entry(syncapi.Entry{Type: syncapi.TypeReschedule, Token: bob, Slot: slotB}))
	bad[3].Entry.Token = r.ID + bad[3].Entry.Token[36:] // other's MAC with r's ID
	rep := g.turn(t, bad...)
	if rep.Dropped["token"] != 6 || rep.Moved != 0 || len(c.ifMatch) != 0 {
		t.Fatalf("wrong tokens: %+v, PUTs %v", rep, c.ifMatch)
	}
	if got := g.byEmail(t, "guest@example.net"); got.d.MoveTries != nil || len(got.d.Mails) != 3 {
		t.Errorf("a wrong token changed the state: %+v", got.d)
	}

	// Four host moves: generation 4, no guest move counted.
	slots := []string{slotB, "2027-01-05T14:00Z/30", "2027-01-05T15:00Z/30", "2027-01-05T16:00Z/30"}
	for i, s := range slots {
		g.turn(t, g.moveEntry(t, r, keys.HostReschedule, uint64(i), s))
		g.now = g.now.Add(time.Minute)
	}
	r = g.byEmail(t, "guest@example.net")
	if r.d.Generation != 4 || r.d.RescheduleCount != 0 || r.d.Slot != slots[3] {
		t.Fatalf("after four moves: %+v", r.d)
	}
	rep = g.turn(t, g.moveEntry(t, r, keys.Reschedule, 0, slotB)) // 4 back: no longer known
	if rep.Dropped["token"] != 1 || r.d.Mails[MailMoveOld] != "" {
		t.Errorf("4 generations back: %+v", rep)
	}
	rep = g.turn(t, g.moveEntry(t, r, keys.HostReschedule, 3, slots[3])) // the last move again
	if rep.Dropped["repeat"] != 1 || g.byEmail(t, r.d.Email).d.Mails[MailMoveOld+hostMail] != "" {
		t.Errorf("repeat of the last move: %+v", rep)
	}
	g.now = g.now.Add(mailDay) // the four moves used four tries of the day
	rep = g.turn(t, g.moveEntry(t, r, keys.Reschedule, 1, slotC), g.moveEntry(t, r, keys.Reschedule, 2, slotC))
	r = g.byEmail(t, r.d.Email)
	if rep.Dropped[MailMoveOld] != 2 || r.d.Mails[MailMoveOld] != "due" || r.d.Slot != slots[3] || len(c.ifMatch) != 4 {
		t.Errorf("old links: %+v, %v", rep, r.d.Mails)
	}
	if err := Sent(r.Request, MailMoveOld, g.now); err != nil {
		t.Fatal(err)
	}
	if err := g.m.Store.Save(r.Request); err != nil {
		t.Fatal(err)
	}
	g.turn(t, g.moveEntry(t, r, keys.Reschedule, 3, slotC))
	if r = g.byEmail(t, r.d.Email); r.d.Mails[MailMoveOld] != "sent" {
		t.Errorf("second old-link mail on the same day: %v", r.d.Mails)
	}
	g.now = g.now.Add(mailDay)
	g.turn(t, g.moveEntry(t, r, keys.Reschedule, 3, slotC))
	if r = g.byEmail(t, r.d.Email); r.d.Mails[MailMoveOld] != "due" {
		t.Errorf("old-link mail on the next day: %v", r.d.Mails)
	}
}

// Step 1 checks: too late (the notice for moving, also for the host), the
// guest's maximum (not for the host, also with 0), a slot not offered or
// the same slot, the attempts per day, a paused page, a request that is
// not booked; each with its own rule and no PUT.
func TestMoveChecks(t *testing.T) {
	g, c := moveRig(t)
	r := g.booked(t, "guest@example.net", slotA)
	start, _, _ := slotenc.Parse(slotA)

	g.now = start.Add(-time.Hour) // start − notice: too late
	rep := g.turn(t, g.moveEntry(t, r, keys.Reschedule, 0, slotB), g.moveEntry(t, r, keys.HostReschedule, 0, slotB))
	r = g.byEmail(t, r.d.Email)
	if rep.Dropped[MailMoveLate] != 2 || r.d.Mails[MailMoveLate] != "due" || r.d.Mails[MailMoveLate+hostMail] != "due" {
		t.Errorf("too late: %+v %v", rep, r.d.Mails)
	}
	g.now = start.Add(-time.Hour - time.Millisecond) // just in time
	g.m.T.MaxMoves = 0
	rep = g.turn(t, g.moveEntry(t, r, keys.Reschedule, 0, slotB))
	if rep.Dropped[MailMoveMax] != 1 || g.byEmail(t, r.d.Email).d.Mails[MailMoveMax] != "due" || len(c.ifMatch) != 0 {
		t.Errorf("max 0: %+v, PUTs %v", rep, c.ifMatch)
	}
	if rep = g.turn(t, g.moveEntry(t, r, keys.HostReschedule, 0, slotB)); rep.Moved != 1 {
		t.Errorf("a host move with max 0: %+v", rep)
	}

	g, c = moveRig(t)
	r = g.booked(t, "guest@example.net", slotA)
	g.m.T.MaxMoves = 1
	g.turn(t, g.moveEntry(t, r, keys.Reschedule, 0, slotB))
	if rep = g.turn(t, g.moveEntry(t, r, keys.Reschedule, 1, slotC)); rep.Dropped[MailMoveMax] != 1 || len(c.ifMatch) != 1 {
		t.Errorf("max 1 after one move: %+v, PUTs %v", rep, c.ifMatch)
	}
	// Not offered: the same slot, off the grid, another length, inside the
	// minimum notice, outside the windows, past the horizon, no slot.
	for _, s := range []string{slotA, "2027-01-05T11:10Z/30", "2027-01-05T11:00Z/60", "2027-01-04T08:30Z/30", "2027-01-05T19:00Z/30", "2027-01-20T09:00Z/30", "junk"} {
		g, c := moveRig(t)
		r := g.booked(t, "guest@example.net", slotA)
		if rep := g.turn(t, g.moveEntry(t, r, keys.HostReschedule, 0, s)); rep.Dropped["slot"] != 1 || len(c.ifMatch) != 0 || len(g.byEmail(t, r.d.Email).d.Mails) != 3 {
			t.Errorf("slot %s: %+v", s, rep)
		}
	}
	// Guest and host each have their own tries: one side using up its own
	// does not block the other.
	for _, p := range [][2]keys.Purpose{{keys.Reschedule, keys.HostReschedule}, {keys.HostReschedule, keys.Reschedule}} {
		g, c = moveRig(t)
		r = g.booked(t, "guest@example.net", slotC)
		for i := 0; i < moveTries; i++ {
			g.turn(t, g.moveEntry(t, r, p[0], 0, "junk"))
		}
		if rep = g.turn(t, g.moveEntry(t, r, p[0], 0, slotB)); rep.Dropped["tries"] != 1 || rep.Moved != 0 || len(c.ifMatch) != 0 {
			t.Errorf("%s: sixth try in a day: %+v", p[0], rep)
		}
		if rep = g.turn(t, g.moveEntry(t, r, p[1], 0, slotB)); rep.Moved != 1 {
			t.Errorf("%s blocked by %s's tries: %+v", p[1], p[0], rep)
		}
		// The stored lists: each entry in its own side's list.
		got := g.byEmail(t, r.d.Email).d
		guest, host := len(got.MoveTries), len(got.HostMoveTries)
		if p[0] == keys.HostReschedule {
			guest, host = host, guest
		}
		if guest != moveTries || host != 1 {
			t.Errorf("%s: move_tries %d, host_move_tries %d", p[0], len(got.MoveTries), len(got.HostMoveTries))
		}
	}
	g, _ = moveRig(t)
	r = g.booked(t, "guest@example.net", slotC)
	for i := 0; i < moveTries; i++ {
		g.turn(t, g.moveEntry(t, r, keys.Reschedule, 0, "junk"))
	}
	g.now = g.now.Add(mailDay)
	if rep = g.turn(t, g.moveEntry(t, r, keys.Reschedule, 0, slotB)); rep.Moved != 1 {
		t.Errorf("a try on the next day: %+v", rep)
	}

	g, c = moveRig(t)
	r = g.booked(t, "guest@example.net", slotA)
	g.m.NoMove = true
	if rep = g.turn(t, g.moveEntry(t, r, keys.Reschedule, 0, slotB)); rep.Dropped["paused"] != 1 {
		t.Errorf("paused: %+v", rep)
	}
	g.m.NoMove = false
	g.cal.getDown = true
	g.turn(t, g.cancelEntry(t, r, keys.Cancel)) // cancelling: the GET fails
	if rep = g.turn(t, g.moveEntry(t, r, keys.Reschedule, 0, slotB)); rep.Dropped["state"] != 1 || len(c.ifMatch) != 0 {
		t.Errorf("during cancelling: %+v", rep)
	}
}

// Step 2: the event not at the stored slot → "please reply", no PUT; the
// event gone → no change (the gone pass decides); CalDAV down → "not
// moved"; the new slot taken → no mail.
func TestMoveRead(t *testing.T) {
	g, c := moveRig(t)
	r := g.booked(t, "guest@example.net", slotA)
	g.setEvent(t, r, slotC)
	if rep := g.turn(t, g.moveEntry(t, r, keys.Reschedule, 0, slotB)); rep.Dropped["event_time"] != 1 || len(c.ifMatch) != 0 {
		t.Errorf("event elsewhere: %+v", rep)
	}
	wantState(t, g.byEmail(t, r.d.Email), Booked, MailMoveReply)

	g, c = moveRig(t)
	r = g.booked(t, "guest@example.net", slotA)
	g.cal.objs[r.ID+".ics"] = strings.Replace(g.cal.objs[r.ID+".ics"], "UID:"+r.ID, "UID:other", 1) // not this request's event
	if rep := g.turn(t, g.moveEntry(t, r, keys.Reschedule, 0, slotB)); rep.Dropped["event_time"] != 1 || len(c.ifMatch) != 0 {
		t.Errorf("another UID: %+v", rep)
	}

	g, c = moveRig(t)
	r = g.booked(t, "guest@example.net", slotA)
	delete(g.cal.objs, r.ID+".ics")
	if rep := g.turn(t, g.moveEntry(t, r, keys.Reschedule, 0, slotB)); rep.Dropped["event_gone"] != 1 || len(c.ifMatch) != 0 {
		t.Errorf("event gone: %+v", rep)
	}
	if got := g.byEmail(t, r.d.Email); got.State != Booked || len(got.d.Mails) != 3 {
		t.Errorf("event gone: %s %v", got.State, got.d.Mails)
	}

	g, _ = moveRig(t)
	r = g.booked(t, "guest@example.net", slotA)
	g.cal.down = true
	if rep := g.turn(t, g.moveEntry(t, r, keys.Reschedule, 0, slotB)); rep.Dropped["caldav"] != 1 {
		t.Errorf("CalDAV down: %+v", rep)
	}
	wantState(t, g.byEmail(t, r.d.Email), Booked, MailMoveFailed)

	g, _ = moveRig(t)
	r = g.booked(t, "guest@example.net", slotA)
	g.cal.busy = []caldav.Event{{UID: "x", Start: time.Date(2027, 1, 5, 11, 35, 0, 0, time.UTC), End: time.Date(2027, 1, 5, 12, 0, 0, 0, time.UTC)}} // in the buffer
	if rep := g.turn(t, g.moveEntry(t, r, keys.Reschedule, 0, slotB)); rep.Dropped["taken"] != 1 {
		t.Errorf("taken: %+v", rep)
	}
	if got := g.byEmail(t, r.d.Email); len(got.d.Mails) != 3 || got.d.Slot != slotA {
		t.Errorf("taken: %v", got.d.Mails)
	}
}

// Crash before the state write: nothing changed, the entry applies again.
// Between the state write and the PUT: the resume GETs, sees the old time
// and PUTs again (the attempt counted). After the PUT's 2xx: the resume
// sees the new time and sends no PUT. A replay of the entry during and
// after the move changes nothing.
func TestMoveCrash(t *testing.T) {
	g, c := moveRig(t)
	r := g.booked(t, "guest@example.net", slotA)
	e := g.moveEntry(t, r, keys.Reschedule, 0, slotB)
	c.crash = "query"
	g.crashTurn(t, e)
	if got := g.byEmail(t, r.d.Email); got.State != Booked || got.d.Move != nil || got.d.MoveTries != nil {
		t.Fatalf("crash before the state write: %s %+v", got.State, got.d)
	}
	c.crash = ""
	g.turn(t, e)
	g.wantMoved(t, r, slotB, 1, 1)

	g, c = moveRig(t)
	r = g.booked(t, "guest@example.net", slotA)
	e = g.moveEntry(t, r, keys.Reschedule, 0, slotB)
	c.crash = "put"
	g.crashTurn(t, e)
	got := g.byEmail(t, r.d.Email)
	if got.State != Rescheduling || got.d.Move.PutAttempts != 1 || got.d.Move.From != slotA || got.d.Move.To != slotB || got.d.Move.ETag != `"1"` {
		t.Fatalf("crash before the PUT: %s %+v", got.State, got.d.Move)
	}
	started := got.d.Move.StartedMS
	for n := 2; n <= movePuts; n++ { // a crash in each resumed PUT: the count and the deadline survive
		g.now = g.now.Add(time.Minute)
		g.crashTurn(t, e)
		if got = g.byEmail(t, r.d.Email); got.State != Rescheduling || got.d.Move.PutAttempts != n || got.d.Move.StartedMS != started {
			t.Fatalf("crash in PUT %d: %s %+v", n, got.State, got.d.Move)
		}
	}
	c.crash, c.ifMatch = "", nil
	rep := g.turn(t) // the resume: old time, no PUT left
	wantState(t, g.byEmail(t, r.d.Email), Booked, MailMoveFailed)
	if len(c.ifMatch) != 0 || rep.Unmoved != 1 {
		t.Errorf("after %d PUTs: %+v, PUTs %v", movePuts, rep, c.ifMatch)
	}

	g, c = moveRig(t)
	r = g.booked(t, "guest@example.net", slotA)
	e = g.moveEntry(t, r, keys.Reschedule, 0, slotB)
	c.crash = "put"
	g.crashTurn(t, e)
	c.crash, c.ifMatch = "", nil
	g.turn(t)
	g.wantMoved(t, r, slotB, 1, 1)
	if len(c.ifMatch) != 1 {
		t.Errorf("resume: PUTs %v", c.ifMatch)
	}

	g, c = moveRig(t)
	r = g.booked(t, "guest@example.net", slotA)
	e = g.moveEntry(t, r, keys.Reschedule, 0, slotB)
	c.crash = "put_after"
	g.crashTurn(t, e)
	wantState(t, g.byEmail(t, r.d.Email), Rescheduling)
	c.crash, c.ifMatch = "", nil
	rep = g.turn(t, e)
	if len(c.ifMatch) != 0 || rep.Moved != 1 || rep.Dropped["repeat"] != 1 {
		t.Errorf("after the PUT: %+v, PUTs %v", rep, c.ifMatch)
	}
	g.wantMoved(t, r, slotB, 1, 1)
}

// Step 5: a 412 reads the new ETag and the second PUT works; three
// failures (403, 5xx) end at the old slot with "not moved"; the event at a
// third time ends at the old slot (in the state) with "please reply"; the
// event gone mid-move cancels it (guest: told; host: the tenant's notice);
// a PUT whose answer was lost is decided by the GET.
func TestMoveResult(t *testing.T) {
	g, c := moveRig(t)
	r := g.booked(t, "guest@example.net", slotA)
	c.putErrs = []error{caldav.ErrPrecondition}
	g.turn(t, g.moveEntry(t, r, keys.Reschedule, 0, slotB))
	g.wantMoved(t, r, slotB, 1, 1)
	if strings.Join(c.ifMatch, " ") != `"1" "2"` {
		t.Errorf("If-Match %v, want the old then the new ETag", c.ifMatch)
	}

	g, c = moveRig(t)
	r = g.booked(t, "guest@example.net", slotA)
	c.putErrs = []error{errors.New("403"), errors.New("500"), errors.New("503"), errors.New("never sent")}
	rep := g.turn(t, g.moveEntry(t, r, keys.Reschedule, 0, slotB))
	got := g.byEmail(t, r.d.Email)
	wantState(t, got, Booked, MailMoveFailed)
	if len(c.ifMatch) != movePuts || rep.Unmoved != 1 || got.d.Slot != slotA || got.d.Generation != 0 || got.d.RescheduleCount != 0 || got.d.Move != nil || g.eventAt(t, got) != slotA {
		t.Errorf("three failures: %+v, PUTs %v, %+v", rep, c.ifMatch, got.d)
	}

	for _, host := range []bool{false, true} {
		p, mailKind := keys.Reschedule, MailMoveReply
		if host {
			p, mailKind = keys.HostReschedule, MailMoveReply+hostMail
		}
		g, c = moveRig(t)
		r = g.booked(t, "guest@example.net", slotA)
		c.putErrs = []error{caldav.ErrPrecondition}
		c.hook = func() { g.setEvent(t, r, slotC) }
		g.turn(t, g.moveEntry(t, r, p, 0, slotB))
		got = g.byEmail(t, r.d.Email)
		wantState(t, got, Booked, mailKind)
		if got.d.Slot != slotA || len(c.ifMatch) != 1 || got.d.Mails[MailMoved] != "" {
			t.Errorf("host %v, third time: %s, PUTs %v", host, got.d.Slot, c.ifMatch)
		}

		g, c = moveRig(t)
		r = g.booked(t, "guest@example.net", slotA)
		c.putErrs = []error{errors.New("500")}
		c.hook = func() { delete(g.cal.objs, r.ID+".ics") }
		rep = g.turn(t, g.moveEntry(t, r, p, 0, slotB))
		got = g.byEmail(t, r.d.Email)
		want := map[bool]string{false: MailMoveGone, true: MailGoneNotice}[host]
		wantState(t, got, Cancelled, want)
		if rep.Gone != 1 || got.d.Move != nil || len(got.d.Mails) != 4 {
			t.Errorf("host %v, gone: %+v %v", host, rep, got.d.Mails)
		}
	}

	g, c = moveRig(t)
	r = g.booked(t, "guest@example.net", slotA)
	c.putErrs = []error{errLost}
	g.turn(t, g.moveEntry(t, r, keys.Reschedule, 0, slotB))
	g.wantMoved(t, r, slotB, 1, 1)
	if len(c.ifMatch) != 1 {
		t.Errorf("lost answer: PUTs %v", c.ifMatch)
	}
}

// CalDAV down after the state write: the request stays in rescheduling;
// at the deadline (2 h, never past the old start) one mail and one alert;
// it stays past the old start until a clean GET decides; at the deadline
// no further PUT is sent.
func TestMoveDeadline(t *testing.T) {
	for _, nearStart := range []bool{false, true} {
		g, c := moveRig(t)
		r := g.booked(t, "guest@example.net", slotA)
		start, _, _ := slotenc.Parse(slotA)
		if nearStart {
			g.now = start.Add(-90 * time.Minute)
		}
		c.putErrs = []error{errors.New("500")}
		c.hook = func() { g.cal.getDown = true }
		g.turn(t, g.moveEntry(t, r, keys.Reschedule, 0, slotB))
		c.hook = nil
		deadline := g.now.Add(moveDeadline)
		if nearStart {
			deadline = start
		}
		g.now = deadline.Add(-time.Millisecond)
		if rep := g.turn(t); len(rep.Alerts) != 0 {
			t.Errorf("near %v: alert before the deadline: %v", nearStart, rep.Alerts)
		}
		g.now = deadline
		rep := g.turn(t)
		got := g.byEmail(t, r.d.Email)
		wantState(t, got, Rescheduling, MailMoveUnconfirmed)
		if len(rep.Alerts) != 1 || rep.Alerts[0] != "move_unconfirmed" {
			t.Errorf("near %v: at the deadline: %v", nearStart, rep.Alerts)
		}
		g.now = start.Add(time.Hour)
		if rep = g.turn(t); len(rep.Alerts) != 0 || g.byEmail(t, r.d.Email).State != Rescheduling {
			t.Errorf("near %v: past the start: %v", nearStart, rep.Alerts)
		}
		g.cal.getDown = false
		g.turn(t)
		wantState(t, g.byEmail(t, r.d.Email), Booked, MailMoveFailed)
		if len(c.ifMatch) != 1 {
			t.Errorf("near %v: PUT after the deadline: %v", nearStart, c.ifMatch)
		}
	}
}

// The deadline is never past the new start either (minimum notice 0).
// CalDAV down after the first PUT, back at the given time: a PUT just
// before the target starts, none from its start on (the move ends at the
// old slot with "could not move").
func TestMoveDeadlineTarget(t *testing.T) {
	to, _, _ := slotenc.Parse(slotB)
	for _, back := range []time.Duration{-time.Millisecond, 0, 40 * time.Minute} {
		g, c := moveRig(t)
		g.m.T.Params.MinNotice, g.m.T.MoveNotice = 0, 0
		r := g.booked(t, "guest@example.net", slotC)
		g.now = to.Add(-5 * time.Minute)
		c.putErrs = []error{errors.New("500")}
		c.hook = func() { g.cal.getDown = true }
		g.turn(t, g.moveEntry(t, r, keys.Reschedule, 0, slotB))
		c.hook = nil
		g.now = to.Add(back)
		g.cal.getDown = false
		g.turn(t)
		got := g.byEmail(t, r.d.Email)
		if back < 0 {
			g.wantMoved(t, got, slotB, 1, 1)
			if len(c.ifMatch) != 2 {
				t.Errorf("back %v: PUTs %v, want 2", back, c.ifMatch)
			}
			continue
		}
		wantState(t, got, Booked, MailMoveFailed)
		if got.d.Slot != slotC || g.eventAt(t, got) != slotC || len(c.ifMatch) != 1 {
			t.Errorf("back %v: moved into a started slot: slot %s event %s PUTs %v", back, got.d.Slot, g.eventAt(t, got), c.ifMatch)
		}
	}
}

// The calendar reads take time (each query 4 s here), so the starts are
// checked again before the move begins (minimum notice and notice for
// moving 0): the target or the old slot starts during the reads → no move,
// no PUT ("slot", no mail; "too late" mail); 1 ms before → moved.
func TestMoveStartsDuringReads(t *testing.T) {
	to, _, _ := slotenc.Parse(slotB)
	old, _, _ := slotenc.Parse(slotC)
	for _, tc := range []struct {
		name         string
		booked, move string
		start        time.Time
		lag          time.Duration
		drop         string
		mails        []string
	}{
		{"target 1ms before", slotC, slotB, to, -time.Millisecond, "", []string{MailMoved, MailMovedNotice}},
		{"target at start", slotC, slotB, to, 0, "slot", nil},
		{"target past start", slotC, slotB, to, time.Second, "slot", nil},
		{"old at start", slotC, "2027-01-05T15:00Z/30", old, 0, MailMoveLate, []string{MailMoveLate}},
	} {
		g, c := moveRig(t)
		g.m.T.Params.MinNotice, g.m.T.MoveNotice = 0, 0
		r := g.booked(t, "guest@example.net", tc.booked)
		g.now = tc.start.Add(tc.lag - 8*time.Second) // two queries: +8 s
		c.qhook = func() { g.now = g.now.Add(4 * time.Second) }
		rep := g.turn(t, g.moveEntry(t, r, keys.Reschedule, 0, tc.move))
		c.qhook = nil
		got := g.byEmail(t, r.d.Email)
		if tc.drop == "" {
			if rep.Moved != 1 || len(c.ifMatch) != 1 {
				t.Errorf("%s: %+v PUTs %v", tc.name, rep, c.ifMatch)
			}
			continue
		}
		wantState(t, got, Booked, tc.mails...)
		if rep.Dropped[tc.drop] != 1 || got.d.Move != nil || got.d.Slot != tc.booked || len(c.ifMatch) != 0 || len(got.d.Mails) != 3+len(tc.mails) {
			t.Errorf("%s: %+v state %+v PUTs %v mails %v", tc.name, rep, got.d.Move, c.ifMatch, got.d.Mails)
		}
	}
}

// A cancel during a move is kept and runs once the move is decided, after
// a moved and after a failed move; the event is then deleted.
func TestMoveCancelDuring(t *testing.T) {
	for _, fail := range []bool{false, true} {
		g, c := moveRig(t)
		r := g.booked(t, "guest@example.net", slotA)
		c.putErrs = []error{errors.New("500")}
		c.hook = func() { g.cal.getDown = true }
		g.turn(t, g.moveEntry(t, r, keys.Reschedule, 0, slotB))
		c.hook = nil
		rep := g.turn(t, g.cancelEntry(t, r, keys.HostCancel))
		got := g.byEmail(t, r.d.Email)
		if got.State != Rescheduling || !got.d.CancelPending || !got.d.CancelHost || rep.Cancelled != 0 {
			t.Fatalf("fail %v: cancel during the move: %s %+v", fail, got.State, rep)
		}
		g.cal.getDown = false
		if fail {
			c.putErrs = []error{errors.New("500"), errors.New("500")}
		}
		rep = g.turn(t)
		got = g.byEmail(t, r.d.Email)
		wantState(t, got, Cancelled, MailCancel, MailCancelNotice)
		if rep.Cancelled != 1 || got.d.CancelPending || g.eventAt(t, got) != "" || (rep.Moved == 1) == fail {
			t.Errorf("fail %v: after the move: %+v %+v", fail, rep, got.d)
		}
	}
}

// The booking's own event does not block the move: a slot right after it
// (inside its buffer) is free for it.
func TestMoveOwnEvent(t *testing.T) {
	g, _ := moveRig(t)
	r := g.booked(t, "guest@example.net", slotA)
	g.turn(t, g.moveEntry(t, r, keys.Reschedule, 0, "2027-01-05T09:30Z/30"))
	g.wantMoved(t, r, "2027-01-05T09:30Z/30", 1, 1)
}

// Two guests into one slot in one turn: one wins, the other is refused.
// A target held by a move under way blocks other moves and confirms; the
// own target does not block the own retry.
func TestMoveOneSlot(t *testing.T) {
	g, _ := moveRig(t)
	a := g.booked(t, "a@example.net", slotA)
	b := g.booked(t, "b@example.net", slotC)
	rep := g.turn(t, g.moveEntry(t, a, keys.Reschedule, 0, slotB), g.moveEntry(t, b, keys.Reschedule, 0, slotB))
	if rep.Moved != 1 || rep.Dropped["taken"] != 1 || g.byEmail(t, "b@example.net").d.Slot != slotC {
		t.Errorf("two into one slot: %+v", rep)
	}

	g, c := moveRig(t)
	a = g.booked(t, "a@example.net", slotA)
	b = g.booked(t, "b@example.net", slotC)
	c.crash = "put"
	g.crashTurn(t, g.moveEntry(t, a, keys.Reschedule, 0, slotB))
	c.crash, c.badGet = "", a.ID+".ics" // a's move stays under way
	cr := g.request(t, "c@example.net", slotB)
	rep = g.turn(t, g.confirmEntry(t, cr), g.moveEntry(t, b, keys.Reschedule, 0, slotB))
	if rep.Taken != 1 || rep.Dropped["taken"] != 1 || g.byEmail(t, "a@example.net").State != Rescheduling {
		t.Errorf("into a pending target: %+v", rep)
	}
	c.badGet = ""
	g.turn(t)
	g.wantMoved(t, a, slotB, 1, 1)
}

// Held: the slots core's requests hold, both of a move under way.
func TestHeld(t *testing.T) {
	g, c := moveRig(t)
	r := g.booked(t, "guest@example.net", slotA)
	c.crash = "put"
	g.crashTurn(t, g.moveEntry(t, r, keys.Reschedule, 0, slotB))
	h, err := Held(g.m.Store)
	if err != nil || len(h) != 2 || slotenc.ID(h[0].Start, h[0].End.Sub(h[0].Start)) != slotA || slotenc.ID(h[1].Start, h[1].End.Sub(h[1].Start)) != slotB {
		t.Errorf("held %v %v", h, err)
	}
	ids, _ := Known(g.m.Store, g.now, time.Hour, 10)
	if len(ids) != 1 || ids[0] != r.ID {
		t.Errorf("known during a move: %v", ids)
	}
}

// A state file in rescheduling without its move, or a move outside
// rescheduling, is refused as malformed.
func TestMoveStateMalformed(t *testing.T) {
	g, _ := moveRig(t)
	r := g.booked(t, "guest@example.net", slotA)
	r.State = Rescheduling
	if err := g.m.save(r); err != nil {
		t.Fatal(err)
	}
	if _, err := g.m.Turn(context.Background(), nil); err == nil || !strings.Contains(err.Error(), "malformed") {
		t.Errorf("rescheduling without a move: %v", err)
	}
	r.State, r.d.Move = Booked, &Move{From: slotA, To: slotB, Actor: ActorGuest}
	if err := g.m.save(r); err != nil {
		t.Fatal(err)
	}
	if _, err := g.m.Turn(context.Background(), nil); err == nil {
		t.Error("a move outside rescheduling accepted")
	}
}

// The move mails: the guest's "moved" with METHOD:REQUEST, the same UID,
// the new SEQUENCE and the link of the new generation; the tenant's notice
// with the tenant's links and no Reply-To; who moved is named.
func TestSendMoveMails(t *testing.T) {
	for _, p := range []keys.Purpose{keys.Reschedule, keys.HostReschedule} {
		g, _ := moveRig(t)
		r := g.booked(t, "guest@example.net", slotA)
		g.turn(t, g.moveEntry(t, r, p, 0, slotB))
		relay := &fakeRelay{}
		g.send(t, g.outbox(t, relay, fakeDNS{}))
		byTo := map[string]string{}
		for _, m := range relay.mails {
			byTo[m.to] = decoded(t, m.msg)
		}
		guest, notice := byTo["guest@example.net"], byTo["anna@example.org"]
		tk, _ := g.m.T.Masters.TenantKey(r.Epoch, g.m.T.Name)
		gr, _ := keys.Token(tk, r.ID, keys.Reschedule, 1)
		hr, _ := keys.Token(tk, r.ID, keys.HostReschedule, 1)
		old, _ := keys.Token(tk, r.ID, keys.Reschedule, 0)
		hc, _ := keys.Token(tk, r.ID, keys.HostCancel, 0)
		host := p == keys.HostReschedule
		who := map[bool][2]string{false: {"You moved your booking", "The guest moved a booking"}, true: {"The host moved your booking", "You moved a booking"}}[host]
		if len(relay.mails) != 2 || !strings.Contains(guest, who[0]) || !strings.Contains(notice, who[1]) {
			t.Fatalf("%s: %d mails\n%s\n%s", p, len(relay.mails), guest, notice)
		}
		for _, want := range []string{"METHOD:REQUEST", "UID:" + r.ID, "SEQUENCE:1", "DTSTART:20270105T110000Z", "Tuesday, 5 January 2027, 09:00"} {
			if !strings.Contains(guest, want) || !strings.Contains(notice, want) {
				t.Errorf("%s: a move mail lacks %q", p, want)
			}
		}
		wantLinks(t, guest, slotB, 2)
		wantLinks(t, notice, slotB, 2)
		if !strings.Contains(guest, "reschedule#t="+gr) || strings.Contains(guest, old) || strings.Contains(guest, hr) ||
			!strings.Contains(notice, "reschedule#t="+hr) || !strings.Contains(notice, hc) || strings.Contains(notice, "Reply-To:") {
			t.Errorf("%s: links or Reply-To wrong", p)
		}
		if r = g.byEmail(t, r.d.Email); r.d.Mails[MailMoved] != "sent" || r.d.Mails[MailMovedNotice] != "sent" {
			t.Errorf("%s: %v", p, r.d.Mails)
		}
	}
}

// Every move failure mail is built and goes to the guest, or with the
// host suffix to the tenant's notice address; fixed text, no guest data.
func TestSendMoveFailures(t *testing.T) {
	g, _ := moveRig(t)
	r := g.booked(t, "guest@example.net", slotA)
	r.d.Name = "Mallory Name"
	want := map[string]string{}
	for kind := range moveReasons {
		want[kind] = "guest@example.net"
		if strings.HasSuffix(kind, hostMail) {
			want[kind] = "anna@example.org"
		}
		r.d.Mails[kind] = "due"
	}
	if err := g.m.save(r); err != nil {
		t.Fatal(err)
	}
	relay := &fakeRelay{}
	rep := g.send(t, g.outbox(t, relay, fakeDNS{}))
	if len(relay.mails) != len(moveReasons) || rep.Ended != 0 {
		t.Fatalf("%d mails, %+v", len(relay.mails), rep)
	}
	got := map[string]int{}
	for _, m := range relay.mails {
		got[m.to]++
		if d := decoded(t, m.msg); strings.Contains(d, "Mallory") || strings.Contains(d, "BEGIN:VCALENDAR") || !strings.Contains(d, "https://book.example.org/anna-k7q2x9/") {
			t.Errorf("to %s:\n%s", m.to, d)
		}
	}
	if got["anna@example.org"] != 5 || got["guest@example.net"] != 7 {
		t.Errorf("recipients %v", got)
	}
	for kind, to := range want {
		if toTenant(r, kind) != (to == "anna@example.org") {
			t.Errorf("toTenant(%s) wrong", kind)
		}
	}
	for _, k := range []string{MailNotice, MailCancelNotice, MailGoneNotice, MailMovedNotice} {
		if !toTenant(r, k) {
			t.Errorf("toTenant(%s) false", k)
		}
	}
	for _, k := range []string{MailBooked, MailMoved, MailConfirm, MailCancel, MailCancelFailed, "move_max_host", "booked_host"} {
		if toTenant(r, k) {
			t.Errorf("toTenant(%s) true", k)
		}
	}
	if r.d.CancelHost = true; !toTenant(r, MailCancelFailed) {
		t.Error("a host cancel's failure goes to the guest")
	}
}

// moving leaves r's move under way: the PUT never happened (a crash before
// it), and the event cannot be read.
func (g *rig) moving(t *testing.T, c *moveCal, r *req, to string) *req {
	t.Helper()
	c.crash = "put"
	g.crashTurn(t, g.moveEntry(t, r, keys.Reschedule, 0, to))
	c.crash, c.badGet = "", r.ID+".ics"
	got := g.byEmail(t, r.d.Email)
	if got.State != Rescheduling {
		t.Fatalf("not moving: %s", got.State)
	}
	return got
}

// The caps count a booking once, also while it moves (design 3.19 step 6):
// a move under way is a booking of the day, the week and the future (also
// when only its target lies ahead), the per-address future limit counts
// it, and its file is held for the limits; a decided move changes no count.
func TestMoveCounts(t *testing.T) {
	g, c := moveRig(t)
	r := g.booked(t, "guest@example.net", slotA)
	before, err := Summarize(g.m.Store, g.now)
	if err != nil {
		t.Fatal(err)
	}
	r = g.moving(t, c, r, slotB)
	during, _ := Summarize(g.m.Store, g.now)
	if !sameCounts(during, before) || !during.slots[slotA] || !during.slots[slotB] || during.NewDay != 1 || during.NewWeek != 1 || during.Future != 1 {
		t.Errorf("during the move %+v, before %+v", during, before)
	}
	if !held(r, g.now) {
		t.Error("a request in rescheduling is not held for the limits")
	}
	g.m.T.Caps.FutureBookingsPerAddress = 1
	rs, _ := g.m.load()
	if got := g.m.limit(rs, "Guest+x@example.net", g.now); got != "address_future" {
		t.Errorf("a moving booking not counted per address: %q", got)
	}
	startA, _, _ := slotenc.Parse(slotA)
	if s, _ := Summarize(g.m.Store, startA.Add(time.Minute)); s.Future != 1 {
		t.Errorf("old slot started, target ahead: %+v", s)
	}
	if got := g.m.limit(rs, "guest@example.net", startA.Add(time.Minute)); got != "address_future" {
		t.Errorf("old slot started, target ahead, per address: %q", got)
	}
	c.badGet = ""
	g.turn(t)
	g.wantMoved(t, r, slotB, 1, 1)
	if after, _ := Summarize(g.m.Store, g.now); !sameCounts(after, before) || !after.slots[slotB] || after.slots[slotA] {
		t.Errorf("after the move %+v, before %+v", after, before)
	}
}

// The move mails are counted sends in the four budgets, like every
// follow-up mail: over a budget they wait (still due); the never-mail
// list ends the guest's mails and lets the tenant's go out.
func TestMoveMailsCounted(t *testing.T) {
	g, _ := moveRig(t)
	r := g.booked(t, "guest@example.net", slotA)
	g.turn(t, g.moveEntry(t, r, keys.Reschedule, 0, slotB))
	relay := &fakeRelay{}
	o := g.outbox(t, relay, fakeDNS{})
	o.Budget = NewBudget(100, 100)
	o.Budget.Add(g.m.T.Name, 4, 0, Summary{})
	if rep := g.send(t, o); rep.Waiting != 2 || len(relay.mails) != 0 {
		t.Errorf("over the budget: %+v", rep)
	}
	wantState(t, g.byEmail(t, r.d.Email), Booked, MailMoved, MailMovedNotice)

	o = g.outbox(t, relay, fakeDNS{})
	o.Guard = &fakeGuard{blocked: map[string]bool{"guest@example.net": true}}
	rep := g.send(t, o)
	got := g.byEmail(t, r.d.Email)
	if rep.Sent != 1 || rep.NoMail != 1 || len(relay.mails) != 1 || relay.mails[0].to != "anna@example.org" ||
		got.d.Mails[MailMoved] != "ended" || got.d.Mails[MailMovedNotice] != "sent" {
		t.Errorf("never-mail: %+v %v", rep, got.d.Mails)
	}
	if len(got.d.Counted) != 1 || got.d.Counted[0].Kind != MailMovedNotice || o.Budget.tenants[g.m.T.Name].total != 1 {
		t.Errorf("counted %+v", got.d.Counted)
	}
	if s, _ := Summarize(g.m.Store, g.now); s.Mails != 1 || s.ConfirmMails != 0 {
		t.Errorf("summary %+v", s)
	}
}

// A move mail whose send was in flight when core stopped keeps its attempt
// record when the next move makes it due again: the lost send is counted
// once and the mail backs off.
func TestMoveRearmInFlight(t *testing.T) {
	g, _ := moveRig(t)
	r := g.booked(t, "guest@example.net", slotA)
	g.turn(t, g.moveEntry(t, r, keys.Reschedule, 0, slotB))
	r = g.byEmail(t, r.d.Email)
	r.d.Attempts = map[string]*Attempt{MailMoved: {InFlight: true}}
	r.d.Mails[MailMovedNotice] = "sent"
	if err := g.m.save(r); err != nil {
		t.Fatal(err)
	}
	g.now = g.now.Add(time.Minute)
	g.turn(t, g.moveEntry(t, r, keys.Reschedule, 1, slotC))
	g.wantMoved(t, r, slotC, 2, 2)
	if a := g.byEmail(t, r.d.Email).d.Attempts[MailMoved]; a == nil || !a.InFlight {
		t.Fatalf("attempt record lost: %+v", a)
	}
	relay := &fakeRelay{}
	g.send(t, g.outbox(t, relay, fakeDNS{}))
	got := g.byEmail(t, r.d.Email)
	n := 0
	for _, c := range got.d.Counted {
		if c.Kind == MailMoved {
			n++
		}
	}
	if n != 1 || got.d.Mails[MailMoved] != "due" || got.d.Attempts[MailMoved].Unknown != 1 || len(relay.mails) != 1 || relay.mails[0].to != "anna@example.org" {
		t.Errorf("counted %d, mails %v, attempt %+v, sent to %v", n, got.d.Mails, got.d.Attempts[MailMoved], relay.mails)
	}
}

// A follow-up mail of a move under way ends only when both slots have
// passed: "not confirmed yet" goes out after the old start while the
// target lies ahead.
func TestMoveMailPast(t *testing.T) {
	g, c := moveRig(t)
	r := g.moving(t, c, g.booked(t, "guest@example.net", slotA), slotB)
	startA, _, _ := slotenc.Parse(slotA)
	g.now = startA
	g.turn(t)
	wantState(t, g.byEmail(t, r.d.Email), Rescheduling, MailMoveUnconfirmed)
	relay := &fakeRelay{}
	if rep := g.send(t, g.outbox(t, relay, fakeDNS{})); rep.Sent != 1 || rep.Past != 0 || relay.mails[0].to != "guest@example.net" {
		t.Errorf("target ahead: %+v", rep)
	}
	r = g.byEmail(t, r.d.Email)
	r.d.Mails[MailMoveUnconfirmed] = "due"
	if err := g.m.save(r); err != nil {
		t.Fatal(err)
	}
	startB, _, _ := slotenc.Parse(slotB)
	g.now = startB
	if rep := g.send(t, g.outbox(t, &fakeRelay{}, fakeDNS{})); rep.Past != 1 || rep.Sent != 0 {
		t.Errorf("both slots passed: %+v", rep)
	}
}

// Retention (design 3.20) never deletes a request in rescheduling, also
// long after both slots; a moved booking is kept by its new slot, not by
// the old one.
func TestMoveRetain(t *testing.T) {
	g, c := moveRig(t)
	r := g.moving(t, c, g.booked(t, "guest@example.net", slotA), slotC)
	far := time.Date(2028, 1, 1, 0, 0, 0, 0, time.UTC)
	if rep := g.retain(t, far, ret); rep.States+rep.Events != 0 || !g.has(r.ID) {
		t.Errorf("a move under way deleted: %+v", rep)
	}
	c.badGet = ""
	g.turn(t)
	g.wantMoved(t, r, slotC, 1, 1)
	endC := time.Date(2027, 1, 5, 13, 30, 0, 0, time.UTC)
	if rep := g.retain(t, endC.Add(ret.Requests-time.Millisecond), ret); rep.States+rep.Events != 0 || !g.has(r.ID) {
		t.Errorf("deleted by the old slot: %+v", rep)
	}
	if rep := g.retain(t, endC.Add(ret.Requests), ret); rep.States != 1 || rep.Events != 1 || g.has(r.ID) {
		t.Errorf("at the new slot's time: %+v", rep)
	}
}

// The operator's cancel refuses a move under way (no cancel_pending from
// the CLI), and the gone-event pass leaves it to the move: its event is
// not in the read, yet nothing changes; the move then decides (gone).
func TestMoveCancelAndGone(t *testing.T) {
	g, c := moveRig(t)
	r := g.moving(t, c, g.booked(t, "guest@example.net", slotA), slotB)
	before, _ := g.m.Store.Load(r.ID)
	if err := g.m.CancelRequest(r.ID); !errors.Is(err, ErrNotBooked) {
		t.Errorf("CLI cancel during a move: %v", err)
	}
	c.badGet = ""
	delete(g.cal.objs, r.ID+".ics")
	rep, mass, err := g.m.Gone(context.Background(), map[string]bool{})
	after, _ := g.m.Store.Load(r.ID)
	if err != nil || mass != "" || rep.Gone != 0 || string(after.Data) != string(before.Data) || after.State != Rescheduling {
		t.Errorf("gone pass during a move: %+v %q %v %s", rep, mass, err, after.State)
	}
	rep = g.turn(t)
	wantState(t, g.byEmail(t, r.d.Email), Cancelled, MailMoveGone)
	if rep.Gone != 1 {
		t.Errorf("move decided: %+v", rep)
	}
	relay := &fakeRelay{}
	if srep := g.send(t, g.outbox(t, relay, fakeDNS{})); srep.Sent != 1 || srep.Stale != 0 || relay.mails[0].to != "guest@example.net" {
		t.Errorf("the gone mail: %+v", srep)
	}
}

// noBudget is a budget with no room for any mail.
func noBudget(tenant string) *Budget {
	b := NewBudget(100, 100)
	b.Add(tenant, 4, 0, Summary{})
	return b
}

// sendAfterCancel sends the due mails of a cancelled request: only the two
// cancel mails go out, the CANCEL first, never a METHOD:REQUEST; every
// mail about the booking ends as stale.
func (g *rig) sendAfterCancel(t *testing.T, name string, r *req, stale ...string) {
	t.Helper()
	got := g.byEmail(t, r.d.Email)
	if got.State != Cancelled {
		t.Fatalf("%s: state %s", name, got.State)
	}
	relay := &fakeRelay{}
	rep := g.send(t, g.outbox(t, relay, fakeDNS{}))
	if len(relay.mails) != 2 || relay.mails[0].to != "guest@example.net" || !strings.Contains(decoded(t, relay.mails[0].msg), "METHOD:CANCEL") ||
		relay.mails[1].to != "anna@example.org" || rep.Stale != len(stale) {
		t.Fatalf("%s: %+v, %d mails", name, rep, len(relay.mails))
	}
	for _, m := range relay.mails {
		if strings.Contains(decoded(t, m.msg), "METHOD:REQUEST") {
			t.Errorf("%s: a REQUEST after the cancel", name)
		}
	}
	got = g.byEmail(t, r.d.Email)
	for _, k := range stale {
		if got.d.Mails[k] != "ended" {
			t.Errorf("%s: %s is %q", name, k, got.d.Mails[k])
		}
	}
}

// A mail about a booking that no longer stands never goes out after its
// cancel (S1 of the review): (a) a cancel during a move that runs when the
// move works, (b) a cancel after a move whose mails wait for the budget,
// (c) a cancel after a booking whose mails wait; "could not cancel" and a
// move failure mail end too.
func TestStaleMails(t *testing.T) {
	g, c := moveRig(t)
	r := g.booked(t, "guest@example.net", slotA)
	c.putErrs = []error{errors.New("500")}
	c.hook = func() { g.cal.getDown = true }
	g.turn(t, g.moveEntry(t, r, keys.Reschedule, 0, slotB))
	c.hook = nil
	g.turn(t, g.cancelEntry(t, r, keys.Cancel))
	g.cal.getDown = false
	if rep := g.turn(t); rep.Moved != 1 || rep.Cancelled != 1 {
		t.Fatalf("(a): %+v", rep)
	}
	g.sendAfterCancel(t, "(a)", r, MailMoved, MailMovedNotice)

	g, _ = moveRig(t)
	r = g.booked(t, "guest@example.net", slotA)
	g.turn(t, g.moveEntry(t, r, keys.Reschedule, 0, slotB))
	o := g.outbox(t, &fakeRelay{}, fakeDNS{})
	o.Budget = noBudget(g.m.T.Name)
	g.send(t, o)
	g.turn(t, g.cancelEntry(t, r, keys.Cancel))
	g.sendAfterCancel(t, "(b)", r, MailMoved, MailMovedNotice)

	g = newRig(t)
	r = g.request(t, "guest@example.net", slotA)
	g.turn(t, g.confirmEntry(t, r))
	o = g.outbox(t, &fakeRelay{}, fakeDNS{})
	o.Budget = noBudget(g.m.T.Name)
	g.send(t, o)
	r = g.byEmail(t, "guest@example.net")
	r.d.Mails[MailCancelFailed], r.d.Mails[MailMoveFailed] = "due", "due"
	if err := g.m.save(r); err != nil {
		t.Fatal(err)
	}
	g.turn(t, g.cancelEntry(t, r, keys.HostCancel))
	g.sendAfterCancel(t, "(c)", r, MailBooked, MailNotice, MailCancelFailed, MailMoveFailed)
}

// While a cancel is under way the mails about the booking wait (neither
// sent nor ended): a cancel that fails returns to booked, and then they go
// out.
func TestMailsWaitWhileCancelling(t *testing.T) {
	g := newRig(t)
	r := g.request(t, "guest@example.net", slotA)
	g.turn(t, g.confirmEntry(t, r))
	g.cal.delDown = true
	g.turn(t, g.cancelEntry(t, g.byEmail(t, "guest@example.net"), keys.HostCancel))
	relay := &fakeRelay{}
	rep := g.send(t, g.outbox(t, relay, fakeDNS{}))
	got := g.byEmail(t, "guest@example.net")
	if got.State != Cancelling || len(relay.mails) != 0 || rep.Ended != 0 || got.d.Mails[MailBooked] != "due" || got.d.Mails[MailNotice] != "due" {
		t.Fatalf("while cancelling: %s %+v %v", got.State, rep, got.d.Mails)
	}
	g.now = g.now.Add(3 * time.Hour)
	g.turn(t)
	rep = g.send(t, g.outbox(t, relay, fakeDNS{}))
	if got = g.byEmail(t, "guest@example.net"); got.State != Booked || rep.Sent != 3 || got.d.Mails[MailBooked] != "sent" || got.d.Mails[MailCancelFailed] != "sent" {
		t.Errorf("after the failed cancel: %s %+v %v", got.State, rep, got.d.Mails)
	}
}

// During a move the first cancel stands, as outside a move: a guest cancel
// after a host cancel does not make the guest the canceller.
func TestMoveCancelFirstWins(t *testing.T) {
	g, c := moveRig(t)
	r := g.moving(t, c, g.booked(t, "guest@example.net", slotA), slotB)
	g.turn(t, g.cancelEntry(t, r, keys.HostCancel))
	rep := g.turn(t, g.cancelEntry(t, r, keys.Cancel))
	got := g.byEmail(t, r.d.Email)
	if !got.d.CancelPending || !got.d.CancelHost || rep.Dropped["state"] != 1 {
		t.Errorf("second cancel: %+v %+v", got.d, rep)
	}
}

// A move that starts and waits holds its target: the turn reports it, so
// the slots are pushed at once.
func TestMoveStartReported(t *testing.T) {
	g, c := moveRig(t)
	r := g.booked(t, "guest@example.net", slotA)
	c.putErrs = []error{errors.New("500")}
	c.hook = func() { g.cal.getDown = true }
	rep := g.turn(t, g.moveEntry(t, r, keys.Reschedule, 0, slotB))
	if rep.Moving != 1 || rep.Moved+rep.Unmoved != 0 || g.byEmail(t, r.d.Email).State != Rescheduling {
		t.Errorf("%+v", rep)
	}
}
