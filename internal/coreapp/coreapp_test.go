// SPDX-License-Identifier: AGPL-3.0-or-later

package coreapp

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net"
	"net/http/httptest"
	netmail "net/mail"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/al-maisan/anarchy/internal/booking"
	"github.com/al-maisan/anarchy/internal/buildinfo"
	"github.com/al-maisan/anarchy/internal/caldav"
	"github.com/al-maisan/anarchy/internal/config"
	"github.com/al-maisan/anarchy/internal/core"
	"github.com/al-maisan/anarchy/internal/keys"
	"github.com/al-maisan/anarchy/internal/mail"
	"github.com/al-maisan/anarchy/internal/slotenc"
	"github.com/al-maisan/anarchy/internal/slots"
	"github.com/al-maisan/anarchy/internal/syncapi"
)

const anna = "anna-k7q2x9"

// fakeCal is one tenant's bookings collection; its busy calendar is empty.
type fakeCal struct {
	objs    map[string]string
	down    bool
	getDown bool  // GETs fail (not a 404)
	putErr  error // the answer of If-Match PUTs; GETs fail after it
	reads   int
	gets    int
	err     error // Query's answer, when set
	block   bool  // Query waits for the end of its context
	panics  bool
}

func (f *fakeCal) Query(ctx context.Context, c string, from, to time.Time) ([]caldav.Event, error) {
	f.reads++
	switch {
	case f.down:
		return nil, errors.New("down")
	case f.err != nil:
		return nil, f.err
	case f.block:
		<-ctx.Done()
		return nil, ctx.Err()
	case f.panics:
		panic("broken data")
	}
	if c != anna+"/bookings" {
		return nil, nil
	}
	var out []caldav.Event
	for _, d := range f.objs {
		evs, err := caldav.ParseCalendar(d)
		if err != nil {
			return nil, err
		}
		out = append(out, evs...)
	}
	return out, nil
}

func (f *fakeCal) Get(_ context.Context, _, name string) (*caldav.Object, error) {
	f.gets++
	if f.getDown {
		return nil, errors.New("down")
	}
	if d, ok := f.objs[name]; ok {
		return &caldav.Object{Data: d, ETag: `"1"`}, nil
	}
	return nil, caldav.ErrNotFound
}

func (f *fakeCal) Delete(_ context.Context, _, name, ifMatch string) error {
	if ifMatch == "" {
		return errors.New("delete without If-Match")
	}
	if _, ok := f.objs[name]; !ok {
		return caldav.ErrNotFound
	}
	delete(f.objs, name)
	return nil
}

func (f *fakeCal) Put(_ context.Context, _, name, data, ifMatch string) (string, error) {
	if _, ok := f.objs[name]; ok && ifMatch == "" {
		return "", caldav.ErrPrecondition
	}
	if ifMatch != "" && f.putErr != nil {
		f.getDown = true
		return "", f.putErr
	}
	f.objs[name] = data
	return `"2"`, nil
}

type relay struct {
	mails   []string
	to      []string
	check   func()
	ctxs    []context.Context
	unknown int // the first sends get an unknown outcome
	outs    []mail.Outcome
	errs    []error // with outs
}

func (r *relay) Send(ctx context.Context, _, to string, msg []byte) (mail.Outcome, error) {
	if r.check != nil {
		r.check()
	}
	r.mails, r.to, r.ctxs = append(r.mails, decoded(string(msg))), append(r.to, to), append(r.ctxs, ctx)
	if len(r.outs) > 0 {
		out := r.outs[0]
		r.outs = r.outs[1:]
		var err error
		if len(r.errs) > 0 {
			err, r.errs = r.errs[0], r.errs[1:]
		}
		return out, err
	}
	if r.unknown > 0 {
		r.unknown--
		return mail.Unknown, nil
	}
	return mail.Accepted, nil
}

type dns struct{}

func (dns) LookupMX(context.Context, string) ([]*net.MX, error) {
	return []*net.MX{{Host: "mx.example.net", Pref: 1}}, nil
}
func (dns) LookupHost(context.Context, string) ([]string, error) { return []string{"192.0.2.1"}, nil }

func decoded(msg string) string {
	m, err := netmail.ReadMessage(strings.NewReader(msg))
	if err != nil {
		return "unreadable"
	}
	_, params, _ := mime.ParseMediaType(m.Header.Get("Content-Type"))
	r := multipart.NewReader(m.Body, params["boundary"])
	out := ""
	for {
		p, err := r.NextPart()
		if err != nil {
			return out
		}
		b, _ := io.ReadAll(p)
		if p.Header.Get("Content-Transfer-Encoding") == "base64" {
			b, _ = base64.StdEncoding.DecodeString(strings.ReplaceAll(string(b), "\r\n", ""))
		}
		out += string(b)
	}
}

// rig is core with a real sync API (the api's store behind it), a fake
// CalDAV and a fake relay.
type rig struct {
	app   *App
	api   *syncapi.Store
	cal   *fakeCal
	relay *relay
	now   time.Time
}

var syncKey = bytes.Repeat([]byte{7}, 32)

