// SPDX-License-Identifier: AGPL-3.0-or-later

// Package api is anarchy-api's public side (design 3.4): the routes under
// /api/<name>/ that the booking pages call. It decides nothing that
// matters: it checks forms, proof of work and limits, and turns accepted
// requests into inbox entries for anarchy-core. All its state is in memory
// (the sync store and the proof-of-work state), each part capped.
//
// It holds no CalDAV, SMTP or config code: a test checks the package's
// dependencies.
package api

import (
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/al-maisan/anarchy/internal/request"
	"github.com/al-maisan/anarchy/internal/slotenc"
	"github.com/al-maisan/anarchy/internal/syncapi"
)

// Times of design 3.9.
const (
	staleAfter        = 15 * time.Minute  // slots older than this: 503
	backPressure      = 120 * time.Second // no pull for this long: POST answers 503
	repeatTTL         = 10 * time.Minute  // a token (and slot) seen again in this time is dropped
	repeatMax         = 400               // per tenant; full: 503 for that page, never a silent drop
	hardRate          = replayPerTen / 10 // challenges per tenant per minute that raise the difficulty (easy ones alone fill at most half the replay cache)
	maxInFlight       = 32                // requests handled at once; more: 503 (design 3.15)
	maxInFlightTenant = 4                 // of those, per tenant (design 3.18)
)

// securityHeaders go on every answer of the public API, also on the
// pre-check's refusals (design 3.15); the proxy sets them again.
var securityHeaders = [][2]string{
	{"Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'"},
	{"X-Content-Type-Options", "nosniff"},
	{"X-Frame-Options", "DENY"},
	{"Referrer-Policy", "no-referrer"},
	{"Permissions-Policy", "accelerometer=(), camera=(), display-capture=(), geolocation=(), gyroscope=(), hid=(), magnetometer=(), microphone=(), midi=(), payment=(), publickey-credentials-get=(), screen-wake-lock=(), serial=(), usb=(), xr-spatial-tracking=()"},
	{"Cross-Origin-Opener-Policy", "same-origin"},
	{"Cross-Origin-Resource-Policy", "same-origin"},
}

// Server is the public API.
type Server struct {
	store  *syncapi.Store
	pow    *pow
	now    func() time.Time
	reject func(kind string) // told every rejection's kind (design 3.15); never input
	busy   chan struct{}     // in-flight requests

	mu      sync.Mutex
	views   map[*syncapi.Public]*view       // parsed tenant data, by push
	repeats map[string]map[string]time.Time // tenant → link token (+ slot) → when first seen
	rate    map[string][]time.Time          // challenges per tenant, last minute
	flight  map[string]int                  // in-flight requests per known tenant
	rates   *limiter                        // rate limits of the POST routes
}

// view is a tenant's data push, parsed once.
type view struct {
	slots  slotenc.Encoded
	config json.RawMessage
	limits *syncapi.Limits // api-only (design 3.12): never served
}

// NewServer serves the public API from store; reject (may be nil) is told
// the kind of every refused request.
func NewServer(store *syncapi.Store, reject func(kind string)) (*Server, error) {
	p, err := newPoW(time.Now)
	if err != nil {
		return nil, err
	}
	l, err := newLimiter()
	if err != nil {
		return nil, err
	}
	if reject == nil {
		reject = func(string) {}
	}
	return &Server{store: store, pow: p, now: time.Now, reject: reject, busy: make(chan struct{}, maxInFlight), rates: l,
		views: map[*syncapi.Public]*view{}, repeats: map[string]map[string]time.Time{}, rate: map[string][]time.Time{}, flight: map[string]int{}}, nil
}

var (
	pathRe = regexp.MustCompile(`^/api/([a-z0-9-]{3,30})/(slots|config|challenge/(?:book|confirm|cancel|reschedule|nomail)|book|confirm|cancel|reschedule|nomail)$`)
)

