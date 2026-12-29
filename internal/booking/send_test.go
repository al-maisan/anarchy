// SPDX-License-Identifier: AGPL-3.0-or-later

package booking

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net"
	netmail "net/mail"
	"net/url"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/al-maisan/anarchy/internal/keys"
	"github.com/al-maisan/anarchy/internal/mail"
)

type sent struct{ from, to, msg string }

// decoded is a mail's headers and its decoded parts, for the checks.
func decoded(t *testing.T, msg string) string {
	t.Helper()
	m, err := netmail.ReadMessage(strings.NewReader(msg))
	if err != nil {
		t.Fatal(err)
	}
	_, params, _ := mime.ParseMediaType(m.Header.Get("Content-Type"))
	out := ""
	for k, v := range m.Header {
		out += k + ": " + strings.Join(v, ",") + "\n"
	}
	r := multipart.NewReader(m.Body, params["boundary"])
	for {
		p, err := r.NextPart() // decodes quoted-printable
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(p)
		if p.Header.Get("Content-Transfer-Encoding") == "base64" {
			b, _ = base64.StdEncoding.DecodeString(strings.ReplaceAll(string(b), "\r\n", ""))
		}
		out += string(b)
	}
}

// fakeRelay answers with the outcomes in order (then Accepted) and
// records each mail; check runs before the answer.
type fakeRelay struct {
	outs  []mail.Outcome
	mails []sent
	check func()
}

func (f *fakeRelay) Send(_ context.Context, from, to string, msg []byte) (mail.Outcome, error) {
	if f.check != nil {
		f.check()
	}
	f.mails = append(f.mails, sent{from, to, string(msg)})
	if len(f.outs) == 0 {
		return mail.Accepted, nil
	}
	o := f.outs[0]
	f.outs = f.outs[1:]
	return o, nil
}

// fakeDNS: every domain has an MX, except those in none (no such name)
// and slow (time-out).
type fakeDNS struct{ none, slow, hang map[string]bool }

func (d fakeDNS) LookupMX(ctx context.Context, name string) ([]*net.MX, error) {
	switch {
	case d.hang[name]: // answers only when the caller gives up
		<-ctx.Done()
		return nil, &net.DNSError{Err: "timeout", Name: name, IsTimeout: true}
	case d.slow[name]:
		return nil, &net.DNSError{Err: "timeout", Name: name, IsTimeout: true}
	case d.none[name]:
		return nil, &net.DNSError{Err: "no such host", Name: name, IsNotFound: true}
	}
	return []*net.MX{{Host: "mx." + name, Pref: 10}}, nil
}

func (d fakeDNS) LookupHost(_ context.Context, name string) ([]string, error) {
	return nil, &net.DNSError{Err: "no such host", Name: name, IsNotFound: true}
}

func (g *rig) outbox(t *testing.T, relay *fakeRelay, dns fakeDNS) *Outbox {
	t.Helper()
	nm, err := keys.NewNoMail(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	return &Outbox{T: g.m.T, Notice: "anna@example.org", ReplyTo: "booking@example.org", BaseURL: "https://book.example.org",
		IDDomain: "mail.example.org", NoMail: nm, Store: g.m.Store, Relay: relay, DNS: dns, Now: func() time.Time { return g.now },
		Budget: roomyBudget(g.m.T.Name)}
}

// roomyBudget is a budget no test reaches unless it means to.
func roomyBudget(tenant string) *Budget {
	b := NewBudget(1000, 1000)
	b.Add(tenant, 1000, 1000, Summary{})
	return b
}

func (g *rig) send(t *testing.T, o *Outbox) SendReport {
	t.Helper()
	rep, err := o.Send(context.Background(), g.now.Add(time.Minute))
	if err != nil {
		t.Fatalf("send: %v", err)
	}
	return rep
}

// newReq makes a new request (confirm mail due) for email.
func (g *rig) newReq(t *testing.T, email string) *req {
	t.Helper()
	g.turn(t, g.book(fmt.Sprintf("00000000-0000-4000-8000-%012d", g.n+1), email, slotA))
	return g.byEmail(t, email)
}

var confirmLinkRe = regexp.MustCompile(`https://book\.example\.org/anna-k7q2x9/confirm#t=([0-9a-f-]{36}\.[A-Za-z0-9_-]{43})&`)

// pageSlotRe is the page's own slot pattern (slotRe in web/_/app.js), so
// the mails and the page cannot drift apart.
func pageSlotRe(t *testing.T) *regexp.Regexp {
	t.Helper()
	b, err := os.ReadFile("../../web/_/app.js")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`const slotRe = /(.+)/;`).FindSubmatch(b)
	if m == nil {
		t.Fatal("no slotRe in app.js")
	}
	return regexp.MustCompile(strings.ReplaceAll(string(m[1]), `\/`, "/"))
}

