// SPDX-License-Identifier: AGPL-3.0-or-later

package booking

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/al-maisan/anarchy/internal/core"
	"github.com/al-maisan/anarchy/internal/keys"
	"github.com/al-maisan/anarchy/internal/mail"
	"github.com/al-maisan/anarchy/internal/slotenc"
)

// confirmMailLate: a confirm mail still unsent this long after intake ends
// its request (design 3.16), so no confirm mail arrives a day late.
const (
	confirmMailLate = 10 * time.Minute
	maxDNSTries     = 3 // domain checks that timed out, then the request is skipped (3.5 step 2)
)

// Attempt is the attempt record of one mail (design 3.16). It is written
// before each send, so a send whose outcome was lost (also by a crash) is
// counted and backs off.
type Attempt struct {
	InFlight bool  `json:"in_flight,omitempty"` // written before the send, cleared after
	Unknown  int   `json:"unknown,omitempty"`   // sends with an unknown outcome so far
	NextMS   int64 `json:"next_ms,omitempty"`   // not tried again before this time
}

// Mailer sends one message (mail.Relay does).
type Mailer interface {
	Send(ctx context.Context, from, to string, msg []byte) (mail.Outcome, error)
}

// Watch follows the relay across the send phase (design 3.13, 3.16:
// "SMTP down"). Blocked: no mail may start now (while "SMTP down" is on,
// only one test mail per run, after its back-off). Record takes the outcome
// of every send.
type Watch interface {
	Blocked(now time.Time) bool
	Record(out mail.Outcome, err error, now time.Time)
}

// errBuildPanic: a mail panicked while it was built.
var errBuildPanic = errors.New("panic")

// ErrRelay: the relay refused before the body was sent (no connection, a
// 4xx, …). The send phase stops: the next mails would fail the same way.
var ErrRelay = errors.New("relay refused the session")

// Outbox sends one tenant's due mails in the send phase.
type Outbox struct {
	T        Tenant
	Notice   string // the tenant's notice address
	ReplyTo  string // Reply-To of guest mails (the tenant's, else the sender)
	BaseURL  string // public_base_url without a trailing slash
	IDDomain string // the Message-ID domain
	NoMail   *keys.NoMail
	Store    *core.Store
	Relay    Mailer
	DNS      mail.Resolver
	Now      func() time.Time
	Budget   *Budget // the run's mail budgets; nil sends nothing
	Guard    Guard
	Watch    Watch // nil: no watch (tests)
}

// SendReport counts what a send did, and the alerts (kinds only).
type SendReport struct {
	Sent, Unknown, Ended int
	Waiting              int // over a budget: tried again in a later run
	NoMail, Past, Stale  int // ended: never-mail list; slot passed; the booking no longer stands
	AddressCap           int // ended: service-wide per-address cap
	Panics               int // ended: a panic while the mail was built (counts against the tenant)
	Alerts               []string
}

type job struct {
	r    *req
	kind string
}

