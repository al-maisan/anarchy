// SPDX-License-Identifier: AGPL-3.0-or-later

package mail

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"os"
	"syscall"
	"testing"
	"time"
)

// TestSandboxNoUnix runs only inside anarchy-core's address-family filter
// (scripts/check-examples.sh starts it with RestrictAddressFamilies=AF_INET
// AF_INET6, design 3.12): core's network paths, the pure-Go resolver, TCP,
// the system roots and stdout, work without AF_UNIX.
func TestSandboxNoUnix(t *testing.T) {
	if os.Getenv("ANARCHY_SANDBOX_PROBE") != "1" {
		t.Skip("only under the sandbox probe")
	}
	// The filter must be on, or the probe proves nothing.
	if _, err := net.Dial("unix", "/nonexistent"); !errors.Is(err, syscall.EAFNOSUPPORT) {
		t.Fatalf("AF_UNIX is not blocked: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := net.DefaultResolver.LookupHost(ctx, "localhost"); err != nil {
		t.Fatalf("resolver: %v", err)
	}
	// A real query to the configured resolvers: "invalid." is never a
	// name (RFC 6761), so only a clean "no such name" counts.
	if _, err := net.DefaultResolver.LookupMX(ctx, "invalid."); !notFound(err) {
		t.Fatalf("DNS query: want no such name, got %v", err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	c, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("tcp: %v", err)
	}
	c.Close()
	if _, err := x509.SystemCertPool(); err != nil {
		t.Fatalf("system roots: %v", err)
	}
	if _, err := fmt.Fprintln(os.Stdout, "sandbox probe: stdout works"); err != nil {
		t.Fatalf("stdout: %v", err)
	}
}
