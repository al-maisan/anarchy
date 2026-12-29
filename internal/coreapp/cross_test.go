// SPDX-License-Identifier: AGPL-3.0-or-later

package coreapp

import (
	"strings"
	"testing"
	"time"

	"github.com/al-maisan/anarchy/internal/core"
	"github.com/al-maisan/anarchy/internal/keys"
	"github.com/al-maisan/anarchy/internal/syncapi"
)

// bookOn posts a book entry for tenant's first slot.
func bookOn(t *testing.T, g *rig, tenant, email string) {
	t.Helper()
	_, enc, _ := g.data(t) // the rig's tenants offer the same slots
	ids, _ := enc.Expand()
	nonce, _ := syncapi.NewNonce()
	id, _ := keys.NewRequestID()
	if err := g.api.Add(&syncapi.Entry{Type: syncapi.TypeBook, Tenant: tenant, Nonce: nonce, ID: id, Slot: ids[0], Name: "Guest", Email: email}); err != nil {
		t.Fatal(err)
	}
}

func requestsOf(t *testing.T, g *rig, tenant string) int {
	t.Helper()
	s, err := core.OpenStore(g.app.StateDir, tenant)
	if err != nil {
		t.Fatal(err)
	}
	ids, err := s.IDs()
	if err != nil {
		t.Fatal(err)
	}
	return len(ids)
}

// A's budgets and quota full while B works (design 6, "Cross-tenant"):
// anna's confirm budget is used up and her request files fill the quota,
// so her page is paused for both and takes no new request; ben's page is
// not paused, takes his guest's request and sends its confirm mail.
func TestOneTenantFullOtherWorks(t *testing.T) {
	g := newRig(t)
	g.app.Tenants = g.app.Tenants[:1]
	ben := g.addTenant("ben-222222")
	g.app.Tenants[0].Settings.ConfirmMailsDay = 1
	g.app.Quota = 2
	g.run(t)
	bookOn(t, g, anna, "a@example.net")
	g.now = g.now.Add(time.Minute)
	g.run(t)                                                                        // anna's one confirm mail of the day
	oldExpired(t, g, "6ba7b810-9dad-41d1-80b4-00c04fd430c8", g.now.Add(-time.Hour)) // anna's second file: her quota
	mails := len(g.relay.mails)
	bookOn(t, g, anna, "b@example.net")
	bookOn(t, g, ben.Name, "c@example.net")
	g.now = g.now.Add(time.Minute)
	g.run(t)
	if p := g.pausedOf(t, anna); !strings.Contains(p, "confirm_budget") || !strings.Contains(p, PauseQuota) {
		t.Errorf("anna paused %q, want confirm_budget and quota", p)
	}
	if n := requestsOf(t, g, anna); n != 2 {
		t.Errorf("anna: %d request files, want 2 (the new one dropped)", n)
	}
	if n := requestsOf(t, g, ben.Name); n != 1 {
		t.Errorf("ben: %d request files, want 1", n)
	}
	if p := g.pausedOf(t, ben.Name); p != "" {
		t.Errorf("ben paused %q", p)
	}
	if len(g.relay.mails) != mails+1 || g.relay.to[len(g.relay.to)-1] != "c@example.net" {
		t.Errorf("mails after: %v", g.relay.to[mails:])
	}
}