// Send sends the tenant's due mails: follow-up mails before confirm mails,
// oldest request first, until share (no new mail starts after it; a mail
// in flight is not cut) or the end of ctx.
func (o *Outbox) Send(ctx context.Context, share time.Time) (SendReport, error) {
	var rep SendReport
	rs, err := loadAll(o.Store)
	if err != nil {
		return rep, err
	}
	now := o.Now()
	var follow, confirms []job
	for _, r := range rs {
		changed := false
		for kind, a := range r.d.Attempts {
			if a.InFlight { // a send whose outcome is not known: a crash after the attempt record
				a.InFlight, a.Unknown = false, a.Unknown+1
				a.NextMS = now.Add(mail.Backoff(a.Unknown)).UnixMilli()
				o.counted(r, kind, now)
				changed = true
			}
		}
		// A confirm mail goes out only while its request is new: one replaced
		// or expired before it was sent never goes out.
		if r.d.Mails[MailConfirm] == "due" && (r.State != New || now.After(time.UnixMilli(r.IntakeMS).Add(confirmMailLate))) {
			end(r, MailConfirm)
			rep.Ended++
			changed = true
		}
		if changed {
			if err := saveReq(o.Store, r); err != nil {
				return rep, err
			}
		}
		for kind, v := range r.d.Mails {
			if a := r.d.Attempts[kind]; v != "due" || (a != nil && mail.Waiting(now, a.NextMS)) {
				continue
			}
			if kind == MailConfirm {
				confirms = append(confirms, job{r, kind})
			} else {
				follow = append(follow, job{r, kind})
			}
		}
	}
	order := func(js []job) {
		sort.Slice(js, func(i, j int) bool {
			if js[i].r.IntakeMS != js[j].r.IntakeMS {
				return js[i].r.IntakeMS < js[j].r.IntakeMS
			}
			return js[i].r.ID+js[i].kind < js[j].r.ID+js[j].kind
		})
	}
	order(follow)
	order(confirms)
	// The domain check is part of the tenant's share (design 3.16), so slow
	// domains of one tenant cannot take the others' time.
	dctx, cancel := context.WithDeadline(ctx, share)
	confirms, err = o.checkDomains(dctx, confirms, &rep)
	cancel()
	if err != nil {
		return rep, err
	}
	for _, j := range append(follow, confirms...) {
		if ctx.Err() != nil || !o.Now().Before(share) || (o.Watch != nil && o.Watch.Blocked(o.Now())) {
			break // the rest goes in the next run
		}
		if skip, err := o.gate(j, &rep); err != nil {
			return rep, err
		} else if skip {
			continue
		}
		if err := o.send(ctx, j, &rep); err != nil {
			return rep, err
		}
	}
	return rep, nil
}

// end ends a mail for good; a confirm mail that is never sent ends its
// request.
func end(r *req, kind string) {
	r.d.Mails[kind] = "ended"
	delete(r.d.Attempts, kind)
	if kind == MailConfirm && r.State == New {
		r.State = Expired
	}
}

// checkDomains does the MX/A check of the guests' domains before their
// confirm mails (design 3.5 step 2): "no such name" skips the request; a
// time-out waits for the next run, at most maxDNSTries times.
func (o *Outbox) checkDomains(ctx context.Context, js []job, rep *SendReport) ([]job, error) {
	if len(js) == 0 {
		return nil, nil
	}
	domains := make([]string, len(js))
	for i, j := range js {
		domains[i] = strings.ToLower(j.r.d.Email[strings.LastIndexByte(j.r.d.Email, '@')+1:])
	}
	res := mail.CheckDomains(ctx, o.DNS, domains)
	var keep []job
	for i, j := range js {
		switch res[domains[i]] {
		case mail.DomainOK:
			keep = append(keep, j)
			continue
		case mail.DomainSkipped:
			continue // not checked in this run's share: no try spent
		case mail.DomainRetry:
			if j.r.d.DNSTries++; j.r.d.DNSTries < maxDNSTries {
				break
			}
			fallthrough
		default:
			end(j.r, MailConfirm)
			rep.Ended++
		}
		if err := saveReq(o.Store, j.r); err != nil {
			return nil, err
		}
	}
	return keep, nil
}

// send sends one mail: attempt record, send, outcome (design 3.16).
func (o *Outbox) send(ctx context.Context, j job, rep *SendReport) error {
	msg, to, err := o.build(j)
	if err != nil { // also a panic while it was built: that mail only ends
		end(j.r, j.kind)
		rep.Ended++
		if errors.Is(err, errBuildPanic) {
			rep.Panics++
		}
		rep.Alerts = append(rep.Alerts, "mail_build")
		return saveReq(o.Store, j.r)
	}
	if j.r.d.Attempts == nil {
		j.r.d.Attempts = map[string]*Attempt{}
	}
	a := j.r.d.Attempts[j.kind]
	if a == nil {
		a = &Attempt{}
		j.r.d.Attempts[j.kind] = a
	}
	a.InFlight = true
	if err := saveReq(o.Store, j.r); err != nil {
		return err
	}
	out, serr := o.Relay.Send(ctx, o.T.Sender, to, msg) // the error may name the relay, never the mail: not kept
	a.InFlight = false
	if o.Watch != nil {
		o.Watch.Record(out, serr, o.Now())
	}
	switch out {
	case mail.Accepted:
		markSent(&j.r.State, &j.r.d, j.kind, o.Now())
		rep.Sent++
		o.counted(j.r, j.kind, o.Now())
	case mail.Unknown:
		a.Unknown++
		a.NextMS = o.Now().Add(mail.Backoff(a.Unknown)).UnixMilli()
		rep.Unknown++
		o.counted(j.r, j.kind, o.Now())
	case mail.Failed:
		end(j.r, j.kind)
		rep.Ended++
		rep.Alerts = append(rep.Alerts, "smtp_refused")
	case mail.Deferred: // this mail put off by a working relay: not counted, tried in the next run
	default: // Retry: not counted, tried in the next run
		if err := saveReq(o.Store, j.r); err != nil {
			return err
		}
		return ErrRelay
	}
	return saveReq(o.Store, j.r)
}