var mailLinkRe = regexp.MustCompile(`/(confirm|cancel|reschedule|nomail)#(\S+)`)

// wantLinks checks a mail's links (design 3.2): n token links of a
// booking, each "#t=<token>&s=<slot>" with this slot in the page's
// format; a nomail link has no slot.
func wantLinks(t *testing.T, msg, slot string, n int) {
	t.Helper()
	re, got := pageSlotRe(t), 0
	for _, m := range mailLinkRe.FindAllStringSubmatch(msg, -1) {
		p, err := url.ParseQuery(m[2])
		if err != nil || len(p["t"]) != 1 {
			t.Errorf("link %q: %v", m[0], err)
			continue
		}
		if m[1] == "nomail" {
			if len(p) != 1 {
				t.Errorf("nomail link with more than a token: %q", m[0])
			}
			continue
		}
		got++
		if len(p) != 2 || len(p["s"]) != 1 || p.Get("s") != slot || !re.MatchString(p.Get("s")) {
			t.Errorf("link %q: want &s=%s in the page's format", m[0], slot)
		}
	}
	if got != n {
		t.Errorf("%d booking links, want %d:\n%s", got, n, msg)
	}
}

// The confirm mail: sent after an attempt record, the link verifies, no
// guest text in it, the request moves to confirm_sent and the link's
// lifetime starts at the send.
func TestSendConfirm(t *testing.T) {
	g := newRig(t)
	r := g.newReq(t, "guest@example.net")
	relay := &fakeRelay{}
	relay.check = func() {
		x := g.byEmail(t, "guest@example.net")
		if a := x.d.Attempts[MailConfirm]; a == nil || !a.InFlight {
			t.Errorf("no attempt record before the send: %+v", x.d.Attempts)
		}
	}
	g.now = t0.Add(time.Minute)
	if rep := g.send(t, g.outbox(t, relay, fakeDNS{})); rep.Sent != 1 {
		t.Fatalf("report %+v", rep)
	}
	if len(relay.mails) != 1 || relay.mails[0].to != "guest@example.net" || relay.mails[0].from != "booking@example.org" {
		t.Fatalf("mails %+v", relay.mails)
	}
	msg := decoded(t, relay.mails[0].msg)
	wantLinks(t, msg, slotA, 1)
	m := confirmLinkRe.FindStringSubmatch(msg)
	if m == nil {
		t.Fatalf("no confirm link:\n%s", msg)
	}
	tk, _ := g.m.T.Masters.TenantKey(2, g.m.T.Name)
	if id, ok := keys.Verify(tk, m[1], keys.Confirm, 0); !ok || id != r.ID {
		t.Error("confirm link does not verify")
	}
	if strings.Contains(msg, "Guest") || !strings.Contains(msg, "nomail#t=") {
		t.Error("guest text in the confirm mail, or no never-mail link")
	}
	r = g.byEmail(t, "guest@example.net")
	if r.State != ConfirmSent || r.d.Mails[MailConfirm] != "sent" || r.d.ConfirmSentMS != g.now.UnixMilli() || r.d.Attempts[MailConfirm] != nil {
		t.Errorf("after the send: %s %+v", r.State, r.d)
	}
	if rep := g.send(t, g.outbox(t, relay, fakeDNS{})); rep.Sent != 0 || len(relay.mails) != 1 {
		t.Error("a sent mail went out again")
	}
}

