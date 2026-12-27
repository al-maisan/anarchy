// SPDX-License-Identifier: AGPL-3.0-or-later

package api

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"net/http"
	"net/netip"
	"time"

	"github.com/al-maisan/anarchy/internal/syncapi"
)

// Rate limits of the POST routes (design 3.15, 3.18): with trusted_proxy
// per client address over all routes and tenants, before the proof of
// work; then, after a valid proof, per tenant and route (the tenant's
// limits from core) and per route for all tenants (syncapi.GlobalRate). Each is a token bucket that
// holds one minute's worth and refills evenly. Tables have a fixed size;
// an idle bucket (full again) is dropped when room is needed, and a table
// that stays full refuses (fail closed, 429).
const (
	ipRate     = 10                               // POSTs per minute per IPv4 address or IPv6 /64
	netRate    = 30                               // per IPv6 /48, for bursts across a /48
	ipTable    = 10000                            // buckets of client addresses (salted hashes)
	routes     = 5                                // the POST routes
	tenTable   = 10 * syncapi.MaxTenants * routes // tenants that left keep theirs until full again
	ipHashSize = 16
)

type bucket struct {
	tokens float64
	at     time.Time
	rate   int // per minute, as of the last use
}

// level is the bucket's tokens at now for a rate of n per minute.
func (b *bucket) level(n int, now time.Time) float64 {
	return min(b.tokens+now.Sub(b.at).Minutes()*float64(n), float64(n))
}

// table is one set of buckets with a fixed size.
type table struct {
	m   map[string]*bucket
	max int
}

type limiter struct {
	salt   []byte // for the client address hashes; new at every start, never stored
	tenant table  // tenant + " " + route
	global table  // route
	ip     table  // salted hash of an address or of an IPv6 /48
}

func newLimiter() (*limiter, error) {
	salt := make([]byte, 32)
	if _, err := rand.Read(salt); err != nil {
		return nil, err
	}
	return &limiter{salt: salt, tenant: table{map[string]*bucket{}, tenTable},
		global: table{map[string]*bucket{}, routes}, ip: table{map[string]*bucket{}, ipTable}}, nil
}

// want is one bucket a request needs a token of.
type want struct {
	t    *table
	key  string
	rate int
}

// allow takes one token of every bucket, or none if any is empty or a
// table has no room for a new bucket (the caller holds the server's lock).
func (l *limiter) allow(now time.Time, ws []want) bool {
	need := map[*table]int{}
	keep := map[string]bool{}
	for _, w := range ws {
		keep[w.key] = true
		if w.t.m[w.key] == nil {
			need[w.t]++
		}
	}
	for t, n := range need {
		if len(t.m)+n > t.max && !t.prune(now, n, keep) {
			return false
		}
	}
	bs := make([]*bucket, len(ws))
	for i, w := range ws {
		b := w.t.m[w.key]
		if b == nil {
			b = &bucket{tokens: float64(w.rate), at: now, rate: w.rate}
			w.t.m[w.key] = b
		}
		if b.level(w.rate, now) < 1 {
			return false
		}
		bs[i] = b
	}
	for i, b := range bs {
		b.tokens, b.at, b.rate = b.level(ws[i].rate, now)-1, now, ws[i].rate
	}
	return true
}

// prune drops the buckets that are full again (as good as new), except
// those of keep, and reports whether n new ones fit now.
func (t *table) prune(now time.Time, n int, keep map[string]bool) bool {
	for k, b := range t.m {
		if !keep[k] && b.level(b.rate, now) >= float64(b.rate) {
			delete(t.m, k)
		}
	}
	return len(t.m)+n <= t.max
}

// clientKeys are the salted hashes of the client's address and, for IPv6,
// of its /48, with their rates. The header must hold exactly one address
// literal (no zone, no port); the proxy overwrites it (design 3.1).
func (l *limiter) clientKeys(r *http.Request, header string) ([]want, bool) {
	vs := r.Header.Values(header)
	if len(vs) != 1 {
		return nil, false
	}
	a, err := netip.ParseAddr(vs[0])
	if err != nil || a.Zone() != "" {
		return nil, false
	}
	a = a.Unmap()
	if a.Is4() {
		b := a.As4()
		return []want{{&l.ip, l.hash('4', b[:]), ipRate}}, true
	}
	b := a.As16()
	return []want{{&l.ip, l.hash('6', b[:8]), ipRate}, {&l.ip, l.hash('n', b[:6]), netRate}}, true
}

func (l *limiter) hash(kind byte, b []byte) string {
	h := hmac.New(sha256.New, l.salt)
	h.Write([]byte{kind})
	h.Write(b)
	return string(h.Sum(nil)[:ipHashSize])
}

// limitIP takes the client address tokens (with trusted_proxy) before
// the proof of work: a client spends only its own budget. False means it
// has answered (429, or 400 for a missing client address).
func (s *Server) limitIP(w http.ResponseWriter, r *http.Request, lim *syncapi.Limits) bool {
	if !lim.TrustedProxy {
		return true
	}
	ws, ok := s.rates.clientKeys(r, lim.ClientIPHeader)
	if !ok {
		s.refuse(w, http.StatusBadRequest, "bad_request", "header")
		return false
	}
	return s.take(w, ws)
}

// limitPage takes the tenant's and the route's global token, after a
// valid proof of work, so a page's rate costs a solved challenge per
// token (design 3.4).
func (s *Server) limitPage(w http.ResponseWriter, name, route string, lim *syncapi.Limits) bool {
	return s.take(w, []want{{&s.rates.global, route, syncapi.GlobalRate}, {&s.rates.tenant, name + " " + route, lim.Rates.Of(route)}})
}

func (s *Server) take(w http.ResponseWriter, ws []want) bool {
	s.mu.Lock()
	ok := s.rates.allow(s.now(), ws)
	s.mu.Unlock()
	if !ok {
		s.refuse(w, http.StatusTooManyRequests, "rate_limited", "rate")
	}
	return ok
}
