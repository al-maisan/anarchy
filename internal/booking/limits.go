// SPDX-License-Identifier: AGPL-3.0-or-later

package booking

import (
	"errors"
	"strings"
	"time"

	"github.com/al-maisan/anarchy/internal/core"
	"github.com/al-maisan/anarchy/internal/fields"
	"github.com/al-maisan/anarchy/internal/slotenc"
)

// The limits of design 3.18 and 3.20. "Per day" and "per week" are the
// last 24 hours and 7 days on core's clock: a rolling window never lets
// twice a budget out around midnight, which a relay's own daily quota
// might not take.
const (
	day       = 24 * time.Hour
	week      = 7 * day
	keepCount = 2 * day // counted sends kept in a request: enough for every window
	maxCounts = 200     // counted sends per request (a mail backs off to 30 min, so about 50 a day)
	// DomainDay is the cap on new requests per address domain per tenant
	// per day (design 3.12); the large mail providers below count by the
	// full address key only (the per-address limits).
	DomainDay = 20
)

// bigProviders are domains shared by very many people: a per-domain cap
// on them would refuse real guests, so they count by the address alone.
var bigProviders = map[string]bool{
	"gmail.com": true, "outlook.com": true, "hotmail.com": true, "live.com": true, "yahoo.com": true,
	"icloud.com": true, "me.com": true,
	"gmx.de": true, "gmx.net": true, "web.de": true, "t-online.de": true, "aol.com": true,
}

// Caps are a tenant's limits on new requests and its booking caps (design
// 3.20).
type Caps struct {
	ConfirmsPerAddressDay    int // new requests (each one confirm mail) per address per day
	FutureBookingsPerAddress int // bookings per address whose slot has not started
	SharePercent             int // future bookings as a share of the slots in the horizon
	PerDay, PerWeek          int // bookings confirmed in the last day / week
}

// counts: a request in this state counts towards the per-address and the
// per-tenant booking caps (design 3.13 (b)). The one place that says so.
func counts(state string) bool {
	switch state {
	case Confirmed, Booking, Booked, Cancelling, Rescheduling:
		return true
	}
	return false
}

// future: a counted request whose slot has not started at at (during a
// move: one of its two slots, notStarted), or one that cannot be dated
// (fail closed).
func future(r *req, at time.Time) bool {
	return counts(r.State) && (unreadable(r) || notStarted(r, at))
}

// unreadable: the request's slot, or a move's target, cannot be read.
func unreadable(r *req) bool {
	_, _, ok := slotenc.Parse(r.d.Slot)
	if r.d.Move != nil {
		_, _, okTo := slotenc.Parse(r.d.Move.To)
		ok = ok && okTo
	}
	return !ok
}

// addressFuture is the number of future bookings of an address key.
func addressFuture(rs []*req, key string, at time.Time) int {
	n := 0
	for _, r := range rs {
		if future(r, at) && fields.AddressKey(r.d.Email) == key {
			n++
		}
	}
	return n
}

// Count is one counted send of a mail: the relay took it or the outcome
// is unknown (design 3.16). The budgets are summed from these, so there
// is no counter apart from the request files that could drift.
type Count struct {
	Kind string `json:"k"`
	MS   int64  `json:"ms"`
}

// countSend records a counted send in the request.
func countSend(d *Data, kind string, at time.Time) {
	keep := d.Counted[:0]
	for _, c := range d.Counted {
		if at.Sub(time.UnixMilli(c.MS)) < keepCount {
			keep = append(keep, c)
		}
	}
	if len(keep) >= maxCounts {
		keep = keep[1:]
	}
	d.Counted = append(keep, Count{Kind: kind, MS: at.UnixMilli()})
}

// Guard is core's state shared by all tenants (design 3.18): the
// never-mail list and the service-wide count of confirm mails per address.
type Guard interface {
	Blocked(addr string) bool                 // the address is on the never-mail list
	NoMail(token string) (bool, error)        // adds a token's address; false = not a valid token
	AddressAllowed(addr string) bool          // the address is under the service-wide cap today
	AddressCounted(addr string, at time.Time) // one confirm mail to the address counted (kept by core, written once per send phase)
}

// ErrNoMailFull: the never-mail list has reached its file cap. The entry
// is dropped with an alert; the operator must act.
var ErrNoMailFull = errors.New("never-mail list is full")

// Summary is what a tenant's request files say about the limits.
type Summary struct {
	ConfirmMails, Mails int             // counted sends in the last day
	NewDay, NewWeek     int             // counted bookings confirmed in the last day / week
	Future              int             // counted bookings whose slot has not started
	slots               map[string]bool // their slots: one still offered is not also counted as free
}

// Summarize reads a tenant's requests for the limits.
func Summarize(store *core.Store, now time.Time) (Summary, error) {
	rs, err := loadAll(store)
	if err != nil {
		return Summary{}, err
	}
	return summarize(rs, now), nil
}

