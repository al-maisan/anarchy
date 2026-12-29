// SPDX-License-Identifier: AGPL-3.0-or-later

package api

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/al-maisan/anarchy/internal/keys"
	"github.com/al-maisan/anarchy/internal/syncapi"
)

// A's links on B's page (design 6, "Cross-tenant"): a token of anna's
// request, made with anna's key, posted to every link route of bob's page
// gets the same 202 as anywhere (no oracle) and nothing reaches core; the
// same token on anna's page is queued. With bob's key and anna's request
// ID it is dropped too: bob does not know the ID.
func TestCrossTenantLinks(t *testing.T) {
	e := newEnv(t)
	e.push(nil, 0)
	const bobID = "2f8fad5b-d9cb-469f-a165-70867728950e"
	for n, id := range map[string]string{anna: uuid, bob: bobID} { // each page knows only its own request
		_, pub, _ := e.store.Tenant(n)
		if err := e.core.Push(context.Background(), &syncapi.Public{Kind: "tenant", Name: n, Data: pub.Data, Limits: pub.Limits, KnownIDs: []string{id}}); err != nil {
			t.Fatal(err)
		}
	}
	link := func(tenant, route, tok string) int {
		m := map[string]string{"token": tok, "altcha": e.solve(tenant, route)}
		if route == "reschedule" {
			m["slot"] = slot
		}
		b, _ := json.Marshal(m)
		code, _ := e.do("POST", "/api/"+tenant+"/"+route, ct, b)
		return code
	}
	annaKey, _ := keys.Masters{1: make([]byte, 32)}.TenantKey(1, anna)
	bobKey, _ := keys.Masters{1: make([]byte, 32)}.TenantKey(1, bob)
	for _, c := range []struct {
		route   string
		purpose keys.Purpose
	}{{"confirm", keys.Confirm}, {"cancel", keys.Cancel}, {"reschedule", keys.Reschedule}} {
		annaTok, _ := keys.Token(annaKey, uuid, c.purpose, 0)
		mixed, _ := keys.Token(bobKey, uuid, c.purpose, 0)
		for _, tok := range []string{annaTok, mixed} {
			if code := link(bob, c.route, tok); code != 202 {
				t.Errorf("%s of anna's request on bob: %d, want 202", c.route, code)
			}
		}
		if got := e.pull(); len(got) != 0 {
			t.Errorf("%s of anna's request on bob reached core: %d entries", c.route, len(got))
		}
		e.refill()
	}
	if code := link(anna, "cancel", func() string { tok, _ := keys.Token(annaKey, uuid, keys.Cancel, 0); return tok }()); code != 202 {
		t.Fatalf("on anna's own page: %d", code)
	}
	got := e.pull()
	var en syncapi.Entry
	if len(got) != 1 || json.Unmarshal(got[0].Bytes, &en) != nil || en.Tenant != anna {
		t.Errorf("anna's own link: %d entries, %+v", len(got), en)
	}
}
