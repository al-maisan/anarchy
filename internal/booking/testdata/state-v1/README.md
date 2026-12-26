# Request files of state version 1

Written by the released code itself, not by hand, so they hold exactly the
fields each release wrote (`TestMigrateReleaseFiles`,
`scripts/cli-sandbox-test.sh`):

| File | Release | State |
|---|---|---|
| `v0.1.0-confirm_sent.json` | v0.1.0 | confirm mail sent |
| `v0.1.0-booked.json` | v0.1.0 | booked, mails sent |
| `v0.1.0-cancelled.json` | v0.1.0 | cancelled by the guest |
| `v0.2.0-booked-moved.json` | v0.2.0 | booked after a guest move |
| `v0.2.0-rescheduling-cancel_pending.json` | v0.2.0 | host move under way (CalDAV down), guest cancel pending |

To make them again, check out the tag in a worktree, add this test as
`internal/booking/zz_fixture_test.go` and run
`FIXTURE_OUT=<dir> go test ./internal/booking -run TestZZFixtures -count=1`.
For v0.1.0 keep only the first three cases (it has no moves).

```go
package booking

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/al-maisan/anarchy/internal/keys"
)

func TestZZFixtures(t *testing.T) {
	out := os.Getenv("FIXTURE_OUT")
	if out == "" {
		t.Skip()
	}
	g, c := moveRig(t) // v0.1.0: g := newRig(t)
	save := func(name string, r *req) {
		b, err := os.ReadFile(filepath.Join(g.dir, "tenants", "anna-k7q2x9", "requests", r.ID+".json"))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(out, name+".json"), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// v0.1.0
	g.newReq(t, "sent@example.net")
	g.send(t, g.outbox(t, &fakeRelay{}, fakeDNS{}))
	save("v0.1.0-confirm_sent", g.byEmail(t, "sent@example.net"))
	save("v0.1.0-booked", g.booked(t, "booked@example.net", slotA))
	x := g.booked(t, "cancel@example.net", "2027-01-05T11:00Z/30")
	g.turn(t, g.cancelEntry(t, x, keys.Cancel))
	save("v0.1.0-cancelled", g.byEmail(t, "cancel@example.net"))
	// v0.2.0
	m := g.booked(t, "moved@example.net", "2027-01-05T10:00Z/30")
	g.turn(t, g.moveEntry(t, m, keys.Reschedule, 0, slotB))
	save("v0.2.0-booked-moved", g.byEmail(t, "moved@example.net"))
	r := g.booked(t, "moving@example.net", slotC)
	c.putErrs = []error{errors.New("500")}
	c.hook = func() { g.cal.getDown = true }
	g.turn(t, g.moveEntry(t, r, keys.HostReschedule, 0, "2027-01-05T15:00Z/30"))
	c.hook = nil
	g.turn(t, g.cancelEntry(t, r, keys.Cancel))
	save("v0.2.0-rescheduling-cancel_pending", g.byEmail(t, "moving@example.net"))
}
