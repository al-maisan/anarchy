// SPDX-License-Identifier: AGPL-3.0-or-later

package web

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net"
	"net/http/httptest"
	netmail "net/mail"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/al-maisan/anarchy/internal/api"
	"github.com/al-maisan/anarchy/internal/booking"
	"github.com/al-maisan/anarchy/internal/buildinfo"
	"github.com/al-maisan/anarchy/internal/caldav"
	"github.com/al-maisan/anarchy/internal/config"
	"github.com/al-maisan/anarchy/internal/coreapp"
	"github.com/al-maisan/anarchy/internal/keys"
	"github.com/al-maisan/anarchy/internal/mail"
	"github.com/al-maisan/anarchy/internal/slots"
	"github.com/al-maisan/anarchy/internal/syncapi"
)

// The move end to end (design 3.19): the pages in Chrome, the real api and
// the real core, with a calendar and a relay in memory.

// calendar is the tenant's bookings collection with ETags; the busy
// calendar is empty.
type calendar struct {
	objs map[string]string
	tags map[string]string
	n    int
}

func (c *calendar) Query(_ context.Context, coll string, _, _ time.Time) ([]caldav.Event, error) {
	if coll != tenant+"/bookings" {
		return nil, nil
	}
	var out []caldav.Event
	for _, d := range c.objs {
		evs, err := caldav.ParseCalendar(d)
		if err != nil {
			return nil, err
		}
		out = append(out, evs...)
	}
	return out, nil
}

func (c *calendar) Get(_ context.Context, _, name string) (*caldav.Object, error) {
	if d, ok := c.objs[name]; ok {
		return &caldav.Object{Data: d, ETag: c.tags[name]}, nil
	}
	return nil, caldav.ErrNotFound
}

func (c *calendar) Put(_ context.Context, _, name, data, ifMatch string) (string, error) {
	_, ok := c.objs[name]
	switch {
	case ifMatch == "" && ok, ifMatch != "" && ok && ifMatch != c.tags[name]:
		return "", caldav.ErrPrecondition
	case ifMatch != "" && !ok:
		return "", caldav.ErrNotFound
	}
	c.n++
	c.objs[name], c.tags[name] = data, fmt.Sprintf(`"%d"`, c.n)
	return c.tags[name], nil
}

func (c *calendar) Delete(_ context.Context, _, name, ifMatch string) error {
	if _, ok := c.objs[name]; !ok {
		return caldav.ErrNotFound
	}
	if ifMatch != c.tags[name] {
		return caldav.ErrPrecondition
	}
	delete(c.objs, name)
	return nil
}

// prop is the value of an event property (lines unfolded).
func prop(ics, name string) string {
	for _, l := range strings.Split(strings.ReplaceAll(ics, "\r\n ", ""), "\r\n") {
		if v, ok := strings.CutPrefix(l, name+":"); ok {
			return v
		}
	}
	return ""
}

type sent struct{ to, subject, text string }

// relay keeps every mail: recipient, subject and the text part.
type relay struct{ mails []sent }

func (r *relay) Send(_ context.Context, _, to string, msg []byte) (mail.Outcome, error) {
	s := sent{to: to, subject: "unreadable"}
	if m, err := netmail.ReadMessage(bytes.NewReader(msg)); err == nil {
		s.subject, _ = new(mime.WordDecoder).DecodeHeader(m.Header.Get("Subject"))
		_, params, _ := mime.ParseMediaType(m.Header.Get("Content-Type"))
		if p, err := multipart.NewReader(m.Body, params["boundary"]).NextPart(); err == nil {
			b, _ := io.ReadAll(p) // quoted-printable, decoded by the reader
			s.text = string(b)
		}
	}
	r.mails = append(r.mails, s)
	return mail.Accepted, nil
}

type resolver struct{}

func (resolver) LookupMX(context.Context, string) ([]*net.MX, error) {
	return []*net.MX{{Host: "mx.example.net", Pref: 1}}, nil
}
func (resolver) LookupHost(context.Context, string) ([]string, error) {
	return []string{"192.0.2.1"}, nil
}

var linkMailRe = regexp.MustCompile(`https://book\.example\.org/` + tenant + `(/(?:confirm|reschedule)#t=[0-9a-f-]{36}\.[A-Za-z0-9_-]{43}&s=\S+)\r?\n`)

