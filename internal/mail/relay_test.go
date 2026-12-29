// SPDX-License-Identifier: AGPL-3.0-or-later

package mail

import (
	"errors"
	"fmt"
	"net/textproto"
	"testing"
	"time"
)

// RelayRefused finds a 5xx through the wrapping of Send's errors; a 4xx,
// a 5xx to MAIL FROM, another error, none, or the outcome Failed is no
// refusal of the relay.
func TestRelayRefused(t *testing.T) {
	for err, want := range map[error]bool{
		fmt.Errorf("smtp: auth: %w", &textproto.Error{Code: 535}):                     true,
		&textproto.Error{Code: 500}:                                                   true,
		fmt.Errorf("smtp: ehlo: %w", &textproto.Error{Code: 451}):                     false,
		fmt.Errorf("smtp: mail from: %w: %w", errSender, &textproto.Error{Code: 553}): false,
		&textproto.Error{Code: 499}:                                                   false,
		errors.New("smtp: connect: refused"):                                          false,
		nil:                                                                           false,
	} {
		if RelayRefused(Retry, err) != want || RelayRefused(Failed, err) {
			t.Errorf("%v: %v", err, !want)
		}
	}
}

// A back-off runs until its end, but never longer than MaxBackoff from now
// (a clock set back).
func TestWaiting(t *testing.T) {
	now := time.UnixMilli(1_000_000_000)
	for d, want := range map[time.Duration]bool{
		-time.Second: false, 0: false, time.Millisecond: true, MaxBackoff: true,
		MaxBackoff + time.Millisecond: false, 72 * time.Hour: false,
	} {
		if Waiting(now, now.Add(d).UnixMilli()) != want {
			t.Errorf("%v ahead: %v", d, !want)
		}
	}
}
