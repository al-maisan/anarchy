// SPDX-License-Identifier: AGPL-3.0-or-later

package coreapp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/textproto"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/al-maisan/anarchy/internal/core"
	"github.com/al-maisan/anarchy/internal/keys"
	"github.com/al-maisan/anarchy/internal/mail"
	"github.com/al-maisan/anarchy/internal/syncapi"
)

// book adds n booking entries for tenant (other guests, other slots); the
// next run takes them in and sends their confirm mails.
func book(t *testing.T, g *rig, tenant string, n int) {
	t.Helper()
	if _, pub, ok := g.api.Tenant(tenant); !ok || pub == nil {
		t.Fatal("no data in the api")
	}
	_, enc, _ := g.data(t) // every tenant of the rig has the same slots
	ids, err := enc.Expand()
	if err != nil || len(ids) < n {
		t.Fatalf("%d slots: %v", len(ids), err)
	}
	for i := range n {
		id, err := keys.NewRequestID()
		if err != nil {
			t.Fatal(err)
		}
		nonce, _ := syncapi.NewNonce()
		if err := g.api.Add(&syncapi.Entry{Type: syncapi.TypeBook, Tenant: tenant, Nonce: nonce, ID: id,
			Slot: ids[i], Name: "Guest", Email: fmt.Sprintf("g%d-%s@example.net", i, tenant)}); err != nil {
			t.Fatal(err)
		}
	}
}