// A lost answer: counted, backed off (1, then 2 minutes), sent again: the
// mail goes out twice (at-least-once).
func TestSendUnknown(t *testing.T) {
	g := newRig(t)
	g.newReq(t, "guest@example.net")
	relay := &fakeRelay{outs: []mail.Outcome{mail.Unknown, mail.Unknown}}
	o := g.outbox(t, relay, fakeDNS{})
	if rep := g.send(t, o); rep.Unknown != 1 {
		t.Fatalf("report %+v", rep)
	}
	r := g.byEmail(t, "guest@example.net")
	if a := r.d.Attempts[MailConfirm]; a.Unknown != 1 || a.InFlight || a.NextMS != t0.Add(time.Minute).UnixMilli() || r.d.Mails[MailConfirm] != "due" {
		t.Fatalf("after an unknown outcome: %+v %v", a, r.d.Mails)
	}
	g.now = t0.Add(59 * time.Second)
	g.send(t, o)
	if len(relay.mails) != 1 {
		t.Fatal("sent again inside the back-off")
	}
	g.now = t0.Add(time.Minute)
	g.send(t, o)
	r = g.byEmail(t, "guest@example.net")
	if a := r.d.Attempts[MailConfirm]; len(relay.mails) != 2 || a.Unknown != 2 || a.NextMS != g.now.Add(2*time.Minute).UnixMilli() {
		t.Fatalf("second try: %d mails, %+v", len(relay.mails), a)
	}
	g.now = g.now.Add(2 * time.Minute)
	g.send(t, o)
	if r = g.byEmail(t, "guest@example.net"); len(relay.mails) != 3 || r.State != ConfirmSent {
		t.Errorf("third try: %d mails, %s", len(relay.mails), r.State)
	}
}

// A crash after the attempt record: the next run counts the send as
// unknown and backs off before sending again.
func TestSendCrashInFlight(t *testing.T) {
	g := newRig(t)
	r := g.newReq(t, "guest@example.net")
	r.d.Attempts = map[string]*Attempt{MailConfirm: {InFlight: true}}
	if err := g.m.save(r); err != nil {
		t.Fatal(err)
	}
	relay := &fakeRelay{}
	g.send(t, g.outbox(t, relay, fakeDNS{}))
	r = g.byEmail(t, "guest@example.net")
	if a := r.d.Attempts[MailConfirm]; len(relay.mails) != 0 || a.InFlight || a.Unknown != 1 || a.NextMS != t0.Add(time.Minute).UnixMilli() {
		t.Errorf("after a crash in flight: %d mails, %+v", len(relay.mails), a)
	}
}

// A 5xx to the mail ends it and alerts; for a confirm mail the request
// ends. Other mails are not touched.
func TestSendRefused(t *testing.T) {
	g := newRig(t)
	g.newReq(t, "guest@example.net")
	rep := g.send(t, g.outbox(t, &fakeRelay{outs: []mail.Outcome{mail.Failed}}, fakeDNS{}))
	r := g.byEmail(t, "guest@example.net")
	if rep.Ended != 1 || len(rep.Alerts) != 1 || rep.Alerts[0] != "smtp_refused" || r.State != Expired || r.d.Mails[MailConfirm] != "ended" {
		t.Errorf("after a 5xx: %+v %s %v", rep, r.State, r.d.Mails)
	}
}

// A refusal of the session (4xx, no connection): not counted, still due,
// and the send phase stops.
func TestSendRetry(t *testing.T) {
	g := newRig(t)
	g.newReq(t, "a@example.net")
	g.newReq(t, "b@example.net")
	relay := &fakeRelay{outs: []mail.Outcome{mail.Retry}}
	_, err := g.outbox(t, relay, fakeDNS{}).Send(context.Background(), g.now.Add(time.Minute))
	if err != ErrRelay || len(relay.mails) != 1 {
		t.Fatalf("err %v, %d mails", err, len(relay.mails))
	}
	for _, e := range []string{"a@example.net", "b@example.net"} {
		r := g.byEmail(t, e)
		if a := r.d.Attempts[MailConfirm]; r.d.Mails[MailConfirm] != "due" || (a != nil && (a.Unknown != 0 || a.InFlight || a.NextMS != 0)) {
			t.Errorf("%s after a retry: %+v %v", e, a, r.d.Mails)
		}
	}
}