func newRig(t *testing.T) *rig {
	t.Helper()
	g := &rig{api: syncapi.NewStore(), cal: &fakeCal{objs: map[string]string{}}, relay: &relay{},
		now: time.Now().UTC()}
	srv, err := syncapi.NewServer(syncKey, g.api, buildinfo.Info{Version: "v1", Commit: "abc"})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	dir := t.TempDir()
	sc, err := syncapi.NewClient(strings.TrimPrefix(ts.URL, "http://"), syncKey, syncapi.NewCounter(filepath.Join(dir, "sync-counter")))
	if err != nil {
		t.Fatal(err)
	}
	nm, _ := keys.NewNoMail(make([]byte, 32))
	var days [7][][2]int
	for i := range days {
		days[i] = [][2]int{{0, 24 * 60}}
	}
	set := config.Settings{Title: "Office hours", DisplayName: "Anna", TimeZone: "UTC", NoticeAddress: "anna@example.org",
		RateBook: 10, RateConfirm: 10, RateCancel: 5, RateReschedule: 5, RateNoMail: 5,
		BookingSharePercent: 50, BookingsPerDay: 10, BookingsPerWeek: 30, ConfirmMailsDay: 4, MailsDay: 12}
	ten := &Tenant{Name: anna, Settings: set, Cal: g.cal, Book: booking.Tenant{
		Name: anna, Title: set.Title, DisplayName: set.DisplayName, Sender: "booking@example.org",
		Busy: anna + "/calendar", Bookings: anna + "/bookings",
		Params:          slots.Params{Loc: time.UTC, Days: days, Slot: 30 * time.Minute, MinNotice: time.Hour, Horizon: 2 * 24 * time.Hour},
		ConfirmLifetime: 30 * time.Minute, Masters: keys.Masters{1: make([]byte, 32)}, Epoch: 1,
		Caps: booking.Caps{ConfirmsPerAddressDay: 3, FutureBookingsPerAddress: 2, SharePercent: 50, PerDay: 10, PerWeek: 30}}}
	broken := &Tenant{Name: "bob-a1b2c3", Err: errors.New("bad file")}
	g.app = &App{StateDir: dir, BaseURL: "https://book.example.org", Host: "book.example.org", IDDomain: "mail.example.org", Refresh: 5 * time.Minute,
		Quota: 150, SMTPDownAfter: 3, Retain: booking.Retention{Requests: 30 * 24 * time.Hour, Unconfirmed: 2 * 24 * time.Hour},
		Tenants: []*Tenant{ten, broken}, Sync: sc, Relay: g.relay, DNS: dns{}, NoMail: nm,
		Now: func() time.Time { return g.now }, NewID: keys.NewRequestID, Log: io.Discard,
		Boot:   core.Boot{ID: bootA, Up: time.Hour},
		Limits: Limits{ConfirmDay: 100, TotalDay: 280, AddressDay: 6}}
	return g
}

func (g *rig) run(t *testing.T) {
	t.Helper()
	rep, err := g.app.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(rep.PhasesOrder, ",") != "pull,turns,push,send" || rep.PullErr != nil || rep.TurnErrs != 0 || rep.PushErr != nil || rep.SendErr != nil {
		t.Fatalf("run: %+v", rep)
	}
}

func (g *rig) data(t *testing.T) (syncapi.TenantState, slotenc.Encoded, map[string]any) {
	t.Helper()
	st, pub, ok := g.api.Tenant(anna)
	if !ok || pub == nil {
		t.Fatal("no data in the api")
	}
	var d struct {
		Slots  slotenc.Encoded `json:"slots"`
		Config map[string]any  `json:"config"`
	}
	if err := json.Unmarshal(pub.Data, &d); err != nil {
		t.Fatal(err)
	}
	return st, d.Slots, d.Config
}

var confirmRe = regexp.MustCompile(`/` + anna + `/confirm#t=([0-9a-f-]{36}\.[A-Za-z0-9_-]{43})`)

// The whole flow through the real parts: slots and public config pushed,
// a booking pulled, its ID pushed before its confirm mail, the confirm
// pulled, the event written, the mails sent, the slot gone from the page.
func TestEndToEnd(t *testing.T) {
	g := newRig(t)
	g.run(t)
	st, enc, cfg := g.data(t)
	if st.GeneratedAt != g.now.UnixMilli() || len(st.Paused) != 0 {
		t.Errorf("summary state %+v", st)
	}
	want := map[string]any{"title": "Office hours", "display_name": "Anna", "time_zone": "UTC", "privacy_host": "", "keep_days": 0.0}
	if len(cfg) != len(want) {
		t.Errorf("config %v", cfg)
	}
	for k, v := range want {
		if cfg[k] != v {
			t.Errorf("config %s = %v, want %v", k, cfg[k], v)
		}
	}
	if bst, _, ok := g.api.Tenant("bob-a1b2c3"); !ok || strings.Join(bst.Paused, ",") != PauseConfig {
		t.Errorf("broken tenant: %+v", bst)
	}
	ids, err := enc.Expand()
	if err != nil || len(ids) == 0 {
		t.Fatalf("slots %v %v", ids, err)
	}
	slot := ids[len(ids)/2] // far from the minimum notice: still offered after the cancel
	nonce, _ := syncapi.NewNonce()
	if err := g.api.Add(&syncapi.Entry{Type: syncapi.TypeBook, Tenant: anna, Nonce: nonce, ID: "0f8fad5b-d9cb-469f-a165-70867728950e",
		Slot: slot, Name: "Guest", Email: "guest@example.net"}); err != nil {
		t.Fatal(err)
	}
	var id string
	g.relay.check = func() { // the api must know the ID before the mail with its link goes out
		if id == "" || !g.api.Known(anna, id) {
			t.Error("confirm mail sent before the api knew the request ID")
		}
	}
	g.now = g.now.Add(time.Minute)
	ids0, _ := booking.Known(mustStore(t, g), g.now, time.Hour, 10)
	if len(ids0) != 0 {
		t.Fatal("requests before the pull")
	}
	// The ID is made in the turn: read it there, before the send phase.
	g.app.NewID = func() (string, error) {
		var err error
		id, err = keys.NewRequestID()
		return id, err
	}
	g.run(t)
	if len(g.relay.mails) != 1 || g.relay.to[0] != "guest@example.net" {
		t.Fatalf("mails %v", g.relay.to)
	}
	m := confirmRe.FindStringSubmatch(g.relay.mails[0])
	if m == nil || !strings.HasPrefix(m[1], id) {
		t.Fatalf("no confirm link for %s:\n%s", id, g.relay.mails[0])
	}
	g.relay.check = nil
	nonce, _ = syncapi.NewNonce()
	if err := g.api.Add(&syncapi.Entry{Type: syncapi.TypeConfirm, Tenant: anna, Nonce: nonce, Token: m[1]}); err != nil {
		t.Fatal(err)
	}
	g.now = g.now.Add(time.Minute)
	g.run(t)
	if _, ok := g.cal.objs[id+".ics"]; !ok {
		t.Fatal("no event written")
	}
	if len(g.relay.mails) != 3 || g.relay.to[1] != "guest@example.net" || g.relay.to[2] != "anna@example.org" ||
		!strings.Contains(g.relay.mails[1], "METHOD:REQUEST") {
		t.Fatalf("mails after booking: %v", g.relay.to)
	}
	_, enc, _ = g.data(t)
	if enc.Has(slot) {
		t.Error("the booked slot is still offered")
	}
	if !g.api.Known(anna, id) {
		t.Fatal("a booked request is not a known ID: its cancel link would be dropped")
	}

	// The guest cancels with the link of the booked mail: the event goes,
	// the guest gets METHOD:CANCEL with SEQUENCE 1, the tenant a notice,
	// and the slot is offered again.
	c := cancelRe.FindStringSubmatch(g.relay.mails[1])
	if c == nil || !strings.HasPrefix(c[1], id) {
		t.Fatalf("no cancel link in the booked mail:\n%s", g.relay.mails[1])
	}
	nonce, _ = syncapi.NewNonce()
	if err := g.api.Add(&syncapi.Entry{Type: syncapi.TypeCancel, Tenant: anna, Nonce: nonce, Token: c[1]}); err != nil {
		t.Fatal(err)
	}
	g.now = g.now.Add(time.Minute)
	g.run(t)
	if _, ok := g.cal.objs[id+".ics"]; ok {
		t.Fatal("event still there after the cancel")
	}
	if len(g.relay.mails) != 5 || g.relay.to[3] != "guest@example.net" || g.relay.to[4] != "anna@example.org" ||
		!strings.Contains(g.relay.mails[3], "METHOD:CANCEL") || !strings.Contains(g.relay.mails[3], "SEQUENCE:1") ||
		!strings.Contains(g.relay.mails[3], "STATUS:CANCELLED") || !strings.Contains(g.relay.mails[4], "The guest cancelled") {
		t.Fatalf("mails after the cancel: %v", g.relay.to)
	}
	if _, enc, _ = g.data(t); !enc.Has(slot) {
		t.Error("the cancelled slot is not offered again")
	}
	if g.api.Known(anna, id) {
		t.Error("a cancelled request is still a known ID")
	}
}