func summarize(rs []*req, now time.Time) Summary {
	s := Summary{slots: map[string]bool{}}
	for _, r := range rs {
		for _, c := range r.d.Counted {
			if now.Sub(time.UnixMilli(c.MS)) < day {
				s.Mails++
				if c.Kind == MailConfirm {
					s.ConfirmMails++
				}
			}
		}
		if !counts(r.State) {
			continue
		}
		if age := now.Sub(time.UnixMilli(r.d.ConfirmMS)); age < week {
			s.NewWeek++
			if age < day {
				s.NewDay++
			}
		}
		if future(r, now) {
			s.Future++
			s.slots[r.d.Slot] = true
			if r.d.Move != nil {
				s.slots[r.d.Move.To] = true // a move's target is held too, not free
			}
		}
	}
	return s
}

// notStarted: the request's slot has not started as of now; during a move,
// one of its two slots has not (the booking counts once).
func notStarted(r *req, now time.Time) bool {
	ids := []string{r.d.Slot}
	if r.d.Move != nil {
		ids = append(ids, r.d.Move.To)
	}
	for _, id := range ids {
		if start, _, ok := slotenc.Parse(id); ok && start.After(now) {
			return true
		}
	}
	return false
}

// held: the limits still count the request (Summarize), so retention keeps
// its file: a counted send in the last day, or a booking confirmed in the
// last week in a state the caps count.
func held(r *req, now time.Time) bool {
	for _, c := range r.d.Counted {
		if now.Sub(time.UnixMilli(c.MS)) < day {
			return true
		}
	}
	return counts(r.State) && now.Sub(time.UnixMilli(r.d.ConfirmMS)) < week
}

// Budget holds the four mail budgets of one run (design 3.18), checked at
// send time; the global numbers win over every tenant value.
type Budget struct {
	confirmDay, totalDay int // global
	confirms, total      int
	tenants              map[string]*tenantBudget
}

type tenantBudget struct{ confirmDay, totalDay, confirms, total int }

// NewBudget starts a run's budget with the global numbers.
func NewBudget(confirmDay, totalDay int) *Budget {
	return &Budget{confirmDay: confirmDay, totalDay: totalDay, tenants: map[string]*tenantBudget{}}
}

// Add adds a tenant that may send, with its numbers and what its files
// counted. Its files must not also be given to AddGlobal.
func (b *Budget) Add(tenant string, confirmDay, totalDay int, s Summary) {
	b.tenants[tenant] = &tenantBudget{confirmDay: confirmDay, totalDay: totalDay, confirms: s.ConfirmMails, total: s.Mails}
	b.AddGlobal(s)
}

// AddGlobal counts files that send nothing this run (a tenant off, or
// one no longer configured) towards the global budgets only.
func (b *Budget) AddGlobal(s Summary) {
	b.confirms += s.ConfirmMails
	b.total += s.Mails
}

// allow: one more mail of kind fits every budget. A tenant the budget does
// not know sends nothing.
func (b *Budget) allow(tenant, kind string) bool {
	t := b.tenants[tenant]
	if t == nil || t.total >= t.totalDay || b.total >= b.totalDay {
		return false
	}
	return kind != MailConfirm || (t.confirms < t.confirmDay && b.confirms < b.confirmDay)
}

func (b *Budget) count(tenant, kind string) {
	t := b.tenants[tenant]
	if t == nil {
		return
	}
	t.total++
	b.total++
	if kind == MailConfirm {
		t.confirms++
		b.confirms++
	}
}

// Reasons are the tenant's pause reasons from the budgets (design 3.18).
func (b *Budget) Reasons(tenant string) []string {
	var out []string
	if t := b.tenants[tenant]; t != nil {
		if t.confirms >= t.confirmDay {
			out = append(out, "confirm_budget")
		}
		if t.total >= t.totalDay {
			out = append(out, "mail_total")
		}
	}
	if b.confirms >= b.confirmDay {
		out = append(out, "mail_global_confirm")
	}
	if b.total >= b.totalDay {
		out = append(out, "mail_global_total")
	}
	return out
}

// BookingsCapped: a tenant's booking caps are reached (design 3.20): the
// share of the slots in the horizon (free are the slots still offered; one
// a counted booking holds is counted once), or the new bookings of the
// last day or week. free nil: there is no slot list (a paused refresh), so
// the share is not checked; an empty list is a full horizon.
func BookingsCapped(s Summary, free []string, c Caps) bool {
	n := 0
	for _, f := range free {
		if !s.slots[f] {
			n++
		}
	}
	share := free != nil && s.Future > 0 && s.Future*100 >= c.SharePercent*(s.Future+n)
	return share || s.NewDay >= c.PerDay || s.NewWeek >= c.PerWeek
}