// A follow-up mail whose session was refused (4xx) stays due and goes out
// in the next send phase, once (design 6, "Mail": follow-up mail retried).
func TestSendBookedRetry(t *testing.T) {
	g := newRig(t)
	r := g.request(t, "guest@example.net", slotA)
	g.turn(t, g.confirmEntry(t, r))
	relay := &fakeRelay{outs: []mail.Outcome{mail.Retry}}
	if _, err := g.outbox(t, relay, fakeDNS{}).Send(context.Background(), g.now.Add(time.Minute)); err != ErrRelay || len(relay.mails) != 1 {
		t.Fatalf("err %v, %d mails", err, len(relay.mails))
	}
	if r = g.byEmail(t, "guest@example.net"); r.d.Mails[MailBooked] != "due" || r.d.Mails[MailNotice] != "due" {
		t.Fatalf("after the refusal: %v", r.d.Mails)
	}
	relay = &fakeRelay{}
	g.send(t, g.outbox(t, relay, fakeDNS{}))
	if r = g.byEmail(t, "guest@example.net"); len(relay.mails) != 2 || r.d.Mails[MailBooked] != "sent" || r.d.Mails[MailNotice] != "sent" {
		t.Errorf("next phase: %d mails, %v", len(relay.mails), r.d.Mails)
	}
}

// A confirm mail still unsent 10 minutes after intake ends its request; a
// replaced request's confirm mail never goes out.
func TestConfirmMailLate(t *testing.T) {
	g := newRig(t)
	g.newReq(t, "late@example.net")
	g.newReq(t, "guest+x@example.net")
	g.newReq(t, "guest@example.net") // replaces guest+x
	g.now = t0.Add(10 * time.Minute)
	relay := &fakeRelay{}
	o := g.outbox(t, relay, fakeDNS{})
	g.send(t, o)
	if len(relay.mails) != 2 { // late and guest: the replaced one is not sent
		t.Fatalf("%d mails, want 2", len(relay.mails))
	}
	for _, r := range g.all(t) {
		if r.d.Replaced && (r.State != Expired || r.d.Mails[MailConfirm] != "ended") {
			t.Errorf("replaced: %s %v", r.State, r.d.Mails)
		}
	}
	g2 := newRig(t)
	g2.newReq(t, "late@example.net")
	g2.now = t0.Add(10*time.Minute + time.Millisecond)
	relay = &fakeRelay{}
	rep := g2.send(t, g2.outbox(t, relay, fakeDNS{}))
	r := g2.byEmail(t, "late@example.net")
	if len(relay.mails) != 0 || rep.Ended != 1 || r.State != Expired || r.d.Mails[MailConfirm] != "ended" {
		t.Errorf("late confirm mail: %d mails, %+v, %s %v", len(relay.mails), rep, r.State, r.d.Mails)
	}
}

// The domain check: no such name ends the request; a time-out waits, at
// most 3 times.
func TestSendDomain(t *testing.T) {
	g := newRig(t)
	g.newReq(t, "a@gone.example")
	g.newReq(t, "b@slow.example")
	relay := &fakeRelay{}
	o := g.outbox(t, relay, fakeDNS{none: map[string]bool{"gone.example": true}, slow: map[string]bool{"slow.example": true}})
	for i := 1; i <= 3; i++ {
		g.send(t, o)
		if b := g.byEmail(t, "b@slow.example"); b.d.DNSTries != min(i, 3) || (i < 3) != (b.State == New) {
			t.Fatalf("try %d: %d tries, %s", i, b.d.DNSTries, b.State)
		}
	}
	a := g.byEmail(t, "a@gone.example")
	b := g.byEmail(t, "b@slow.example")
	if len(relay.mails) != 0 || a.State != Expired || b.State != Expired || b.d.Mails[MailConfirm] != "ended" {
		t.Errorf("%d mails, %s, %s", len(relay.mails), a.State, b.State)
	}
}

