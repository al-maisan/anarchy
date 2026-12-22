// SPDX-License-Identifier: AGPL-3.0-or-later

package api

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sync"
	"time"

	altcha "github.com/altcha-org/altcha-lib-go/v2"
)

// Proof of work with ALTCHA (design 3.4, 3.12): PBKDF2/SHA-256 challenges
// signed with a key made new at every start. The signed data holds the
// tenant, the route and the issue time on this process's monotonic clock,
// so a challenge is refused on another page or route, after challengeTTL,
// and after a restart. A solved challenge is remembered until it expires;
// when the replay cache is full, new solutions are refused (fail closed).

const (
	challengeTTL  = 5 * time.Minute
	powAlgorithm  = "PBKDF2/SHA-256"
	powCost       = 5000  // PBKDF2 iterations per try
	prefixNormal  = "00"  // about 256 tries in the browser
	prefixHard    = "000" // about 4,096 tries, when a tenant's rate is high
	replayPerTen  = 200   // solved challenges kept per tenant
	replayTotal   = 20000 // and in all
	maxPayloadB64 = 2048
)

// Errors of verify; the handler maps them to answers.
var (
	errPoW         = errors.New("proof of work not valid")
	errReplayFull  = errors.New("replay cache full")
	errReplayed    = errors.New("challenge already used")
	errWrongTarget = errors.New("challenge of another tenant or route")
)

type pow struct {
	key     string // HMAC key of the challenges, hex
	started time.Time
	now     func() time.Time
	mu      sync.Mutex
	used    map[string]usedEntry // challenge signature → when it expires
	perTen  map[string]int
	derive  altcha.DeriveKeyFunc // PBKDF2; a field so tests can count derivations
}

type usedEntry struct {
	tenant  string
	expires time.Duration // on the monotonic clock since start
}

func newPoW(now func() time.Time) (*pow, error) {
	k := make([]byte, 32)
	if _, err := rand.Read(k); err != nil {
		return nil, err
	}
	return &pow{key: hex.EncodeToString(k), started: now(), now: now, used: map[string]usedEntry{}, perTen: map[string]int{}, derive: altcha.DeriveKeyPBKDF2()}, nil
}

func (p *pow) elapsed() time.Duration { return p.now().Sub(p.started) }

// challenge makes a challenge for one tenant and route.
func (p *pow) challenge(tenant, route string, hard bool) (altcha.Challenge, error) {
	prefix := prefixNormal
	if hard {
		prefix = prefixHard
	}
	return altcha.CreateChallenge(altcha.CreateChallengeOptions{
		Algorithm:           powAlgorithm,
		DeriveKey:           altcha.DeriveKeyPBKDF2(),
		HMACSignatureSecret: p.key,
		Cost:                powCost,
		KeyLength:           32,
		KeyPrefix:           prefix,
		Data:                map[string]interface{}{"tenant": tenant, "route": route, "issued_ms": p.elapsed().Milliseconds()},
	})
}

// verify checks a payload (base64 of the widget's JSON) for tenant and
// route and marks its challenge as used.
func (p *pow) verify(b64, tenant, route string) error {
	if len(b64) > maxPayloadB64 {
		return errPoW
	}
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return errPoW
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	var pl altcha.Payload
	if d.Decode(&pl) != nil || d.More() {
		return errPoW
	}
	c := pl.Challenge
	// Only our own parameters: no other algorithm, cost or prefix.
	if c.Parameters.Algorithm != powAlgorithm || c.Parameters.Cost != powCost ||
		(c.Parameters.KeyPrefix != prefixNormal && c.Parameters.KeyPrefix != prefixHard) || c.Parameters.ExpiresAt != 0 {
		return errPoW
	}
	// Cheap checks first, on the data as sent (the signature is checked
	// below; a forged value only makes us refuse sooner).
	t, _ := c.Parameters.Data["tenant"].(string)
	r, _ := c.Parameters.Data["route"].(string)
	issued, ok := c.Parameters.Data["issued_ms"].(float64)
	if t != tenant || r != route {
		return errWrongTarget
	}
	now := p.elapsed()
	at := time.Duration(issued) * time.Millisecond
	if !ok || at > now || now-at > challengeTTL {
		return errPoW
	}
	// Reserve the challenge before the one key derivation: a replay, or a
	// second try on the same challenge (also with a wrong solution), is
	// refused without any derivation. A full cache refuses (fail closed).
	p.mu.Lock()
	p.sweep(now)
	if _, seen := p.used[c.Signature]; seen {
		p.mu.Unlock()
		return errReplayed
	}
	if len(p.used) >= replayTotal || p.perTen[tenant] >= replayPerTen {
		p.mu.Unlock()
		return errReplayFull
	}
	p.used[c.Signature] = usedEntry{tenant, at + challengeTTL}
	p.perTen[tenant]++
	p.mu.Unlock()

	res, err := altcha.VerifySolution(altcha.VerifySolutionOptions{
		Challenge:           c,
		Solution:            pl.Solution,
		DeriveKey:           p.derive,
		HMACSignatureSecret: p.key,
	})
	if err == nil && res.Verified {
		return nil
	}
	// A forged signature does not use up a challenge of ours: drop the
	// reservation. A valid one with a wrong solution keeps it (one try per
	// challenge).
	if res.InvalidSignature == nil || *res.InvalidSignature {
		p.mu.Lock()
		if e, ok := p.used[c.Signature]; ok {
			delete(p.used, c.Signature)
			p.perTen[e.tenant]--
		}
		p.mu.Unlock()
	}
	return errPoW
}

// sweep drops used challenges that have expired anyway; nothing is evicted
// before that (fail closed). Caller holds mu.
func (p *pow) sweep(now time.Duration) {
	for sig, e := range p.used {
		if e.expires < now {
			delete(p.used, sig)
			p.perTen[e.tenant]--
		}
	}
}