var cancelRe = regexp.MustCompile(`/` + anna + `/cancel#t=([0-9a-f-]{36}\.[A-Za-z0-9_-]{43})`)

func mustStore(t *testing.T, g *rig) *core.Store {
	t.Helper()
	s, err := core.OpenStore(g.app.StateDir, anna)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// countSync counts the data pushes.
type countSync struct {
	Sync
	pushes int
}

func (c *countSync) Push(ctx context.Context, p *syncapi.Public) error {
	c.pushes++
	return c.Sync.Push(ctx, p)
}

// A tenant's data is pushed when it changed or the api lacks it (after a
// restart); the slot refresh runs when due, not on every run.
func TestPushWhenChanged(t *testing.T) {
	g := newRig(t)
	cs := &countSync{Sync: g.app.Sync}
	g.app.Sync = cs
	g.run(t)
	if cs.pushes != 1 || g.cal.reads != 2 {
		t.Fatalf("first run: %d pushes, %d reads", cs.pushes, g.cal.reads)
	}
	g.now = g.now.Add(time.Minute)
	g.run(t)
	if cs.pushes != 1 || g.cal.reads != 2 {
		t.Fatalf("nothing changed: %d pushes, %d reads", cs.pushes, g.cal.reads)
	}
	// An api restart: same address, empty store.
	g2 := newRig(t)
	g.app.Sync, g.api = &countSync{Sync: g2.app.Sync}, g2.api
	cs = g.app.Sync.(*countSync)
	g.run(t)
	if cs.pushes != 1 {
		t.Fatalf("after an api restart: %d pushes", cs.pushes)
	}
	if _, pub, _ := g.api.Tenant(anna); pub == nil {
		t.Fatal("no data after the restart")
	}
	// The refresh is due and a new event takes the first slot: pushed.
	_, enc, _ := g.data(t)
	ids, _ := enc.Expand()
	start, _, _ := slotenc.Parse(ids[0])
	g.cal.objs["x.ics"] = "BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nUID:x\r\nDTSTAMP:20260101T000000Z\r\nDTSTART:" +
		start.Format("20060102T150405Z") + "\r\nDTEND:" + start.Add(30*time.Minute).Format("20060102T150405Z") + "\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	g.now = g.now.Add(5 * time.Minute)
	g.run(t)
	if _, enc, _ = g.data(t); g.cal.reads != 4 || cs.pushes != 2 || enc.Has(ids[0]) {
		t.Fatalf("refresh due: %d reads, %d pushes", g.cal.reads, cs.pushes)
	}
}

// CalDAV down: the turn fails, the old slots stay with their time (the
// page goes stale by the api's rule); an unexpanded answer pauses the page
// with no slots.
func TestRefreshFaults(t *testing.T) {
	g := newRig(t)
	g.run(t)
	st0, _, _ := g.data(t)
	g.cal.down = true
	g.now = g.now.Add(6 * time.Minute)
	rep, _ := g.app.Run(context.Background())
	if rep.TurnErrs != 1 || rep.PushErr != nil {
		t.Fatalf("down: %+v", rep)
	}
	if st, _, _ := g.data(t); st.GeneratedAt != st0.GeneratedAt {
		t.Error("generated_at moved without a refresh")
	}
	g.cal.down = false
	g.app.Tenants[0].Cal = noExpand{g.cal}
	g.run(t)
	st, enc, _ := g.data(t)
	if strings.Join(st.Paused, ",") != slots.PauseNoExpand || len(enc.Runs) != 0 || st.GeneratedAt != g.now.UnixMilli() {
		t.Errorf("not expanded: %+v %+v", st, enc)
	}
	g.app.Tenants[0].Cal = g.cal
	g.now = g.now.Add(6 * time.Minute)
	g.run(t)
	if st, enc, _ := g.data(t); len(st.Paused) != 0 || len(enc.Runs) == 0 {
		t.Errorf("pause not cleared: %+v", st)
	}
}

type noExpand struct{ *fakeCal }

func (noExpand) Query(context.Context, string, time.Time, time.Time) ([]caldav.Event, error) {
	return nil, caldav.ErrNotExpanded
}

// The turn order starts one tenant later each run; a broken tenant gets no
// turn and its entries wait (they are not dropped as unknown).
func TestRotateAndBroken(t *testing.T) {
	g := newRig(t)
	var order []string
	var all []*Tenant
	for _, n := range []string{"aaa-111111", "bbb-222222", "ccc-333333"} {
		c := &fakeCal{objs: map[string]string{}}
		tn := *g.app.Tenants[0]
		tn.Name, tn.Cal = n, c
		tn.Book.Name, tn.Book.Busy, tn.Book.Bookings = n, n+"/calendar", n+"/bookings"
		all = append(all, &tn)
	}
	g.app.Tenants = append(all, g.app.Tenants[1]) // + the broken one
	for i := 0; i < 4; i++ {
		if _, err := g.app.Run(context.Background()); err != nil {
			t.Fatal(err)
		}
		order = append(order, g.app.order[0].Name)
	}
	if strings.Join(order, ",") != "aaa-111111,bbb-222222,ccc-333333,aaa-111111" {
		t.Errorf("first tenant per run: %v", order)
	}
	nonce, _ := syncapi.NewNonce()
	if err := g.api.Add(&syncapi.Entry{Type: syncapi.TypeConfirm, Tenant: "bob-a1b2c3", Nonce: nonce,
		Token: formOnlyToken()}); err != nil {
		t.Fatal(err)
	}
	rep, _ := g.app.Run(context.Background())
	w, _, _ := g.app.intake.Waiting()
	if rep.Pull.Added != 1 || rep.Pull.Unusable != 0 || len(w["bob-a1b2c3"]) != 1 {
		t.Errorf("broken tenant's entry: %+v, waiting %d", rep.Pull, len(w["bob-a1b2c3"]))
	}
}

// One tenant's unreadable state stops neither the push nor the mails of
// the others (design 3.16).
// addTenant adds a second tenant like the first one.
func (g *rig) addTenant(name string) *Tenant {
	other := *g.app.Tenants[0]
	other.Name, other.Cal = name, &fakeCal{objs: map[string]string{}}
	other.Book.Name, other.Book.Busy, other.Book.Bookings = other.Name, other.Name+"/calendar", other.Name+"/bookings"
	g.app.Tenants = append(g.app.Tenants, &other)
	return &other
}

func TestBrokenStateIsolated(t *testing.T) {
	g := newRig(t)
	other := g.addTenant("zed-999999")
	g.run(t)
	_, enc, _ := g.data(t)
	ids, _ := enc.Expand()
	nonce, _ := syncapi.NewNonce()
	if err := g.api.Add(&syncapi.Entry{Type: syncapi.TypeBook, Tenant: anna, Nonce: nonce, ID: "0f8fad5b-d9cb-469f-a165-70867728950e",
		Slot: ids[0], Name: "Guest", Email: "guest@example.net"}); err != nil {
		t.Fatal(err)
	}
	bad := filepath.Join(g.app.StateDir, "tenants", other.Name, "requests", "0f8fad5b-d9cb-469f-a165-70867728950e.json")
	if err := os.WriteFile(bad, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	g.now = g.now.Add(time.Minute)
	rep, err := g.app.Run(context.Background())
	if err != nil || rep.PushErr != nil || rep.SendErr != nil || len(g.relay.mails) != 1 {
		t.Errorf("run %+v %v, %d mails", rep, err, len(g.relay.mails))
	}
}

// A request file of an older state version (a forgotten migrate) or a
// newer one stops that tenant's turns with one "alert state_version" per
// run, without the tenant's name (design 3.5); a merely broken file does
// not raise it; the other tenant goes on.
func TestStateVersionAlert(t *testing.T) {
	for body, want := range map[string]int{
		`{"state_version":1,"id":"0f8fad5b-d9cb-469f-a165-70867728950e","epoch":1,"state":"new","intake_ms":1}`: 1,
		`{"state_version":3,"id":"0f8fad5b-d9cb-469f-a165-70867728950e","epoch":1,"state":"new","intake_ms":1}`: 1,
		`{`: 0,
	} {
		g := newRig(t)
		other := g.addTenant("zed-999999")
		g.run(t)
		var log bytes.Buffer
		g.app.Log = &log
		if err := os.WriteFile(filepath.Join(g.app.StateDir, "tenants", other.Name, "requests", "0f8fad5b-d9cb-469f-a165-70867728950e.json"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 2; i++ {
			g.now = g.now.Add(g.app.Refresh)
			if _, err := g.app.Run(context.Background()); err != nil {
				t.Fatal(err)
			}
		}
		if n := strings.Count(log.String(), ": alert state_version\n"); n != 2*want || strings.Contains(log.String(), other.Name) || strings.Count(log.String(), "turn failed") != 2 {
			t.Errorf("%s: %d alerts, want %d per run:\n%s", body, n, want, log.String())
		}
	}
}

// A tenant without entries gets no turn before its refresh is due: its
// state is not even read.
func TestTurnOnlyWhenDue(t *testing.T) {
	g := newRig(t)
	g.run(t)
	bad := filepath.Join(g.app.StateDir, "tenants", anna, "requests", "0f8fad5b-d9cb-469f-a165-70867728950e.json")
	if err := os.WriteFile(bad, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	g.now = g.now.Add(4 * time.Minute)
	if rep, _ := g.app.Run(context.Background()); rep.TurnErrs != 0 {
		t.Errorf("not due, no entries: a turn ran (%d errors)", rep.TurnErrs)
	}
	g.now = g.now.Add(time.Minute)
	if rep, _ := g.app.Run(context.Background()); rep.TurnErrs != 1 {
		t.Errorf("due: no turn (%d errors)", rep.TurnErrs)
	}
}

// formOnlyToken has the form of a confirm token (a request ID, a dot, 43
// base64url characters) and verifies for no key.
func formOnlyToken() string {
	id, _ := keys.NewRequestID()
	return id + "." + strings.Repeat("A", 43)
}

// Junk link entries (a cancel or reschedule for no request, and
// never-mail, which the machine cannot apply yet) are dropped: more junk
// of each kind than incoming/ holds for a tenant neither stays there nor
// blocks a booking.
func TestJunkEntriesDropped(t *testing.T) {
	for _, typ := range []string{syncapi.TypeCancel, syncapi.TypeReschedule, syncapi.TypeNoMail} {
		t.Run(typ, func(t *testing.T) {
			g := newRig(t)
			g.run(t)
			for n := 0; n < 220; {
				for i := 0; i < syncapi.BacklogPerTenant && n < 220; i, n = i+1, n+1 {
					nonce, _ := syncapi.NewNonce()
					e := &syncapi.Entry{Type: typ, Tenant: anna, Nonce: nonce, Token: formOnlyToken()}
					if typ == syncapi.TypeNoMail {
						e.Token = strings.Repeat("0", 64) + "." + strings.Repeat("A", 43)
					}
					if typ == syncapi.TypeReschedule {
						e.Slot = "2030-01-01T09:00Z/30"
					}
					if err := g.api.Add(e); err != nil {
						t.Fatal(err)
					}
				}
				g.now = g.now.Add(time.Second)
				g.run(t)
			}
			w, _, _ := g.app.intake.Waiting()
			if len(w[anna]) != 0 {
				t.Fatalf("%d junk copies wait in incoming/", len(w[anna]))
			}
			_, enc, _ := g.data(t)
			ids, _ := enc.Expand()
			nonce, _ := syncapi.NewNonce()
			if err := g.api.Add(&syncapi.Entry{Type: syncapi.TypeBook, Tenant: anna, Nonce: nonce, ID: "0f8fad5b-d9cb-469f-a165-70867728950e",
				Slot: ids[0], Name: "Guest", Email: "guest@example.net"}); err != nil {
				t.Fatal(err)
			}
			g.run(t)
			if known, _ := booking.Known(mustStore(t, g), g.now, time.Hour, 10); len(known) != 1 || len(g.relay.mails) != 1 {
				t.Errorf("booking after the junk: %v, %d mails", known, len(g.relay.mails))
			}
		})
	}
}

// A tenant whose data push did not happen this run gets no mail: the api
// may not know its request IDs (design 3.13).
func TestNoMailWithoutPush(t *testing.T) {
	g := newRig(t)
	g.run(t)
	_, enc, _ := g.data(t)
	ids, _ := enc.Expand()
	nonce, _ := syncapi.NewNonce()
	if err := g.api.Add(&syncapi.Entry{Type: syncapi.TypeBook, Tenant: anna, Nonce: nonce, ID: "0f8fad5b-d9cb-469f-a165-70867728950e",
		Slot: ids[0], Name: "Guest", Email: "guest@example.net"}); err != nil {
		t.Fatal(err)
	}
	g.relay.check = func() {
		t.Error("mail sent")
	}
	// The turn makes the request; core.json goes bad before the push.
	g.app.NewID = func() (string, error) {
		os.WriteFile(filepath.Join(g.app.StateDir, "tenants", anna, "core.json"), []byte("{"), 0o600)
		return keys.NewRequestID()
	}
	g.now = g.now.Add(time.Minute)
	if rep, _ := g.app.Run(context.Background()); rep.PushErr != nil || len(g.relay.mails) != 0 {
		t.Errorf("run %+v, %d mails", rep, len(g.relay.mails))
	}
}

// A run whose data push was not needed (nothing changed) still sends: here
// the second try of a mail whose first answer was lost.
func TestSendWithUnchangedData(t *testing.T) {
	g := newRig(t)
	cs := &countSync{Sync: g.app.Sync}
	g.app.Sync = cs
	g.run(t)
	_, enc, _ := g.data(t)
	ids, _ := enc.Expand()
	nonce, _ := syncapi.NewNonce()
	if err := g.api.Add(&syncapi.Entry{Type: syncapi.TypeBook, Tenant: anna, Nonce: nonce, ID: "0f8fad5b-d9cb-469f-a165-70867728950e",
		Slot: ids[0], Name: "Guest", Email: "guest@example.net"}); err != nil {
		t.Fatal(err)
	}
	g.relay.unknown = 1
	g.now = g.now.Add(time.Second)
	g.run(t)
	pushes := cs.pushes
	g.now = g.now.Add(time.Minute)
	g.run(t)
	if cs.pushes != pushes || len(g.relay.mails) != 2 {
		t.Errorf("%d pushes (want %d), %d mails (want 2)", cs.pushes, pushes, len(g.relay.mails))
	}
}

// readmeClear returns a run of the gone_mass clearing line of
// examples/README.md on file p and lock file lk: the line as written,
// without its sudo, with the two paths replaced.
func readmeClear(t *testing.T, p, lk string) func() string {
	t.Helper()
	rd, err := os.ReadFile("../../examples/README.md")
	if err != nil {
		t.Fatal(err)
	}
	const head = "`f=/var/lib/anarchy/tenants/<name>/core.json; sudo -u anarchy-core flock -n /var/lib/anarchy/lock sh -c '"
	i := strings.Index(string(rd), head)
	if i < 0 || strings.Count(string(rd), head) != 1 {
		t.Fatal("examples/README.md: no single gone_mass clearing line")
	}
	line, _, _ := strings.Cut(string(rd)[i+1:], "`")
	line = strings.Replace(line, "/var/lib/anarchy/tenants/<name>/core.json", p, 1)
	line = strings.Replace(line, "sudo -u anarchy-core flock -n /var/lib/anarchy/lock", "flock -n "+lk, 1)
	return func() string {
		out, err := exec.Command("sh", "-c", line).CombinedOutput()
		if err != nil {
			t.Fatalf("%s: %v", out, err)
		}
		return string(out)
	}
}

func sameFile(t *testing.T, p string, b []byte) bool {
	t.Helper()
	now, err := os.ReadFile(p)
	return err == nil && string(now) == string(b)
}

// bookVia books slot for email through the api, the way a guest does, and
// returns the request ID.
func (g *rig) bookVia(t *testing.T, slot, email string) string {
	t.Helper()
	nonce, _ := syncapi.NewNonce()
	bid, _ := keys.NewRequestID()
	if err := g.api.Add(&syncapi.Entry{Type: syncapi.TypeBook, Tenant: anna, Nonce: nonce, ID: bid, Slot: slot, Name: "Guest", Email: email}); err != nil {
		t.Fatal(err)
	}
	n := len(g.relay.mails)
	g.now = g.now.Add(time.Second)
	g.run(t)
	if len(g.relay.mails) != n+1 {
		t.Fatalf("no confirm mail for %s", email)
	}
	m := confirmRe.FindStringSubmatch(g.relay.mails[n])
	nonce, _ = syncapi.NewNonce()
	if err := g.api.Add(&syncapi.Entry{Type: syncapi.TypeConfirm, Tenant: anna, Nonce: nonce, Token: m[1]}); err != nil {
		t.Fatal(err)
	}
	g.now = g.now.Add(time.Second)
	g.run(t)
	return strings.SplitN(m[1], ".", 2)[0]
}

// The gone pass runs on the slot refresh's read: one gone event cancels
// its booking with a notice to the tenant only; three in one pass change
// nothing, pause the page with gone_mass, and it stays paused.
func TestGonePass(t *testing.T) {
	g := newRig(t)
	g.run(t)
	_, enc, _ := g.data(t)
	ids, _ := enc.Expand()
	id := g.bookVia(t, ids[len(ids)/2], "a@example.net") // far from the minimum notice
	delete(g.cal.objs, id+".ics")
	n := len(g.relay.mails)
	g.now = g.now.Add(5 * time.Minute)
	g.run(t)
	if len(g.relay.mails) != n+1 || g.relay.to[n] != "anna@example.org" || !strings.Contains(g.relay.mails[n], "was not told") {
		t.Fatalf("gone notice: %v", g.relay.to[n:])
	}
	r, err := mustStore(t, g).Load(id)
	if err != nil || r.State != booking.Cancelled {
		t.Fatalf("gone booking: %+v %v", r, err)
	}

	g = newRig(t)
	g.run(t)
	_, enc, _ = g.data(t)
	ids, _ = enc.Expand()
	var three []string
	for i, e := range []string{"a@example.net", "b@example.net", "c@example.net"} {
		three = append(three, g.bookVia(t, ids[len(ids)/2+i*4], e))
	}
	saved := map[string]string{}
	for _, id := range three {
		saved[id+".ics"] = g.cal.objs[id+".ics"]
		delete(g.cal.objs, id+".ics")
	}
	var log strings.Builder
	g.app.Log = &log
	n = len(g.relay.mails)
	for i := 0; i < 2; i++ { // and it stays so on the next refresh, without a new pass
		g.now = g.now.Add(5 * time.Minute)
		gets := g.cal.gets
		g.run(t)
		if i == 1 && g.cal.gets != gets {
			t.Errorf("a gone pass ran while gone_mass is set: %d GETs", g.cal.gets-gets)
		}
		if st, _, _ := g.data(t); strings.Join(st.Paused, ",") != booking.PauseGoneMass {
			t.Errorf("run %d: paused %v, want gone_mass", i, st.Paused)
		}
	}
	for _, id := range three {
		if r, _ := mustStore(t, g).Load(id); r.State != booking.Booked {
			t.Errorf("mass gone changed %s: %s", id, r.State)
		}
	}
	if len(g.relay.mails) != n {
		t.Errorf("mails after a mass gone: %v", g.relay.to[n:])
	}
	// The alert names the step that clears the pause, once, without the
	// tenant's name.
	want := `alert gone_mass: restore the missing events, then remove "gone_mass" from tenants/<name>/core.json in the state directory as anarchy-core with core's lock held, see examples/README.md`
	if strings.Count(log.String(), want) != 1 || strings.Contains(log.String(), anna) {
		t.Errorf("log:\n%s", log.String())
	}
	// The step of examples/README.md, its own shell line (without sudo, on
	// this rig's paths): refused while core's lock is held, then it clears;
	// a second run finds no key and says so. Each refusal leaves the file
	// as it was. With the events restored, the pause is gone and nothing
	// is cancelled.
	for k, v := range saved {
		g.cal.objs[k] = v
	}
	p := filepath.Join(g.app.StateDir, "tenants", anna, "core.json")
	clear := readmeClear(t, p, filepath.Join(g.app.StateDir, "lock"))
	b, err := os.ReadFile(p)
	if err != nil || strings.Count(string(b), `,"gone_mass":true`) != 1 {
		t.Fatalf("core.json %s %v", b, err)
	}
	unlock, err := core.Lock(filepath.Join(g.app.StateDir, "lock"))
	if err != nil {
		t.Fatal(err)
	}
	if out := clear(); out != "NOT cleared\n" || !sameFile(t, p, b) {
		t.Errorf("lock held: %q", out)
	}
	unlock()
	if out := clear(); out != "cleared\n" {
		t.Fatalf("clear: %q", out)
	}
	if b, _ = os.ReadFile(p); strings.Contains(string(b), "gone_mass") {
		t.Fatalf("still in core.json: %s", b)
	}
	if out := clear(); out != "NOT cleared\n" || !sameFile(t, p, b) {
		t.Errorf("no key: %q", out)
	}
	// The key twice (JSON takes the last): one sed removes one, the check
	// after it says so.
	twice := strings.Replace(string(b), `"slots"`, `"gone_mass":true,"gone_mass":true,"slots"`, 1)
	if strings.Count(twice, `,"gone_mass":true`) != 2 {
		t.Fatalf("setup: %s", twice)
	}
	if err := os.WriteFile(p, []byte(twice), 0o600); err != nil {
		t.Fatal(err)
	}
	if out := clear(); out != "NOT cleared\n" {
		t.Errorf("key twice: %q", out)
	}
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	g.now = g.now.Add(5 * time.Minute)
	g.run(t)
	if st, _, _ := g.data(t); len(st.Paused) != 0 {
		t.Errorf("after the clear: paused %v", st.Paused)
	}
	for _, id := range three {
		if r, _ := mustStore(t, g).Load(id); r.State != booking.Booked {
			t.Errorf("after the clear %s: %s", id, r.State)
		}
	}
}

// The operator's pause (anarchy tenant pause): the next push says manual,
// the slots stay on the page, a new booking is dropped; it keeps the rest
// of the state, holds through a clock pause and clears on resume.
func TestManualPause(t *testing.T) {
	g := newRig(t)
	g.run(t)
	p := filepath.Join(g.app.StateDir, "tenants", anna, "core.json")
	before, _ := os.ReadFile(p)
	if ch, err := g.app.SetManual(anna, true); !ch || err != nil {
		t.Fatalf("pause: %v %v", ch, err)
	}
	var was, now map[string]any
	after, _ := os.ReadFile(p)
	json.Unmarshal(before, &was)
	json.Unmarshal(after, &now)
	if now["manual"] != true || len(now) != len(was)+1 {
		t.Errorf("state before %s, after %s", before, after)
	}
	for k, v := range was {
		if fmt.Sprint(now[k]) != fmt.Sprint(v) {
			t.Errorf("%s changed: %v → %v", k, v, now[k])
		}
	}
	if ch, err := g.app.SetManual(anna, true); ch || err != nil {
		t.Errorf("pause twice: %v %v", ch, err)
	}
	_, enc, _ := g.data(t)
	ids, _ := enc.Expand()
	nonce, _ := syncapi.NewNonce()
	if err := g.api.Add(&syncapi.Entry{Type: syncapi.TypeBook, Tenant: anna, Nonce: nonce, ID: "0f8fad5b-d9cb-469f-a165-70867728950e",
		Slot: ids[len(ids)/2], Name: "Guest", Email: "guest@example.net"}); err != nil {
		t.Fatal(err)
	}
	g.now = g.now.Add(time.Minute)
	g.run(t)
	st, enc, _ := g.data(t)
	if strings.Join(st.Paused, ",") != PauseManual || len(enc.Runs) == 0 {
		t.Errorf("paused: %+v %+v", st, enc)
	}
	if len(g.relay.mails) != 0 {
		t.Error("a booking went through the manual pause")
	}
	if bst, _, _ := g.api.Tenant("bob-a1b2c3"); strings.Join(bst.Paused, ",") != PauseConfig {
		t.Errorf("the other tenant: %+v", bst)
	}
	// A slot refresh rewrites the refresh's own pause reason; the manual one stays.
	g.now = g.now.Add(g.app.Refresh)
	g.run(t)
	if st, _, _ := g.data(t); st.GeneratedAt != g.now.UnixMilli() || strings.Join(st.Paused, ",") != PauseManual {
		t.Errorf("after a slot refresh: %+v", st)
	}

	core.CheckClock(g.app.StateDir, g.now.Add(-4*24*time.Hour)) // a clock step
	g.now = g.now.Add(time.Minute)
	if _, err := g.app.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if st, _, _ := g.data(t); strings.Join(st.Paused, ",") != PauseClock+","+PauseManual {
		t.Errorf("clock run: %+v", st)
	}
	core.AcceptClock(g.app.StateDir, g.now)

	if ch, err := g.app.SetManual(anna, false); !ch || err != nil {
		t.Fatalf("resume: %v %v", ch, err)
	}
	if ch, err := g.app.SetManual(anna, false); ch || err != nil {
		t.Errorf("resume twice: %v %v", ch, err)
	}
	g.now = g.now.Add(time.Minute)
	g.run(t)
	if st, _, _ := g.data(t); len(st.Paused) != 0 {
		t.Errorf("resumed: %+v", st)
	}
	for _, c := range []struct{ name, want string }{{"zora-x1y2z3", "not a configured tenant"}, {"bob-a1b2c3", "its settings do not load"},
		{"../" + anna, "not a configured tenant"}, {"", "not a configured tenant"}} {
		if ch, err := g.app.SetManual(c.name, true); ch || err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%q: %v %v", c.name, ch, err)
		}
	}
}

var rescheduleRe = regexp.MustCompile(`/` + anna + `/reschedule#t=([0-9a-f-]{36}\.[A-Za-z0-9_-]{43})`)

// A guest move through the real parts: the event moves, the guest and the
// tenant get the move mails, and the pushed slots change at once (the old
// slot offered again, the new one not). The pause reasons that keep the
// slots on the page (manual, quota, …) still take the move, the others
// drop it (design 3.18, the same list as the api's); under a full state
// quota the reschedule entry is not dropped with the book entries. During
// a clock pause the entry waits and no state is written; once the clock
// is accepted the move goes through.
func TestMove(t *testing.T) {
	for _, c := range []struct {
		pause string
		moves bool
	}{
		{"", true}, {PauseManual, true}, {PauseQuota, true}, {"confirm_budget", true}, {"bookings_cap", true}, {"mail_global_confirm", true},
		{booking.PauseGoneMass, false}, {"no_expand", false}, {"mail_total", false}, {"mail_global_total", false}, {PauseClock, true},
	} {
		g := newRig(t)
		g.app.Tenants[0].Book.MaxMoves = 2
		g.run(t)
		_, enc, _ := g.data(t)
		ids, _ := enc.Expand()
		from, to := ids[len(ids)/2], ids[len(ids)/2+4]
		id := g.bookVia(t, from, "guest@example.net")
		rl := rescheduleRe.FindStringSubmatch(g.relay.mails[len(g.relay.mails)-2])
		if rl == nil || !strings.HasPrefix(rl[1], id) {
			t.Fatalf("no reschedule link in the booked mail")
		}
		st, err := g.app.loadState(g.app.Tenants[0])
		if err != nil {
			t.Fatal(err)
		}
		switch c.pause {
		case PauseManual:
			st.Manual = true
		case PauseQuota:
			st.Quota, g.app.Quota = true, 1 // full: the one request file
		case booking.PauseGoneMass:
			st.GoneMass = true
		case "no_expand":
			st.Pause = c.pause
		case "", PauseClock:
		default:
			st.Limits = []string{c.pause}
		}
		if err := g.app.saveState(g.app.Tenants[0], st); err != nil {
			t.Fatal(err)
		}
		nonce, _ := syncapi.NewNonce()
		if err := g.api.Add(&syncapi.Entry{Type: syncapi.TypeReschedule, Tenant: anna, Nonce: nonce, Token: rl[1], Slot: to}); err != nil {
			t.Fatal(err)
		}
		n := len(g.relay.mails)
		g.now = g.now.Add(time.Second)
		path := filepath.Join(g.app.StateDir, "tenants", anna, "requests", id+".json")
		before, _ := os.ReadFile(path)
		if c.pause == PauseClock {
			core.CheckClock(g.app.StateDir, g.now.Add(-4*24*time.Hour)) // a clock step
			if _, err := g.app.Run(context.Background()); err != nil {
				t.Fatal(err)
			}
			if !sameFile(t, path, before) || len(g.relay.mails) != n {
				t.Fatalf("clock: the request changed or a mail went out")
			}
			core.AcceptClock(g.app.StateDir, g.now)
			g.now = g.now.Add(time.Second)
		}
		g.run(t)
		r, err := mustStore(t, g).Load(id)
		if err != nil {
			t.Fatal(err)
		}
		if !c.moves {
			if !sameFile(t, path, before) || len(g.relay.mails) != n {
				t.Errorf("%s: moved anyway: %s %s", c.pause, r.State, r.Data)
			}
			continue
		}
		if r.State != booking.Booked || !strings.Contains(string(r.Data), `"slot":"`+to) {
			t.Fatalf("%s: not moved: %s %s", c.pause, r.State, r.Data)
		}
		if len(g.relay.mails) != n+2 || g.relay.to[n] != "guest@example.net" || g.relay.to[n+1] != "anna@example.org" ||
			!strings.Contains(g.relay.mails[n], "SEQUENCE:1") || !strings.Contains(g.relay.mails[n+1], "The guest moved") {
			t.Fatalf("%s: move mails: %v", c.pause, g.relay.to[n:])
		}
		if _, enc, _ = g.data(t); !enc.Has(from) || enc.Has(to) {
			t.Errorf("%s: pushed slots not changed by the move", c.pause)
		}
		if !g.api.Known(anna, id) {
			t.Errorf("%s: a moved booking is not a known ID", c.pause)
		}
	}
}

// The pushed slots change at once, before the next slot refresh, when a
// move starts and waits (its target is held) and when a move ends because
// its event is gone (both slots free again).
func TestMoveSlotsAtOnce(t *testing.T) {
	g := newRig(t)
	g.app.Tenants[0].Book.MaxMoves = 2
	g.run(t)
	_, enc, _ := g.data(t)
	ids, _ := enc.Expand()
	from, to := ids[len(ids)/2], ids[len(ids)/2+4]
	id := g.bookVia(t, from, "guest@example.net")
	rl := rescheduleRe.FindStringSubmatch(g.relay.mails[len(g.relay.mails)-2])
	g.cal.putErr = errors.New("500")
	add := func(e syncapi.Entry) {
		t.Helper()
		e.Tenant, e.Nonce = anna, must(syncapi.NewNonce())
		if err := g.api.Add(&e); err != nil {
			t.Fatal(err)
		}
		g.now = g.now.Add(time.Second)
		g.run(t)
	}
	add(syncapi.Entry{Type: syncapi.TypeReschedule, Token: rl[1], Slot: to})
	if r, _ := mustStore(t, g).Load(id); r.State != booking.Rescheduling {
		t.Fatalf("not waiting: %s", r.State)
	}
	if _, enc, _ = g.data(t); enc.Has(to) || enc.Has(from) {
		t.Error("a waiting move's target still offered")
	}
	g.cal.getDown, g.cal.putErr = false, nil
	delete(g.cal.objs, id+".ics")
	add(syncapi.Entry{Type: syncapi.TypeCancel, Token: id + "." + strings.Repeat("A", 43)}) // junk: only to run a turn
	if r, _ := mustStore(t, g).Load(id); r.State != booking.Cancelled {
		t.Fatalf("not gone: %s", r.State)
	}
	if _, enc, _ = g.data(t); !enc.Has(to) || !enc.Has(from) {
		t.Error("the slots of a gone move are not offered again")
	}
}

func must(s string, err error) string {
	if err != nil {
		panic(err)
	}
	return s
}

// Core pushes each tenant's api-only limits (design 3.12): its rates and
// the operator's trusted_proxy and client IP header.
func TestPushedLimits(t *testing.T) {
	g := newRig(t)
	g.app.Tenants[0].Settings.RateBook = 15
	g.app.Limits.TrustedProxy, g.app.Limits.ClientIPHeader = true, "X-Real-IP"
	g.run(t)
	_, pub, ok := g.api.Tenant(anna)
	if !ok || pub == nil {
		t.Fatal("no data in the api")
	}
	l, err := syncapi.ParseLimits(pub.Limits)
	if err != nil {
		t.Fatal(err)
	}
	if want := (syncapi.Limits{Rates: syncapi.Rates{Book: 15, Confirm: 10, Cancel: 5, Reschedule: 5, NoMail: 5}, TrustedProxy: true, ClientIPHeader: "X-Real-IP"}); *l != want {
		t.Errorf("limits %+v, want %+v", *l, want)
	}
}

// A quiet tenant does not go stale while another fills its backlog every
// run (design 3.9, 3.16): it gets its slot refresh when due, and the push
// carries its fresh generated_at.
func TestQuietTenantFresh(t *testing.T) {
	g := newRig(t)
	quiet := *g.app.Tenants[0]
	quiet.Name = "cara-q1w2e3"
	quiet.Book.Name, quiet.Book.Busy, quiet.Book.Bookings = quiet.Name, quiet.Name+"/calendar", quiet.Name+"/bookings"
	g.app.Tenants = Sorted(append(g.app.Tenants, &quiet))
	g.run(t)
	for run := range 8 { // past one slot refresh (5 min)
		for i := range syncapi.BacklogPerTenant {
			nonce, _ := syncapi.NewNonce()
			id, _ := keys.NewRequestID()
			if err := g.api.Add(&syncapi.Entry{Type: syncapi.TypeBook, Tenant: anna, Nonce: nonce, ID: id, Slot: "2026-12-21T09:00Z/30",
				Name: "Guest", Email: fmt.Sprintf("g%d-%d@example.org", run, i)}); err != nil {
				t.Fatal(err)
			}
		}
		g.now = g.now.Add(time.Minute)
		g.run(t)
		st, _, ok := g.api.Tenant(quiet.Name)
		if age := g.now.UnixMilli() - st.GeneratedAt; !ok || age > g.app.Refresh.Milliseconds() {
			t.Fatalf("run %d: the quiet tenant's slots are %d ms old", run, age)
		}
	}
}