// build writes one mail from the state as it is now.
func (o *Outbox) build(j job) (msg []byte, to string, err error) {
	defer func() {
		if v := recover(); v != nil {
			msg, err = nil, fmt.Errorf("mail %s: %w", j.kind, errBuildPanic)
		}
	}()
	r, t := j.r, &o.T
	start, length, ok := slotenc.Parse(r.d.Slot)
	if !ok {
		return nil, "", errors.New("bad slot in state")
	}
	slot := mail.Slot{Start: start, Length: length, Zone: t.Params.Loc}
	tk, err := t.Masters.TenantKey(r.Epoch, t.Name)
	if err != nil {
		return nil, "", err
	}
	link := func(route string, p keys.Purpose, gen uint64) (string, error) {
		tok, err := keys.Token(tk, r.ID, p, gen)
		return o.BaseURL + "/" + t.Name + "/" + route + "#t=" + tok + "&s=" + r.d.Slot, err // the slot only for display (design 3.2)
	}
	page := o.BaseURL + "/" + t.Name + "/"
	m := mail.Message{FromName: t.DisplayName, From: t.Sender, To: r.d.Email, ReplyTo: o.ReplyTo, IDDomain: o.IDDomain, Date: o.Now()}
	host := toTenant(r, j.kind)
	if host {
		m.To, m.ReplyTo = o.Notice, ""
	}
	var text mail.Text
	switch j.kind {
	case MailConfirm:
		var u string
		if u, err = link("confirm", keys.Confirm, 0); err != nil {
			return nil, "", err
		}
		nomail := o.BaseURL + "/" + t.Name + "/nomail#t=" + o.NoMail.Token(r.d.Email)
		text, err = mail.ConfirmText(t.Title, slot, u, nomail, t.ConfirmLifetime)
	case MailBooked, MailNotice, MailMoved, MailMovedNotice:
		cp, rp := keys.Cancel, keys.Reschedule
		if host {
			cp, rp = keys.HostCancel, keys.HostReschedule
		}
		cu, err := link("cancel", cp, 0)
		if err != nil {
			return nil, "", err
		}
		ru, err := link("reschedule", rp, r.d.Generation)
		if err != nil {
			return nil, "", err
		}
		switch j.kind {
		case MailBooked:
			text, err = mail.BookedText(t.Title, t.DisplayName, slot, cu, ru, r.d.VideoURL)
		case MailNotice:
			text, err = mail.NoticeText(t.Title, r.d.Name, r.d.Email, r.d.Note, slot, cu, ru, r.d.VideoURL)
		default:
			lm := r.d.LastMove
			if lm == nil {
				return nil, "", errors.New("no last move in state")
			}
			from, flen, ok := slotenc.Parse(lm.From)
			if !ok {
				return nil, "", errors.New("bad slot in state")
			}
			fs := mail.Slot{Start: from, Length: flen, Zone: t.Params.Loc}
			if j.kind == MailMoved {
				text, err = mail.MovedText(t.Title, t.DisplayName, fs, slot, lm.Actor == ActorHost, cu, ru, r.d.VideoURL)
			} else {
				text, err = mail.MovedNoticeText(t.Title, r.d.Name, r.d.Email, r.d.Note, fs, slot, lm.Actor == ActorHost, cu, ru, r.d.VideoURL)
			}
		}
		if err != nil {
			return nil, "", err
		}
		ev, err := eventOf(t, r, o.Now())
		if err != nil {
			return nil, "", err
		}
		if m.Calendar, err = ev.ICS("REQUEST"); err != nil {
			return nil, "", err
		}
		m.Method = "REQUEST"
	case MailCancel, MailCancelNotice:
		if j.kind == MailCancel {
			text, err = mail.CancelText(t.Title, t.DisplayName, slot, r.d.CancelHost, page)
		} else {
			text, err = mail.CancelNoticeText(t.Title, r.d.Name, r.d.Email, slot, r.d.CancelHost)
		}
		if err != nil {
			return nil, "", err
		}
		ev, err := eventOf(t, r, o.Now())
		if err != nil {
			return nil, "", err
		}
		ev.Cancel = true
		if m.Calendar, err = ev.ICS("CANCEL"); err != nil {
			return nil, "", err
		}
		m.Method = "CANCEL"
	case MailGoneNotice:
		text, err = mail.GoneNoticeText(t.Title, r.d.Name, r.d.Email, slot)
	case MailCancelFailed:
		p := keys.Cancel
		if host { // the tenant cancelled: the failure goes to the tenant (3.19)
			p = keys.HostCancel
		}
		var u string
		if u, err = link("cancel", p, 0); err != nil {
			return nil, "", err
		}
		text, err = mail.CancelFailedText(t.Title, slot, u)
	case MailTaken:
		text, err = mail.TakenText(t.Title, slot, page)
	case MailFailed:
		text, err = mail.FailedText(t.Title, slot, page)
	case MailExpiredLink:
		text, err = mail.ExpiredText(t.Title, page)
	case MailReplaced:
		text, err = mail.ReplacedText(t.Title, page)
	default:
		reason, ok := moveReasons[j.kind]
		if !ok {
			return nil, "", fmt.Errorf("unknown mail %q", j.kind)
		}
		text, err = mail.MoveText(t.Title, slot, reason, page)
	}
	if err != nil {
		return nil, "", err
	}
	m.Subject, m.Text = text.Subject, text.Body
	b, _, err := m.Bytes()
	return b, m.To, err
}