func smtpOf(t *testing.T, g *rig) smtpState {
	t.Helper()
	st, err := readRun(g.app.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	return st.SMTP
}

// sendRig: anna and ben, pushed once, no mail yet.
func sendRig(t *testing.T) (*rig, *Tenant, *bytes.Buffer) {
	t.Helper()
	g, ben, log := turnsRig(t)
	g.run(t)
	return g, ben, log
}

// "SMTP down" (design 3.14, 3.16): 3 refused sessions in a row turn it
// on (one alert); then one test mail per run after its back-off (1, 2 …
// minutes), the rest waits; a mail accepted turns it off and the rest goes
// out in that run.
func TestSMTPDown(t *testing.T) {
	g, _, log := sendRig(t)
	book(t, g, anna, 2)
	g.relay.outs = []mail.Outcome{mail.Retry, mail.Retry, mail.Retry}
	step := func(d time.Duration) {
		g.now = g.now.Add(d)
		g.runOnce(t)
	}
	for i := 1; i <= 3; i++ {
		step(time.Second)
		if len(g.relay.mails) != i {
			t.Fatalf("run %d: %d sends", i, len(g.relay.mails))
		}
		if on := strings.Contains(log.String(), "alert smtp_down"); on != (i == 3) {
			t.Fatalf("run %d: alert %v", i, on)
		}
	}
	if st := smtpOf(t, g); !st.Down || st.Fails != 3 || st.Tries != 1 {
		t.Fatalf("after 3: %+v", st)
	}
	step(30 * time.Second) // inside the first back-off of 1 minute
	if len(g.relay.mails) != 3 {
		t.Fatalf("mail during the back-off: %d", len(g.relay.mails))
	}
	g.relay.outs = []mail.Outcome{mail.Unknown}
	step(31 * time.Second) // the test mail: no answer
	if len(g.relay.mails) != 4 {
		t.Fatalf("test mail: %d sends", len(g.relay.mails))
	}
	if st := smtpOf(t, g); !st.Down || st.Tries != 2 || st.NextMS != g.now.Add(2*time.Minute).UnixMilli() {
		t.Fatalf("after a failed test: %+v", st)
	}
	step(time.Minute) // inside the back-off of 2 minutes
	if len(g.relay.mails) != 4 {
		t.Fatalf("mail during the second back-off: %d", len(g.relay.mails))
	}
	step(time.Minute) // the test mail is taken: off, and the rest goes out
	if len(g.relay.mails) != 6 || strings.Count(log.String(), "alert smtp_down") != 1 || !strings.Contains(log.String(), "smtp down: over") {
		t.Fatalf("after the relay works again: %d sends\n%s", len(g.relay.mails), log)
	}
	if st := smtpOf(t, g); st != (smtpState{}) {
		t.Errorf("state after: %+v", st)
	}
}

// A 5xx before RCPT TO turns "SMTP down" on at once; a working relay's
// answer about one mail (5xx or 4xx to RCPT TO or the end of DATA) neither
// counts nor resets the count, so guests' addresses cannot turn it on.
func TestSMTPDownCounts(t *testing.T) {
	g, _, log := sendRig(t)
	book(t, g, anna, 1)
	g.relay.outs, g.relay.errs = []mail.Outcome{mail.Retry}, []error{&textproto.Error{Code: 535, Msg: "auth"}}
	g.now = g.now.Add(time.Second)
	g.runOnce(t)
	if st := smtpOf(t, g); !st.Down || !strings.Contains(log.String(), "alert smtp_down") {
		t.Fatalf("5xx session: %+v", st)
	}

	g, _, log = sendRig(t)
	book(t, g, anna, 2)
	book(t, g, "ben-222222", 2)
	g.relay.outs = []mail.Outcome{mail.Retry, mail.Failed, mail.Deferred, mail.Failed, mail.Retry}
	for range 2 { // a refused session ends each run's send phase
		g.now = g.now.Add(time.Second)
		g.runOnce(t)
	}
	if st := smtpOf(t, g); st.Down || st.Fails != 2 || strings.Contains(log.String(), "smtp_down") {
		t.Fatalf("refusals of single mails counted: %+v, %d sends", st, len(g.relay.mails))
	}
	g.now = g.now.Add(time.Second)
	g.runOnce(t) // accepted: the count starts again
	if st := smtpOf(t, g); st.Fails != 0 {
		t.Errorf("not reset by an accepted mail: %+v", st)
	}
}

// A slow relay (no answer, 10 s per send) costs at most this phase: after
// 3 such sends "SMTP down" is on and the rest waits, and each tenant gets
// one send per share; the send phase ends at second 55 of the run, which
// also cuts a mail in flight, so a run stays under 60 s (design 3.16).
func TestSlowRelay(t *testing.T) {
	g, _, log := sendRig(t)
	book(t, g, anna, 3)
	book(t, g, "ben-222222", 3)
	g.relay.unknown = 10
	g.relay.check = func() { g.now = g.now.Add(10 * time.Second) }
	start := g.now.Add(time.Second)
	g.now = start
	g.runOnce(t)
	// One send each: a send of 10 s uses up a tenant's share.
	if n := len(g.relay.mails); n != 2 {
		t.Fatalf("first run: %d sends", n)
	}
	for _, c := range g.relay.ctxs {
		if dl, ok := c.Deadline(); !ok || dl.After(start.Add(core.SendUntil)) {
			t.Errorf("a send may outlast second 55: %v %v", dl, ok)
		}
	}
	g.now = g.now.Add(time.Second)
	g.runOnce(t)
	if n := len(g.relay.mails); n != 3 || !strings.Contains(log.String(), "alert smtp_down") {
		t.Fatalf("second run: %d sends", n)
	}
}

// One tenant's backlog does not starve the others: its share ends after 5
// s, a mail in flight is not cut by it (a mail of 9 s goes out), and the
// next tenant is served in the same run.
func TestSendShare(t *testing.T) {
	g, _, _ := sendRig(t)
	book(t, g, anna, 4)
	book(t, g, "ben-222222", 1)
	g.relay.check = func() { g.now = g.now.Add(9 * time.Second) }
	g.now = g.now.Add(time.Second)
	g.runOnce(t)
	// The rotation decides who is first; each gets one mail of 9 s.
	annas, bens := 0, 0
	for _, to := range g.relay.to {
		switch {
		case strings.Contains(to, "-"+anna+"@"):
			annas++
		case strings.Contains(to, "-ben-222222@"):
			bens++
		}
	}
	if annas != 1 || bens != 1 {
		t.Fatalf("anna %d, ben %d mails", annas, bens)
	}
	for _, m := range g.relay.mails { // both mails of 9 s went out whole
		if m == "" {
			t.Error("empty mail")
		}
	}
	if n := countDue(t, g, anna); n != 3 {
		t.Errorf("anna: %d confirm mails due, want 3", n)
	}
}

// countDue counts the confirm mails of tenant still due.
func countDue(t *testing.T, g *rig, tenant string) int {
	t.Helper()
	dir := filepath.Join(g.app.StateDir, "tenants", tenant, "requests")
	es, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, e := range es {
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		var r struct {
			Data struct {
				Mails map[string]string `json:"mails"`
			} `json:"data"`
		}
		if err := json.Unmarshal(b, &r); err != nil {
			t.Fatal(err)
		}
		if r.Data.Mails["confirm"] == "due" {
			n++
		}
	}
	return n
}

// A panic while one of a tenant's mails is built raises "tenant failing"
// (once a day, without the tenant's name) and ends that mail only; the
// other tenants' mails still go out (#165, design 3.16).
func TestSendPanicFails(t *testing.T) {
	g, ben, log := sendRig(t)
	book(t, g, anna, 1)
	book(t, g, ben.Name, 1)
	g.relay.outs = []mail.Outcome{mail.Deferred, mail.Deferred} // both taken in, both still due
	g.now = g.now.Add(time.Second)
	g.runOnce(t)
	annaT := g.app.Tenants[0]
	loc := annaT.Book.Params.Loc
	annaT.Book.Params.Loc = nil // anna's mails cannot be built: a panic
	g.now = g.now.Add(time.Second)
	g.runOnce(t)
	annaT.Book.Params.Loc = loc
	l := log.String()
	if strings.Count(l, "alert tenant_failing: a panic while one of its mails was built") != 1 || strings.Contains(l, anna) {
		t.Fatalf("log:\n%s", l)
	}
	if len(g.relay.mails) != 3 || !strings.Contains(g.relay.to[2], "-"+ben.Name+"@") {
		t.Fatalf("ben's mail: %d sends, %v", len(g.relay.mails), g.relay.to)
	}
	if st := g.state(t, annaT); st.FailingMS != g.now.UnixMilli() || st.ClockMS != 0 || st.FailedMS != 0 {
		t.Errorf("anna's state: %+v", st)
	}
}

// run.json: an old one (rotation only) loads; one whose "SMTP down" marks
// are negative stops the run (fail closed, like any malformed state).
func TestRunStateFile(t *testing.T) {
	dir := t.TempDir()
	for b, ok := range map[string]bool{
		`{"next":3}`: true,
		`{"next":1,"smtp":{"fails":2,"down":true,"tries":1,"next_ms":5}}`: true,
		`{"next":-1}`:                      false,
		`{"next":0,"smtp":{"fails":-1}}`:   false,
		`{"next":0,"smtp":{"tries":-1}}`:   false,
		`{"next":0,"smtp":{"next_ms":-1}}`: false,
		`{"next":0,"smtp":[]}`:             false,
		`{`:                                false,
	} {
		if err := core.WriteRunState(dir, []byte(b)); err != nil {
			t.Fatal(err)
		}
		if _, err := readRun(dir); (err == nil) != ok || (err != nil && err.Error() != "run.json is malformed") {
			t.Errorf("%s: %v", b, err)
		}
	}
}

// The global limit wins with 100 tenants at their maximum (design 3.18):
// each tenant's own budgets (set in its settings, so the test does not
// depend on how unset ones are scaled) would allow its mail, the global
// confirm budget of 10 lets 10 go out in all, the rest waits.
func TestGlobalLimitHundredTenants(t *testing.T) {
	g := newRig(t)
	g.app.Tenants = g.app.Tenants[:1]
	g.app.Limits.ConfirmDay, g.app.Limits.TotalDay = 10, 1000
	for i := 1; i < 100; i++ {
		g.addTenant(fmt.Sprintf("t%03d-aaaaaa", i))
	}
	for _, tn := range g.app.Tenants {
		tn.Settings.ConfirmMailsDay, tn.Settings.MailsDay = 4, 12
	}
	g.run(t)
	for _, tn := range g.app.Tenants {
		book(t, g, tn.Name, 1)
	}
	for range 3 { // intake in the first run; then the budgets hold run after run
		// 100 tenants take real time: the domain checks run on the real
		// clock, so the run's clock must not lag behind it.
		g.now = time.Now().UTC()
		g.runOnce(t)
	}
	if n := len(g.relay.mails); n != 10 {
		t.Fatalf("%d confirm mails sent, want 10", n)
	}
	due := 0
	for _, tn := range g.app.Tenants {
		due += countDue(t, g, tn.Name)
	}
	if due != 90 {
		t.Errorf("%d confirm mails waiting, want 90", due)
	}
}

// countDNS counts the domain checks.
type countDNS struct {
	dns
	n int
}

func (d *countDNS) LookupMX(ctx context.Context, name string) ([]*net.MX, error) {
	d.n++
	return d.dns.LookupMX(ctx, name)
}

// While "SMTP down" blocks, no tenant's share starts: no domain checks
// either (a time-out there would count against the request).
func TestSMTPDownNoDNS(t *testing.T) {
	g, _, _ := sendRig(t)
	book(t, g, anna, 1)
	book(t, g, "ben-222222", 1)
	d := &countDNS{}
	g.app.DNS = d
	g.relay.outs, g.relay.errs = []mail.Outcome{mail.Retry}, []error{&textproto.Error{Code: 554, Msg: "no"}}
	g.now = g.now.Add(time.Second)
	g.runOnce(t) // on at the first send
	n := d.n
	g.now = g.now.Add(time.Second)
	g.runOnce(t)
	if d.n != n || len(g.relay.mails) != 1 {
		t.Errorf("blocked run: %d domain checks, %d sends", d.n-n, len(g.relay.mails))
	}
}

// The count is required: without it a run does nothing.
func TestSMTPDownAfterRequired(t *testing.T) {
	g, _, _ := sendRig(t)
	g.app.SMTPDownAfter = 0
	if _, err := g.app.Run(context.Background()); err == nil || !strings.Contains(err.Error(), "SMTP down count must be set") {
		t.Errorf("run without the count: %v", err)
	}
}

// While "SMTP down" is on, a test mail that a working relay puts off or
// refuses (4xx or 5xx to RCPT TO or the end of DATA, which guests can
// cause) grows no back-off: the next due mail is the test, in the same
// run, and an accepted one turns it off (a2, #172 round 1).
func TestSMTPDownGuestAnswers(t *testing.T) {
	g, _, log := sendRig(t)
	book(t, g, anna, 3)
	g.relay.outs, g.relay.errs = []mail.Outcome{mail.Retry}, []error{&textproto.Error{Code: 554, Msg: "no"}}
	g.now = g.now.Add(time.Second)
	g.runOnce(t)
	before := smtpOf(t, g)
	g.relay.outs = []mail.Outcome{mail.Deferred, mail.Failed}
	g.now = g.now.Add(61 * time.Second)
	g.runOnce(t)
	if len(g.relay.mails) != 4 || !strings.Contains(log.String(), "smtp down: over") {
		t.Fatalf("%d sends\n%s", len(g.relay.mails), log)
	}
	if before.Tries != 1 || smtpOf(t, g) != (smtpState{}) {
		t.Errorf("before %+v, after %+v", before, smtpOf(t, g))
	}
}

// A back-off of "SMTP down" that ends more than 30 minutes from now (the
// clock was set back) ends now.
func TestSMTPDownClockBack(t *testing.T) {
	now := time.UnixMilli(5_000_000_000)
	w := &watch{st: &smtpState{Down: true, Tries: 3, NextMS: now.Add(72 * time.Hour).UnixMilli()}, after: 3}
	if w.Blocked(now) {
		t.Error("blocked by a back-off 3 days ahead")
	}
	w.st.NextMS = now.Add(mail.MaxBackoff).UnixMilli()
	if !w.Blocked(now) {
		t.Error("a back-off of 30 minutes does not block")
	}
}

// Marks in core.json later than now (a clock set back, the step
// accepted) stop neither the slot refresh nor an alert, and the failure
// marks start now.
func TestStateMarksAhead(t *testing.T) {
	g, _, _ := turnsRig(t)
	annaT := g.app.Tenants[0]
	ahead := g.now.Add(72 * time.Hour).UnixMilli()
	if err := g.app.saveState(annaT, &tenantState{Slots: g.state(t, annaT).Slots, RefreshedMS: ahead, WaitMS: ahead,
		FailedMS: ahead, ClockMS: ahead, FailingMS: ahead}); err != nil {
		t.Fatal(err)
	}
	st := g.state(t, annaT)
	now := g.now.UnixMilli()
	if st.RefreshedMS != 0 || st.WaitMS != 0 || st.FailingMS != 0 || st.FailedMS != now || st.ClockMS != now {
		t.Errorf("%+v", st)
	}
	g.now = g.now.Add(time.Second)
	if rep := g.runOnce(t); rep.Turns != 2 {
		t.Errorf("turns %d: the refresh is not due", rep.Turns)
	}
}