// overCap checks a confirm against the booking caps again (design 3.13
// (b)) and returns the reason to refuse it, or "". r is not confirmed yet,
// so it does not count itself.
func (m *Machine) overCap(rs []*req, r *req, at time.Time) string {
	switch {
	case addressFuture(rs, fields.AddressKey(r.d.Email), at) >= m.T.Caps.FutureBookingsPerAddress:
		return "address_future"
	case BookingsCapped(summarize(rs, at), m.Free, m.T.Caps):
		return "bookings_cap"
	}
	return ""
}

// limit checks a new request against the limits on new requests (design
// 3.5 step 2, 3.12, 3.18) and returns the reason to drop it, or "".
func (m *Machine) limit(rs []*req, addr string, at time.Time) string {
	if m.Off {
		return "paused"
	}
	if m.Guard != nil && m.Guard.Blocked(addr) {
		return "nomail"
	}
	key := fields.AddressKey(addr)
	domain := key[strings.LastIndexByte(key, '@')+1:]
	var sameDay, sameDomain int
	for _, r := range rs {
		k := fields.AddressKey(r.d.Email)
		recent := at.Sub(time.UnixMilli(r.IntakeMS)) < day
		if recent && k == key {
			sameDay++
		}
		if recent && k[strings.LastIndexByte(k, '@')+1:] == domain {
			sameDomain++
		}
	}
	switch {
	case sameDay >= m.T.Caps.ConfirmsPerAddressDay:
		return "address_day"
	case addressFuture(rs, key, at) >= m.T.Caps.FutureBookingsPerAddress:
		return "address_future"
	case !bigProviders[domain] && sameDomain >= DomainDay:
		return "domain_day"
	}
	return ""
}

// noMail applies a never-mail entry: a valid token's address goes on the
// list (design 3.18). Without a guard it is dropped like before.
func (m *Machine) noMail(p core.Pending, rep *Report) error {
	if m.Guard == nil {
		rep.drop("nomail_off")
		return nil
	}
	ok, err := m.Guard.NoMail(p.Entry.Token)
	if errors.Is(err, ErrNoMailFull) {
		rep.drop("nomail_full")
		rep.Alerts = append(rep.Alerts, "nomail_full")
		return nil
	}
	if err != nil {
		return err
	}
	if !ok {
		rep.drop("nomail_token")
		return nil
	}
	rep.NoMail++
	return nil
}

// toTenant: the mail goes to the tenant's notice address, not to the
// guest. The mail build and the never-mail gate both decide by it.
func toTenant(r *req, kind string) bool {
	switch kind {
	case MailNotice, MailCancelNotice, MailGoneNotice, MailMovedNotice:
		return true
	case MailCancelFailed:
		return r.d.CancelHost // the tenant cancelled (design 3.19)
	}
	_, move := moveReasons[kind] // a move failure mail: the "_host" one to the tenant
	return move && strings.HasSuffix(kind, hostMail)
}

// live: the mail is about a booking that still stands (its event, its
// links, "your original time stands", "could not cancel"). It goes out
// only while the request is booked or rescheduling.
func live(kind string) bool {
	switch kind {
	case MailBooked, MailNotice, MailMoved, MailMovedNotice, MailCancelFailed:
		return true
	}
	_, move := moveReasons[kind]
	return move && kind != MailMoveGone
}

// gate is the send phase's check before a mail (design 3.18): a guest on
// the never-mail list gets no mail (mails to the tenant still go); a mail
// about a booking that no longer stands ends (it waits while a cancel is
// under way, which may end at the booking again), so no METHOD:REQUEST or
// live link follows a cancel; a follow-up mail whose slot has passed
// (during a move: both slots) is dropped; a mail over a budget waits; a
// confirm mail over the service-wide per-address cap ends.
// skip = do not send it now.
func (o *Outbox) gate(j job, rep *SendReport) (skip bool, err error) {
	r := j.r
	stands := r.State == Booked || r.State == Rescheduling
	switch {
	case !toTenant(r, j.kind) && o.Guard != nil && o.Guard.Blocked(r.d.Email):
		rep.NoMail++
	case live(j.kind) && r.State == Cancelling:
		return true, nil // decided once the cancel is
	case live(j.kind) && !stands:
		rep.Stale++
	case j.kind != MailConfirm && !notStarted(r, o.Now()):
		rep.Past++
	case o.Budget == nil || !o.Budget.allow(o.T.Name, j.kind):
		rep.Waiting++
		return true, nil
	case j.kind == MailConfirm && o.Guard != nil && !o.Guard.AddressAllowed(r.d.Email):
		rep.AddressCap++
	default:
		return false, nil
	}
	end(r, j.kind)
	rep.Ended++
	return true, saveReq(o.Store, r)
}

// counted records a counted send: in the request (saved by the caller),
// the run's budget and, for a confirm mail, the service-wide per-address
// count.
func (o *Outbox) counted(r *req, kind string, at time.Time) {
	countSend(&r.d, kind, at)
	if o.Budget != nil {
		o.Budget.count(o.T.Name, kind)
	}
	if kind == MailConfirm && o.Guard != nil {
		o.Guard.AddressCounted(r.d.Email, at)
	}
}