func reply(w http.ResponseWriter, code int, v any) {
	h := w.Header()
	for _, kv := range securityHeaders {
		h.Set(kv[0], kv[1])
	}
	h.Set("Content-Type", "application/json; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v) // the client is gone: nobody left to tell
}

// fail answers with a fixed error code (design 3.15); never input.
func fail(w http.ResponseWriter, code int, e string) {
	if code == http.StatusServiceUnavailable || code == http.StatusTooManyRequests {
		w.Header().Set("Retry-After", "60")
	}
	reply(w, code, map[string]string{"error": e})
}

// refuse answers a refused request and counts its kind.
func (s *Server) refuse(w http.ResponseWriter, code int, e, kind string) {
	s.reject(kind)
	fail(w, code, e)
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	select {
	case s.busy <- struct{}{}:
		defer func() { <-s.busy }()
	default:
		s.refuse(w, http.StatusServiceUnavailable, "busy", "in_flight")
		return
	}
	// A handler writes its answer last, so after a panic nothing has been
	// written yet and the 500 below is the whole answer.
	defer func() {
		if v := recover(); v != nil {
			s.refuse(w, http.StatusInternalServerError, "internal", "panic")
		}
	}()
	s.serve(w, r)
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	if r.ProtoMajor != 1 || r.ProtoMinor != 1 || r.Method == http.MethodConnect || len(r.RequestURI) > MaxTarget {
		s.refuse(w, http.StatusBadRequest, "bad_request", "smuggling")
		return
	}
	if host, ok := s.store.Host(); ok && !strings.EqualFold(r.Host, host) {
		s.refuse(w, http.StatusMisdirectedRequest, "misdirected", "host")
		return
	}
	if r.URL.RawQuery != "" || r.URL.ForceQuery {
		s.refuse(w, http.StatusBadRequest, "bad_request", "query")
		return
	}
	if r.RequestURI != r.URL.Path || strings.Contains(r.URL.Path, "//") || strings.Contains(r.URL.Path, "/.") {
		s.refuse(w, http.StatusBadRequest, "bad_request", "path")
		return
	}
	m := pathRe.FindStringSubmatch(r.URL.Path)
	if m == nil {
		s.refuse(w, http.StatusNotFound, "not_found", "path")
		return
	}
	name, route := m[1], m[2]
	method := http.MethodPost
	if route == "slots" || route == "config" || strings.HasPrefix(route, "challenge/") {
		method = http.MethodGet
	}
	if r.Method != method {
		w.Header().Set("Allow", method)
		s.refuse(w, http.StatusMethodNotAllowed, "method", "method")
		return
	}
	// Before core's first push nothing is known: 503 for every name, so a
	// restart does not look like "no such page" (design 3.4).
	if !s.store.Ready() {
		fail(w, http.StatusServiceUnavailable, "busy")
		return
	}
	state, pub, ok := s.store.Tenant(name)
	if !ok {
		s.refuse(w, http.StatusNotFound, "not_found", "name") // counted, never logged with the name
		return
	}
	// The per-tenant slot is taken only for a known tenant, so the map is
	// bounded by the tenants; the defer frees it after a panic too.
	if !s.takeFlight(name) {
		s.refuse(w, http.StatusServiceUnavailable, "busy", "in_flight")
		return
	}
	defer s.freeFlight(name)
	switch {
	case route == "slots":
		s.slots(w, name, state, pub)
	case route == "config":
		v := s.view(pub)
		if v == nil {
			fail(w, http.StatusServiceUnavailable, "busy")
			return
		}
		reply(w, http.StatusOK, v.config)
	case strings.HasPrefix(route, "challenge/"):
		c, err := s.pow.challenge(name, strings.TrimPrefix(route, "challenge/"), s.countChallenge(name))
		if err != nil {
			fail(w, http.StatusServiceUnavailable, "busy")
			return
		}
		reply(w, http.StatusOK, c)
	default:
		s.post(w, r, name, route, state, pub)
	}
}

// takeFlight takes one of the tenant's maxInFlightTenant request slots
// (design 3.18); false when they are all in use.
func (s *Server) takeFlight(tenant string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.flight[tenant] >= maxInFlightTenant {
		return false
	}
	s.flight[tenant]++
	return true
}

func (s *Server) freeFlight(tenant string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.flight[tenant]--; s.flight[tenant] <= 0 {
		delete(s.flight, tenant)
	}
}

// pruneGone drops the per-tenant data of tenants that are no longer in
// the tenant set, so it stays bounded by the tenants (the caller holds
// s.mu; it runs when a tenant gets new data).
func (s *Server) pruneGone() {
	gone := func(name string) bool { _, _, ok := s.store.Tenant(name); return !ok }
	for k := range s.views {
		if gone(k.Name) {
			delete(s.views, k)
		}
	}
	for n := range s.repeats {
		if gone(n) {
			delete(s.repeats, n)
		}
	}
	for n := range s.rate {
		if gone(n) {
			delete(s.rate, n)
		}
	}
}

// countChallenge records a challenge for the tenant and reports whether
// its rate is high (then the challenge is harder, design 3.4).
func (s *Server) countChallenge(tenant string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	kept := s.rate[tenant][:0]
	for _, t := range s.rate[tenant] {
		if now.Sub(t) < time.Minute {
			kept = append(kept, t)
		}
	}
	if len(kept) < 4*hardRate { // a fixed cap per tenant
		kept = append(kept, now)
	}
	if _, ok := s.rate[tenant]; !ok {
		s.pruneGone()
	}
	s.rate[tenant] = kept
	return len(kept) > hardRate
}

// view parses a tenant's data push once: {"slots": <encoded>, "config": {…}}.
func (s *Server) view(pub *syncapi.Public) *view {
	if pub == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if v, ok := s.views[pub]; ok {
		return v
	}
	var d struct {
		Slots  slotenc.Encoded `json:"slots"`
		Config json.RawMessage `json:"config"`
	}
	if json.Unmarshal(pub.Data, &d) != nil || len(d.Config) < 2 || d.Config[0] != '{' {
		return nil
	}
	if _, err := d.Slots.Expand(); err != nil {
		return nil
	}
	lim, err := syncapi.ParseLimits(pub.Limits)
	if err != nil {
		return nil // the push check refused it already; fail closed anyway
	}
	for k := range s.views { // one view per tenant is enough
		if k.Name == pub.Name {
			delete(s.views, k)
		}
	}
	s.pruneGone()
	v := &view{slots: d.Slots, config: d.Config, limits: lim}
	s.views[pub] = v
	return v
}

// stale reports whether a tenant's slots are older than staleAfter by
// core's clock (the last core_time plus monotonic time, design 3.9).
func (s *Server) stale(state syncapi.TenantState) bool {
	coreNow, _, ok := s.store.CoreNow(s.now())
	return !ok || state.GeneratedAt <= 0 || time.Duration(coreNow-state.GeneratedAt)*time.Millisecond > staleAfter
}

func (s *Server) slots(w http.ResponseWriter, name string, st syncapi.TenantState, pub *syncapi.Public) {
	v := s.view(pub)
	if v == nil || s.stale(st) {
		fail(w, http.StatusServiceUnavailable, "busy")
		return
	}
	if !syncapi.Moves(st.Paused) { // paused for a reason that also stops moves (design 3.18)
		fail(w, http.StatusServiceUnavailable, "busy")
		return
	}
	reply(w, http.StatusOK, map[string]any{"slots": v.slots, "new_bookings": len(st.Paused) == 0})
}

// post handles book and the link routes.
func (s *Server) post(w http.ResponseWriter, r *http.Request, name, route string, st syncapi.TenantState, pub *syncapi.Public) {
	if ct, params, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || ct != "application/json" ||
		(len(params) > 1 || (len(params) == 1 && !strings.EqualFold(params["charset"], "utf-8"))) {
		s.refuse(w, http.StatusUnsupportedMediaType, "unsupported_type", "content_type")
		return
	}
	if len(r.TransferEncoding) > 0 || r.ContentLength < 0 {
		s.refuse(w, http.StatusLengthRequired, "length_required", "length")
		return
	}
	if r.ContentLength > request.MaxBody {
		s.refuse(w, http.StatusRequestEntityTooLarge, "too_large", "size")
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, request.MaxBody+1))
	if err != nil || len(body) > request.MaxBody {
		s.refuse(w, http.StatusRequestEntityTooLarge, "too_large", "size")
		return
	}
	// Back-pressure: only acknowledge while core is collecting (design 3.9).
	if since, ok := s.store.SincePull(s.now()); !ok || since > backPressure {
		fail(w, http.StatusServiceUnavailable, "busy")
		return
	}
	nonce, err := syncapi.NewNonce()
	if err != nil {
		fail(w, http.StatusServiceUnavailable, "busy")
		return
	}
	e := &syncapi.Entry{Type: route, Tenant: name, Nonce: nonce}
	if route == "book" {
		b, err := request.DecodeBook(body)
		if err != nil {
			s.refuse(w, http.StatusBadRequest, "bad_request", bodyKind(err))
			return
		}
		v := s.view(pub)
		if len(st.Paused) > 0 || v == nil || s.stale(st) {
			fail(w, http.StatusServiceUnavailable, "busy")
			return
		}
		if !v.slots.Has(b.Slot) {
			s.refuse(w, http.StatusBadRequest, "bad_request", "field")
			return
		}
		if !s.limitIP(w, r, v.limits) || !s.proof(w, b.Altcha, name, route, v.limits) {
			return
		}
		e.ID, e.Slot, e.Name, e.Email, e.Note = b.ID, b.Slot, b.Name, b.Email, b.Note
		s.enqueue(w, e)
		return
	}
	l, err := request.DecodeLink(request.Route(route), body)
	if err != nil {
		s.refuse(w, http.StatusBadRequest, "bad_request", bodyKind(err))
		return
	}
	v := s.view(pub)
	if v == nil || (route == "reschedule" && !syncapi.Moves(st.Paused)) {
		fail(w, http.StatusServiceUnavailable, "busy") // reschedule: as the slots of this page (design 3.18)
		return
	}
	if route == "reschedule" && !v.slots.Has(l.Slot) {
		s.refuse(w, http.StatusBadRequest, "bad_request", "field")
		return
	}
	if !s.limitIP(w, r, v.limits) || !s.proof(w, l.Altcha, name, route, v.limits) {
		return
	}
	// No oracle (design 3.15): from here every link answers 202. Unknown IDs
	// and repeats are dropped before anything is counted (design 3.13).
	e.Token, e.Slot = l.Token, l.Slot
	if route != "nomail" && !s.store.Known(name, l.Token[:36]) {
		reply(w, http.StatusAccepted, map[string]string{"status": "accepted"})
		return
	}
	key := route + " " + l.Token + " " + l.Slot
	switch s.repeated(name, key) {
	case repeatSeen:
		reply(w, http.StatusAccepted, map[string]string{"status": "accepted"})
		return
	case repeatFull:
		fail(w, http.StatusServiceUnavailable, "busy")
		return
	}
	// The key counts as seen only once the entry is held (design 3.9): if it
	// is not, a retry must get through. Two equal requests at the same time
	// may both be held; core drops the second.
	if s.enqueue(w, e) {
		s.remember(name, key)
	}
}