// links returns the confirm or reschedule links of a mail, as paths.
func links(m sent) []string {
	var out []string
	for _, l := range linkMailRe.FindAllStringSubmatch(m.text, -1) {
		out = append(out, l[1])
	}
	return out
}

// browserMove books, confirms and moves a booking through the pages: a
// guest move keeps the event's UID and video room, a double send and a
// repeat after success are dropped silently, garbage with a known ID gets
// 202 and no mail, a host move works with max moves = 0 while the guest's
// link is refused, and no link token reaches core's log.
func browserMove(t *testing.T, b *tab) {
	key := bytes.Repeat([]byte{9}, 32)
	store := syncapi.NewStore()
	sh, _ := syncapi.NewServer(key, store, buildinfo.Info{})
	ss := httptest.NewServer(sh)
	defer ss.Close()
	dir := t.TempDir()
	sc, err := syncapi.NewClient(strings.TrimPrefix(ss.URL, "http://"), key, syncapi.NewCounter(filepath.Join(dir, "sync-counter")))
	if err != nil {
		t.Fatal(err)
	}
	nm, _ := keys.NewNoMail(make([]byte, 32))
	// Four slots, tomorrow 10:00 to 12:00 UTC: far from the minimum notice
	// for the whole test, so a move back to a slot never fails on time.
	var days [7][][2]int
	days[time.Now().UTC().AddDate(0, 0, 1).Weekday()] = [][2]int{{600, 720}}
	set := config.Settings{Title: "Office hours", DisplayName: "Anna", TimeZone: "UTC", NoticeAddress: "anna@example.org",
		RateBook: 10, RateConfirm: 10, RateCancel: 5, RateReschedule: 5, RateNoMail: 5,
		BookingSharePercent: 50, BookingsPerDay: 10, BookingsPerWeek: 30, ConfirmMailsDay: 4, MailsDay: 12}
	cal := &calendar{objs: map[string]string{}, tags: map[string]string{}}
	ten := &coreapp.Tenant{Name: tenant, Settings: set, Cal: cal, Book: booking.Tenant{
		Name: tenant, Title: set.Title, DisplayName: set.DisplayName, Sender: "booking@example.org",
		Busy: tenant + "/calendar", Bookings: tenant + "/bookings",
		Params:          slots.Params{Loc: time.UTC, Days: days, Slot: 30 * time.Minute, MinNotice: time.Hour, Horizon: 2 * 24 * time.Hour},
		ConfirmLifetime: 30 * time.Minute, VideoTemplate: "https://video.example.org/{room}", MaxMoves: 2,
		Masters: keys.Masters{1: make([]byte, 32)}, Epoch: 1,
		Caps: booking.Caps{ConfirmsPerAddressDay: 3, FutureBookingsPerAddress: 2, SharePercent: 50, PerDay: 10, PerWeek: 30}}}
	out := &relay{}
	var coreLog bytes.Buffer
	app := &coreapp.App{StateDir: dir, BaseURL: "https://book.example.org", Host: "book.example.org", IDDomain: "mail.example.org",
		Refresh: 5 * time.Minute, Quota: 150, SMTPDownAfter: 3, Retain: booking.Retention{Requests: 30 * 24 * time.Hour, Unconfirmed: 2 * 24 * time.Hour},
		Tenants: []*coreapp.Tenant{ten}, Sync: sc, Relay: out, DNS: resolver{}, NoMail: nm,
		Now: time.Now, NewID: keys.NewRequestID, Log: &coreLog, Limits: coreapp.Limits{ConfirmDay: 100, TotalDay: 280, AddressDay: 6}}
	// run runs core once and returns the entries it pulled and the mails
	// it sent.
	run := func() (int, []sent) {
		t.Helper()
		n := len(out.mails)
		rep, err := app.Run(context.Background())
		if err != nil || rep.PullErr != nil || rep.TurnErrs != 0 || rep.PushErr != nil || rep.SendErr != nil {
			t.Fatalf("core run: %+v %v", rep, err)
		}
		mails := out.mails[n:]
		sort.SliceStable(mails, func(i, j int) bool { return mails[i].to > mails[j].to }) // the guest first
		return rep.Pull.Added, mails
	}
	a, err := api.NewServer(store, nil)
	if err != nil {
		t.Fatal(err)
	}
	s := &site{}
	web := httptest.NewServer(s.handler(a, caddyHeaders(t)))
	defer web.Close()
	run()

	// send picks the first free slot on the open page, solves the proof
	// of work and sends; it returns the slot sent.
	send := func(done string) string {
		t.Helper()
		b.wait(`document.querySelectorAll(".slot").length > 0`)
		n := len(s.log())
		b.eval(`document.querySelectorAll(".slot")[0].click()`)
		b.wait(`document.getElementById("dialog").open`)
		b.eval(`document.getElementById("altcha").verify()`)
		b.wait(`document.getElementById("altcha").getState() === "verified"`)
		b.eval(`document.getElementById("send").click(); document.getElementById("send").click()`) // a double click
		b.wait(`document.getElementById("status").textContent.startsWith("` + done + `")`)
		var posts []string
		for _, l := range s.log()[n:] {
			if strings.HasPrefix(l, "POST ") {
				posts = append(posts, l)
			}
		}
		m := regexp.MustCompile(`"slot":"([^"]+)"`).FindStringSubmatch(strings.Join(posts, " "))
		if len(posts) != 1 || m == nil {
			t.Fatalf("a double click sent %d POSTs: %q", len(posts), posts)
		}
		return m[1]
	}
	moveTo := func(path string) string {
		t.Helper()
		b.open(web.URL + "/" + tenant + path)
		return send("Thank you")
	}
	request := func(id string) booking.Data {
		t.Helper()
		var st struct {
			State string       `json:"state"`
			Data  booking.Data `json:"data"`
		}
		r, err := os.ReadFile(filepath.Join(dir, "tenants", tenant, "requests", id+".json"))
		if err == nil {
			err = json.Unmarshal(r, &st)
		}
		if err != nil || st.State != booking.Booked {
			t.Fatalf("request %s: %s %v", id, st.State, err)
		}
		return st.Data
	}

	// Book and confirm through the pages and the mails.
	b.open(web.URL + "/" + tenant + "/")
	b.wait(`document.querySelectorAll(".slot").length > 0`)
	b.eval(`document.getElementById("name").value = "Test Guest"; document.getElementById("email").value = "guest@example.org"`)
	booked := send("Check your inbox")
	_, mails := run()
	if len(mails) != 1 || mails[0].to != "guest@example.org" || len(links(mails[0])) != 1 {
		t.Fatalf("confirm mail: %+v", mails)
	}
	if l := links(mails[0])[0]; !strings.HasSuffix(l, "&s="+booked) {
		t.Fatalf("confirm link %q: no &s=%s", l, booked)
	}
	b.open(web.URL + "/" + tenant + links(mails[0])[0])
	b.wait(`!document.getElementById("form").hidden`)
	// The page shows the link's slot only if it is in the page's own format.
	if got := b.eval(`document.getElementById("slot").textContent`); !strings.Contains(got, "Booking: ") || !strings.Contains(got, "(30 min, UTC)") {
		t.Fatalf("confirm page: slot %q", got)
	}
	b.eval(`document.getElementById("altcha").verify()`)
	b.wait(`document.getElementById("altcha").getState() === "verified"`)
	b.eval(`document.getElementById("send").click()`)
	b.wait(`document.getElementById("status").textContent.startsWith("Thank you")`)
	_, mails = run()
	if len(mails) != 2 || !strings.HasPrefix(mails[0].subject, "Booked: ") || !strings.HasPrefix(mails[1].subject, "New booking: ") {
		t.Fatalf("booked mails: %+v", mails)
	}
	guest, host := links(mails[0]), links(mails[1])
	if len(guest) != 1 || len(host) != 1 || !strings.HasPrefix(guest[0], "/reschedule#t=") || !strings.HasPrefix(host[0], "/reschedule#t=") ||
		!strings.HasSuffix(guest[0], "&s="+booked) || !strings.HasSuffix(host[0], "&s="+booked) {
		t.Fatalf("booked mails: links %q %q", guest, host)
	}
	id := guest[0][len("/reschedule#t="):][:36]
	tokens := []string{guest[0], host[0]}
	ev := cal.objs[id+".ics"]
	uid, room := prop(ev, "UID"), prop(ev, "X-ANARCHY-VIDEO-URL")
	if uid != id || !regexp.MustCompile(`^https://video\.example\.org/[a-z2-7]{26}$`).MatchString(room) || prop(ev, "LOCATION") != room {
		t.Fatalf("booked event: UID %q, room %q", uid, room)
	}
	if d := request(id); d.Slot != booked || d.VideoURL != room {
		t.Fatalf("booked: %+v", d)
	}
	// wantEvent checks the one event: same UID and video room, at slot.
	wantEvent := func(slot string, seq int) {
		t.Helper()
		ev := cal.objs[id+".ics"]
		d := request(id)
		at := strings.NewReplacer("-", "", ":", "", "Z/30", "00Z").Replace(slot)
		if len(cal.objs) != 1 || prop(ev, "UID") != uid || prop(ev, "X-ANARCHY-VIDEO-URL") != room || prop(ev, "LOCATION") != room ||
			prop(ev, "DTSTART") != at || prop(ev, "SEQUENCE") != fmt.Sprint(seq) || d.Slot != slot || d.VideoURL != room {
			t.Errorf("event after the move to %s: %d objects, %s %+v", slot, len(cal.objs), ev, d)
		}
	}

	// A guest move; a second send of the same link and slot after the
	// first one succeeded gets 202 and is dropped by the api's repeat
	// filter: core pulls one entry and sends one pair of mails.
	moved := moveTo(guest[0])
	if again := moveTo(guest[0]); again != moved || moved == booked {
		t.Fatalf("moves to %s and %s from %s", moved, again, booked)
	}
	n, mails := run()
	if n != 1 || len(mails) != 2 || mails[0].to != "guest@example.org" || !strings.HasPrefix(mails[0].subject, "Moved: ") ||
		!strings.Contains(mails[0].text, "You moved your booking") || mails[1].to != "anna@example.org" || !strings.HasPrefix(mails[1].subject, "Booking moved: ") {
		t.Fatalf("guest move: %d pulled, mails %+v", n, mails)
	}
	wantEvent(moved, 1)
	if d := request(id); d.Generation != 1 || d.RescheduleCount != 1 {
		t.Errorf("guest move: generation %d, count %d", d.Generation, d.RescheduleCount)
	}
	guest, host = links(mails[0]), links(mails[1])
	if len(guest) != 1 || len(host) != 1 {
		t.Fatalf("moved mails: links %q %q", guest, host)
	}
	tokens = append(tokens, guest[0], host[0])

	// Garbage with a known ID: 202, queued (the ID is known), no mail, no
	// change.
	before, _ := os.ReadFile(filepath.Join(dir, "tenants", tenant, "requests", id+".json"))
	garbage := "/reschedule#t=" + id + "." + strings.Repeat("A", 43)
	tokens = append(tokens, garbage)
	moveTo(garbage)
	if n, mails := run(); n != 1 || len(mails) != 0 {
		t.Errorf("garbage with a known ID: %d pulled, mails %+v", n, mails)
	}
	if after, _ := os.ReadFile(filepath.Join(dir, "tenants", tenant, "requests", id+".json")); !bytes.Equal(before, after) {
		t.Errorf("garbage with a known ID changed the request")
	}
	wantEvent(moved, 1)

	// Max moves = 0: the guest's newest link is refused ("moved as often
	// as allowed", to the guest); the host's link moves the booking and
	// does not count as a guest move.
	ten.Book.MaxMoves = 0
	moveTo(guest[0])
	if _, mails := run(); len(mails) != 1 || mails[0].to != "guest@example.org" || !strings.HasPrefix(mails[0].subject, "Not moved: ") {
		t.Errorf("guest move with max 0: mails %+v", mails)
	}
	wantEvent(moved, 1)
	hosted := moveTo(host[0])
	n, mails = run()
	if n != 1 || len(mails) != 2 || mails[0].to != "guest@example.org" || !strings.Contains(mails[0].text, "The host moved your booking") ||
		mails[1].to != "anna@example.org" || !strings.Contains(mails[1].text, "You moved a booking") || hosted == moved {
		t.Fatalf("host move with max 0: %d pulled, mails %+v", n, mails)
	}
	wantEvent(hosted, 2)
	if d := request(id); d.Generation != 2 || d.RescheduleCount != 1 {
		t.Errorf("host move: generation %d, count %d", d.Generation, d.RescheduleCount)
	}

	// No link token in core's log.
	for _, tok := range tokens {
		if mac := tok[len(tok)-43:]; strings.Contains(coreLog.String(), mac) {
			t.Errorf("core's log holds a token")
		}
	}
	if l := b.c.takeLogs(); len(l) > 0 {
		t.Errorf("browser console in the move flow:\n%s", strings.Join(l, "\n"))
	}
}