// After booking: the guest's mail and the tenant's notice carry the event
// (METHOD:REQUEST) and their own links; follow-up mails go before confirm
// mails; the share stops new mails.
func TestSendBooked(t *testing.T) {
	g := newRig(t)
	r := g.request(t, "guest@example.net", slotA)
	g.turn(t, g.confirmEntry(t, r))
	g.newReq(t, "other@example.net") // a confirm mail, older than none of the follow-ups' requests
	relay := &fakeRelay{}
	o := g.outbox(t, relay, fakeDNS{})
	if _, err := o.Send(context.Background(), g.now); err != nil || len(relay.mails) != 0 {
		t.Fatalf("past the share: %v, %d mails", err, len(relay.mails))
	}
	g.send(t, o)
	if len(relay.mails) != 3 || relay.mails[2].to != "other@example.net" {
		t.Fatalf("mails: %+v", relay.mails)
	}
	byTo := map[string]string{}
	for _, m := range relay.mails {
		byTo[m.to] = decoded(t, m.msg)
	}
	guest, notice := byTo["guest@example.net"], byTo["anna@example.org"]
	for _, want := range []string{"METHOD:REQUEST", "UID:" + r.ID, "/anna-k7q2x9/cancel#t=", "/anna-k7q2x9/reschedule#t=", "Reply-To: <booking@example.org>", "RSVP=FALSE"} {
		if !strings.Contains(guest, want) {
			t.Errorf("guest mail lacks %q", want)
		}
	}
	wantLinks(t, guest, slotA, 2)
	wantLinks(t, notice, slotA, 2)
	if !strings.Contains(notice, "METHOD:REQUEST") || strings.Contains(notice, "Reply-To:") {
		t.Error("notice: no event, or a Reply-To")
	}
	tk, _ := g.m.T.Masters.TenantKey(2, g.m.T.Name)
	hc, _ := keys.Token(tk, r.ID, keys.HostCancel, 0)
	gc, _ := keys.Token(tk, r.ID, keys.Cancel, 0)
	if !strings.Contains(notice, hc) || strings.Contains(notice, gc) || !strings.Contains(guest, gc) || strings.Contains(guest, hc) {
		t.Error("host and guest links mixed up")
	}
	r = g.byEmail(t, "guest@example.net")
	if r.d.Mails[MailBooked] != "sent" || r.d.Mails[MailNotice] != "sent" || r.State != Booked {
		t.Errorf("after the send: %s %v", r.State, r.d.Mails)
	}
}

// Every mail kind is built; a mail that cannot be built ends with an
// alert and the others still go.
func TestSendKinds(t *testing.T) {
	g := newRig(t)
	kinds := []string{MailTaken, MailFailed, MailExpiredLink, MailReplaced}
	for i, k := range kinds {
		r := g.newReq(t, string(rune('a'+i))+"@example.net")
		r.State, r.d.Mails = Expired, map[string]string{k: "due"}
		if err := g.m.save(r); err != nil {
			t.Fatal(err)
		}
	}
	bad := g.newReq(t, "bad@example.net")
	bad.Epoch, bad.State, bad.d.Mails = 9, Expired, map[string]string{MailTaken: "due"} // a retired epoch: no key
	if err := g.m.save(bad); err != nil {
		t.Fatal(err)
	}
	relay := &fakeRelay{}
	rep := g.send(t, g.outbox(t, relay, fakeDNS{}))
	if len(relay.mails) != 4 || rep.Ended != 1 || len(rep.Alerts) != 1 || rep.Alerts[0] != "mail_build" {
		t.Fatalf("%d mails, %+v", len(relay.mails), rep)
	}
	if b := g.byEmail(t, "bad@example.net"); b.d.Mails[MailTaken] != "ended" {
		t.Errorf("unbuildable mail: %v", b.d.Mails)
	}
}