// proof checks the proof of work, then takes the page's rate tokens
// (design 3.4: after a valid proof, so junk cannot use them up); it
// answers when it refuses. A request past the page's rate gives its
// challenge back as failed (no replay-cache place).
func (s *Server) proof(w http.ResponseWriter, payload, name, route string, lim *syncapi.Limits) bool {
	switch sv, err := s.pow.verify(payload, name, route); {
	case err == nil:
		if !s.limitPage(w, name, route, lim) {
			s.pow.unsolve(sv)
			return false
		}
		return true
	case errors.Is(err, errReplayFull):
		fail(w, http.StatusServiceUnavailable, "busy")
	default:
		s.refuse(w, http.StatusBadRequest, "bad_request", "proof")
	}
	return false
}

// bodyKind sorts a refused body into "json" (its shape) or "field" (a
// field rule after decoding) for the rejection counters.
func bodyKind(err error) string {
	if e, ok := errors.AsType[*request.Error](err); ok && e.Field != "" && e.Rule != "duplicate key" && e.Rule != "not a string" && e.Rule != "missing" {
		return "field"
	}
	return "json"
}

// Results of repeated.
const (
	repeatNew = iota
	repeatSeen
	repeatFull
)

// remember records key in the tenant's repeat filter; call it only once
// the request is held (design 3.9), so a request that was not held is
// never taken for a repeat.
func (s *Server) remember(tenant, key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if m := s.repeats[tenant]; m != nil {
		m[key] = s.now()
	}
}

