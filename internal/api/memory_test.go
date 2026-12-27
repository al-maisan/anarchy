// SPDX-License-Identifier: AGPL-3.0-or-later

package api

import (
	"encoding/json"
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/al-maisan/anarchy/internal/keys"
	"github.com/al-maisan/anarchy/internal/slotenc"
	"github.com/al-maisan/anarchy/internal/syncapi"
)

// designTotal is the api's memory with every cap full (design 3.4: about
// 40 MB, below GOMEMLIMIT).
const designTotal = 40 << 20

// TestMemoryAllCapsFull fills every cap for 100 tenants: the largest data
// push (64 KB of slots and config, 2,000 known IDs) parsed into its view,
// both backlogs with the largest entries, the repeat filters, the
// challenge counters, the replay and failed caches, and the rate tables.
// The heap must stay below the design total.
func TestMemoryAllCapsFull(t *testing.T) {
	if testing.Short() {
		t.Skip("fills about 100 tenants")
	}
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)

	e := newEnv(t)
	names := make([]string, syncapi.MaxTenants)
	states := make([]syncapi.TenantState, syncapi.MaxTenants)
	for i := range names {
		names[i] = fmt.Sprintf("tenant-%06d", i)
		states[i] = syncapi.TenantState{Name: names[i], Paused: []string{}, GeneratedAt: time.Now().UnixMilli()}
	}
	if _, err := e.core.PushSummary(t.Context(), &syncapi.Public{Kind: "summary", CoreTime: time.Now().UnixMilli(), Host: host, Tenants: states}); err != nil {
		t.Fatal(err)
	}
	enc := slotenc.Encoded{Base: "2026-12-21T09:00Z", Len: 30}
	for i := range 8000 { // then cut to the largest that fits, leaving room for the config
		enc.Runs = append(enc.Runs, [2]int32{int32(i * 60), 1})
	}
	for b, _ := json.Marshal(enc); len(b) > syncapi.MaxPublic-1024; b, _ = json.Marshal(enc) {
		enc.Runs = enc.Runs[:len(enc.Runs)-50]
	}
	data, _ := json.Marshal(map[string]any{"slots": enc, "config": map[string]string{"title": strings.Repeat("t", 60), "display_name": strings.Repeat("d", 60)}})
	if len(data) > syncapi.MaxPublic {
		t.Fatalf("data %d bytes", len(data))
	}
	nm, _ := keys.NewNoMail(make([]byte, 32))
	long := func(n int) string { return strings.Repeat("\U0001D11E", n) } // 4 bytes each in UTF-8
	ids := make([]string, syncapi.MaxKnownIDs)                            // one list for all: the store decodes its own copy of each push
	for i := range ids {
		ids[i], _ = keys.NewRequestID()
	}
	for ti, n := range names {
		if err := e.core.Push(t.Context(), &syncapi.Public{Kind: "tenant", Name: n, Data: data, Limits: testLimits, KnownIDs: ids}); err != nil {
			t.Fatal(err)
		}
		_, pub, _ := e.store.Tenant(n)
		if e.api.view(pub) == nil {
			t.Fatal("no view")
		}
		for i := range syncapi.BacklogPerTenant {
			nonce := fmt.Sprintf("%022d", ti*1000+i)
			if err := e.store.Add(&syncapi.Entry{Type: syncapi.TypeBook, Tenant: n, Nonce: nonce, ID: ids[i], Slot: "2026-12-21T09:00Z/30",
				Name: long(100), Email: strings.Repeat("a", 64) + "@" + strings.Repeat("b", 185) + ".org", Note: long(500)}); err != nil {
				t.Fatal(err)
			}
			if err := e.store.Add(&syncapi.Entry{Type: syncapi.TypeNoMail, Tenant: n, Nonce: nonce, Token: nm.Token(fmt.Sprintf("g%d@example.org", i))}); err != nil {
				t.Fatal(err)
			}
		}
		e.api.mu.Lock()
		m := map[string]time.Time{}
		for i := range repeatMax {
			m[fmt.Sprintf("reschedule %s.%043d 2026-12-21T09:00Z/30", ids[i%len(ids)], i)] = e.now
		}
		e.api.repeats[n] = m
		e.api.rate[n] = make([]time.Time, 4*hardRate)
		for _, r := range []string{"book", "confirm", "cancel", "reschedule", "nomail"} {
			e.api.rates.allow(e.now, []want{{&e.api.rates.tenant, n + " " + r, 10}})
		}
		e.api.mu.Unlock()
	}
	e.api.mu.Lock()
	for i := range ipTable {
		e.api.rates.allow(e.now, []want{{&e.api.rates.ip, e.api.rates.hash('4', []byte(fmt.Sprint(i))), ipRate}})
	}
	e.api.mu.Unlock()
	e.api.pow.mu.Lock()
	for i := range replayTotal {
		e.api.pow.used[fmt.Sprintf("%064x", i)] = usedEntry{tenant: names[i%len(names)], expires: time.Hour}
	}
	for i := range failedTotal {
		e.api.pow.failed[fmt.Sprintf("%064x", replayTotal+i)] = time.Hour
	}
	e.api.pow.mu.Unlock()

	runtime.GC()
	runtime.ReadMemStats(&after)
	used := int64(after.HeapAlloc) - int64(before.HeapAlloc)
	t.Logf("heap with every cap full for %d tenants: %.1f MB", len(names), float64(used)/(1<<20))
	if used > designTotal {
		t.Errorf("heap %.1f MB, above the design total of %d MB", float64(used)/(1<<20), designTotal>>20)
	}
	runtime.KeepAlive(e)
}
