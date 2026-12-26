// SPDX-License-Identifier: AGPL-3.0-or-later

package mail

import (
	"context"
	"errors"
	"net"
	"sync"
	"time"
)

// Limits of the domain check in one send phase (design 3.12).
const (
	DNSWorkers = 4
	DNSBudget  = 8 * time.Second
	dnsPerName = 3 * time.Second
)

// DomainResult is the domain check of one guest address (design 3.5 step 2).
type DomainResult int

const (
	DomainOK      DomainResult = iota // an MX, or else an A/AAAA record
	DomainNone                        // "no such name": the request is skipped
	DomainRetry                       // a time-out or another error: tried again on a later run
	DomainSkipped                     // not checked: the caller's budget ran out first (no try)
)

// Resolver is what the check needs (net.Resolver has it).
type Resolver interface {
	LookupMX(ctx context.Context, name string) ([]*net.MX, error)
	LookupHost(ctx context.Context, host string) ([]string, error)
}

func notFound(err error) bool {
	de, ok := errors.AsType[*net.DNSError](err)
	return ok && de.IsNotFound
}

func checkOne(ctx context.Context, r Resolver, domain string) DomainResult {
	ctx, cancel := context.WithTimeout(ctx, dnsPerName)
	defer cancel()
	mx, err := r.LookupMX(ctx, domain)
	if err == nil && len(mx) > 0 && !(len(mx) == 1 && mx[0].Host == ".") {
		return DomainOK
	}
	if err == nil && len(mx) == 1 && mx[0].Host == "." {
		return DomainNone // a null MX (RFC 7505): the domain takes no mail
	}
	if err != nil && !notFound(err) {
		return DomainRetry
	}
	hosts, err := r.LookupHost(ctx, domain)
	switch {
	case err == nil && len(hosts) > 0:
		return DomainOK
	case err != nil && !notFound(err):
		return DomainRetry
	}
	return DomainNone
}

// CheckDomains checks each domain once, with at most DNSWorkers lookups at
// a time and DNSBudget (or ctx's deadline, if sooner) in all; a domain not
// reached, or cut, by that budget is DomainSkipped.
func CheckDomains(ctx context.Context, r Resolver, domains []string) map[string]DomainResult {
	out := make(map[string]DomainResult, len(domains))
	var mu sync.Mutex
	ctx, cancel := context.WithTimeout(ctx, DNSBudget)
	defer cancel()
	jobs := make(chan string)
	var wg sync.WaitGroup
	for i := 0; i < DNSWorkers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for d := range jobs {
				res := DomainSkipped
				if ctx.Err() == nil {
					res = checkOne(ctx, r, d)
				}
				if res == DomainRetry && ctx.Err() != nil {
					res = DomainSkipped // cut by the budget, not by the name's own time-out
				}
				mu.Lock()
				out[d] = res
				mu.Unlock()
			}
		}()
	}
	seen := map[string]bool{}
	for _, d := range domains {
		if !seen[d] {
			seen[d] = true
			jobs <- d
		}
	}
	close(jobs)
	wg.Wait()
	return out
}