// repeated looks key up in the tenant's repeat filter (it does not record
// it: remember does, after the request is held). A full filter is repeatFull (the page answers 503): it never turns new
// requests into silent drops, and one page cannot fill another's.
func (s *Server) repeated(tenant, key string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	m := s.repeats[tenant]
	if m == nil {
		s.pruneGone()
		m = map[string]time.Time{}
		s.repeats[tenant] = m
	}
	if t, ok := m[key]; ok && now.Sub(t) < repeatTTL {
		return repeatSeen
	}
	if len(m) >= repeatMax {
		for k, t := range m {
			if now.Sub(t) >= repeatTTL {
				delete(m, k)
			}
		}
		if len(m) >= repeatMax {
			return repeatFull
		}
	}
	return repeatNew
}

// enqueue holds the entry and answers; it reports whether it was held.
func (s *Server) enqueue(w http.ResponseWriter, e *syncapi.Entry) bool {
	switch err := s.store.Add(e); {
	case err == nil:
		reply(w, http.StatusAccepted, map[string]string{"status": "accepted"})
		return true
	case errors.Is(err, syncapi.ErrBacklogFull), errors.Is(err, syncapi.ErrUnknownTenant):
		fail(w, http.StatusServiceUnavailable, "busy")
	default:
		fail(w, http.StatusBadRequest, "bad_request")
	}
	return false
}