// moveReasons are the move failure mails, to the guest and (suffix
// hostMail) to the tenant (design 3.19).
var moveReasons = map[string]mail.MoveReason{
	MailMoveFailed: mail.MoveFailed, MailMoveFailed + hostMail: mail.MoveFailed,
	MailMoveReply: mail.MoveReply, MailMoveReply + hostMail: mail.MoveReply,
	MailMoveUnconfirmed: mail.MoveUnconfirmed, MailMoveUnconfirmed + hostMail: mail.MoveUnconfirmed,
	MailMoveLate: mail.MoveLate, MailMoveLate + hostMail: mail.MoveLate,
	MailMoveOld: mail.MoveOld, MailMoveOld + hostMail: mail.MoveOld,
	MailMoveMax: mail.MoveMax, MailMoveGone: mail.MoveGone,
}

// knownExpired: an expired request stays known this long after its intake
// plus the link lifetime, so a late click gets the "link expired" mail
// (design 3.13: expired within the last day).
const knownExpired = 24*time.Hour + confirmMailLate

// Known lists the request IDs the api may accept a link entry for (design
// 3.13): open requests, booked, cancelling and rescheduling ones before
// their (old) start, and expired ones within the last day; newest first,
// at most max.
func Known(store *core.Store, now time.Time, lifetime time.Duration, max int) ([]string, error) {
	rs, err := loadAll(store)
	if err != nil {
		return nil, err
	}
	var keep []*req
	for _, r := range rs {
		switch r.State {
		case New, ConfirmSent, Confirmed, Booking:
			keep = append(keep, r)
		case Booked, Cancelling, Rescheduling:
			if start, _, ok := slotenc.Parse(r.d.Slot); ok && now.Before(start) {
				keep = append(keep, r)
			}
		case Expired:
			if now.Before(time.UnixMilli(r.IntakeMS).Add(lifetime + knownExpired)) {
				keep = append(keep, r)
			}
		}
	}
	sort.Slice(keep, func(i, j int) bool { return keep[i].IntakeMS > keep[j].IntakeMS })
	ids := []string{}
	for _, r := range keep[:min(len(keep), max)] {
		ids = append(ids, r.ID)
	}
	return ids, nil
}