// Known: open requests, booked and cancelling ones before their start, and
// those expired within the last day, newest first, capped; taken, failed,
// cancelled and past bookings are not.
func TestKnown(t *testing.T) {
	g := newRig(t)
	open := g.newReq(t, "a@example.net")
	g.now = t0.Add(time.Minute)
	newer := g.newReq(t, "b@example.net")
	for _, s := range []string{Taken, Failed, Expired, Cancelled} {
		r := g.newReq(t, s+"@example.net")
		r.State = s
		if s == Expired {
			r.IntakeMS = t0.Add(-25 * time.Hour).UnixMilli()
		}
		if err := g.m.save(r); err != nil {
			t.Fatal(err)
		}
	}
	recent := g.newReq(t, "recent@example.net")
	recent.State, recent.IntakeMS = Expired, t0.Add(-24*time.Hour).UnixMilli()
	if err := g.m.save(recent); err != nil {
		t.Fatal(err)
	}
	ids, err := Known(g.m.Store, t0, 30*time.Minute, 10)
	if err != nil || strings.Join(ids, ",") != newer.ID+","+open.ID+","+recent.ID {
		t.Errorf("known %v %v, want %s,%s,%s", ids, err, newer.ID, open.ID, recent.ID)
	}
	if ids, _ := Known(g.m.Store, t0, 30*time.Minute, 1); len(ids) != 1 || ids[0] != newer.ID {
		t.Errorf("capped: %v", ids)
	}
	if ids, _ := Known(g.m.Store, t0.Add(30*time.Minute+10*time.Minute+time.Millisecond), 30*time.Minute, 10); len(ids) != 2 {
		t.Errorf("recent expired one still known later: %v", ids)
	}
	// Booked and cancelling: known until the start (slotA is 2027-01-05T09:00Z).
	var bk []string
	for _, s := range []string{Booked, Cancelling} {
		r := g.newReq(t, "bk-"+s+"@example.net")
		r.State, r.IntakeMS = s, t0.Add(time.Hour).UnixMilli()+int64(len(bk))
		if err := g.m.save(r); err != nil {
			t.Fatal(err)
		}
		bk = append([]string{r.ID}, bk...)
	}
	start := time.Date(2027, 1, 5, 9, 0, 0, 0, time.UTC)
	if ids, _ := Known(g.m.Store, start.Add(-time.Millisecond), 30*time.Minute, 2); strings.Join(ids, ",") != strings.Join(bk, ",") {
		t.Errorf("booked and cancelling before the start: %v, want %v", ids, bk)
	}
	for _, id := range must(Known(g.m.Store, start, 30*time.Minute, 10)) {
		if id == bk[0] || id == bk[1] {
			t.Errorf("booked or cancelling still known at the start: %v", id)
		}
	}
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

// A text that cannot be written (here: a link that is not https) ends that
// mail: nothing half-built goes out.
func TestSendBadLink(t *testing.T) {
	g := newRig(t)
	g.newReq(t, "guest@example.net")
	relay := &fakeRelay{}
	o := g.outbox(t, relay, fakeDNS{})
	o.BaseURL = "http://book.example.org"
	rep := g.send(t, o)
	if len(relay.mails) != 0 || rep.Ended != 1 || len(rep.Alerts) != 1 || rep.Alerts[0] != "mail_build" {
		t.Errorf("%d mails, %+v", len(relay.mails), rep)
	}
}

// A 4xx for one mail puts off that mail only: the next mail still goes,
// nothing is counted, the phase goes on.
func TestSendDeferred(t *testing.T) {
	g := newRig(t)
	g.newReq(t, "a@example.net")
	g.newReq(t, "b@example.net")
	relay := &fakeRelay{outs: []mail.Outcome{mail.Deferred}}
	rep, err := g.outbox(t, relay, fakeDNS{}).Send(context.Background(), g.now.Add(time.Minute))
	if err != nil || len(relay.mails) != 2 || rep.Sent != 1 {
		t.Fatalf("err %v, %d mails, %+v", err, len(relay.mails), rep)
	}
	deferred := g.byEmail(t, relay.mails[0].to)
	if a := deferred.d.Attempts[MailConfirm]; deferred.d.Mails[MailConfirm] != "due" || deferred.State != New || a.Unknown != 0 || a.InFlight || a.NextMS != 0 {
		t.Errorf("deferred mail: %+v %v", a, deferred.d.Mails)
	}
}

// The domain check ends with the tenant's share; a lookup cut by the share
// spends no try, so a guest's request is not ended by slow lookups of
// others.
func TestSendDomainShare(t *testing.T) {
	g := newRig(t)
	g.newReq(t, "a@hang.example")
	relay := &fakeRelay{}
	o := g.outbox(t, relay, fakeDNS{hang: map[string]bool{"hang.example": true}})
	start := time.Now()
	for i := 0; i < 4; i++ {
		if _, err := o.Send(context.Background(), time.Now().Add(50*time.Millisecond)); err != nil {
			t.Fatal(err)
		}
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("the check ran %v, past the shares", d)
	}
	if r := g.byEmail(t, "a@hang.example"); r.d.DNSTries != 0 || r.State != New || len(relay.mails) != 0 {
		t.Errorf("after cut checks: %d tries, %s, %d mails", r.d.DNSTries, r.State, len(relay.mails))
	}
}

// A panic while one mail is built ends that mail only and is counted
// (design 3.16: it counts against the tenant); a mail that cannot be built
// for another reason is no panic.
func TestSendBuildPanic(t *testing.T) {
	g := newRig(t)
	r := g.newReq(t, "a@example.net")
	r.State, r.d.Mails = Expired, map[string]string{MailTaken: "due"}
	if err := g.m.save(r); err != nil {
		t.Fatal(err)
	}
	relay := &fakeRelay{}
	o := g.outbox(t, relay, fakeDNS{})
	o.T.Params.Loc = nil // the slot's time cannot be written: a panic
	rep := g.send(t, o)
	if len(relay.mails) != 0 || rep.Ended != 1 || rep.Panics != 1 || len(rep.Alerts) != 1 || rep.Alerts[0] != "mail_build" {
		t.Fatalf("%d mails, %+v", len(relay.mails), rep)
	}
	bad := g.newReq(t, "bad@example.net")
	bad.Epoch, bad.State, bad.d.Mails = 9, Expired, map[string]string{MailTaken: "due"} // a retired epoch: no key
	if err := g.m.save(bad); err != nil {
		t.Fatal(err)
	}
	if rep := g.send(t, g.outbox(t, relay, fakeDNS{})); rep.Ended != 1 || rep.Panics != 0 {
		t.Errorf("not a panic: %+v", rep)
	}
}

// stubWatch is a booking.Watch that blocks after n sends.
type stubWatch struct {
	n    int
	outs []mail.Outcome
}

func (w *stubWatch) Blocked(time.Time) bool { return len(w.outs) >= w.n }
func (w *stubWatch) Record(out mail.Outcome, _ error, _ time.Time) {
	w.outs = append(w.outs, out)
}

// Every send goes to the watch, and no mail starts once it blocks: the
// rest waits in its state.
func TestSendWatch(t *testing.T) {
	g := newRig(t)
	for _, e := range []string{"a@example.net", "b@example.net", "c@example.net"} {
		r := g.newReq(t, e)
		r.State, r.d.Mails = Expired, map[string]string{MailTaken: "due"}
		if err := g.m.save(r); err != nil {
			t.Fatal(err)
		}
	}
	relay := &fakeRelay{outs: []mail.Outcome{mail.Deferred}}
	o := g.outbox(t, relay, fakeDNS{})
	w := &stubWatch{n: 2}
	o.Watch = w
	g.send(t, o)
	if len(relay.mails) != 2 || len(w.outs) != 2 || w.outs[0] != mail.Deferred || w.outs[1] != mail.Accepted {
		t.Errorf("%d mails, watch saw %v", len(relay.mails), w.outs)
	}
	due := 0
	for _, e := range []string{"a@example.net", "b@example.net", "c@example.net"} {
		if g.byEmail(t, e).d.Mails[MailTaken] == "due" {
			due++
		}
	}
	if due != 2 { // the deferred one and the blocked one
		t.Errorf("%d mails still due, want 2", due)
	}
}

// A mail's back-off that ends more than 30 minutes from now (the clock was
// set back) ends now; one inside 30 minutes holds.
func TestSendBackoffClockBack(t *testing.T) {
	g := newRig(t)
	r := g.newReq(t, "a@example.net")
	r.State, r.d.Mails = Expired, map[string]string{MailTaken: "due"}
	r.d.Attempts = map[string]*Attempt{MailTaken: {Unknown: 6, NextMS: g.now.Add(mail.MaxBackoff).UnixMilli()}}
	if err := g.m.save(r); err != nil {
		t.Fatal(err)
	}
	relay := &fakeRelay{}
	if g.send(t, g.outbox(t, relay, fakeDNS{})); len(relay.mails) != 0 {
		t.Fatal("sent inside its back-off")
	}
	r = g.byEmail(t, "a@example.net")
	r.d.Attempts[MailTaken].NextMS = g.now.Add(72 * time.Hour).UnixMilli()
	if err := g.m.save(r); err != nil {
		t.Fatal(err)
	}
	if g.send(t, g.outbox(t, relay, fakeDNS{})); len(relay.mails) != 1 {
		t.Error("held by a back-off 3 days ahead")
	}
}
