// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"net/http"
	"testing"
	"time"
)

// TestHTTPServerLimits: the time and header limits of design 3.15 (slow
// clients, slowloris) are set on both of anarchy-api's servers.
func TestHTTPServerLimits(t *testing.T) {
	s := newHTTPServer(http.NotFoundHandler())
	if s.ReadHeaderTimeout != 5*time.Second || s.ReadTimeout != 10*time.Second || s.WriteTimeout != 10*time.Second ||
		s.IdleTimeout != 30*time.Second || s.MaxHeaderBytes != 8<<10 {
		t.Errorf("limits %+v", s)
	}
}
