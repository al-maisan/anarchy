// SPDX-License-Identifier: AGPL-3.0-or-later

package api

import (
	"net"
	"testing"
	"time"
)

// At most n connections are accepted at once; the next one is accepted
// only after one of them is closed (closing twice frees one slot only).
func TestLimitListener(t *testing.T) {
	raw, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	l := LimitListener(raw, 2)
	defer l.Close()
	got := make(chan net.Conn, 4)
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			got <- c
		}
	}()
	for i := 0; i < 4; i++ {
		c, err := net.Dial("tcp", raw.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
	}
	accept := func() net.Conn {
		select {
		case c := <-got:
			return c
		case <-time.After(time.Second):
			return nil
		}
	}
	a, b := accept(), accept()
	if a == nil || b == nil {
		t.Fatal("the first two were not accepted")
	}
	select {
	case <-got:
		t.Fatal("a third connection was accepted while two are open")
	case <-time.After(200 * time.Millisecond):
	}
	a.Close()
	a.Close() // a second close frees nothing more
	if accept() == nil {
		t.Fatal("no connection accepted after one closed")
	}
	select {
	case <-got:
		t.Fatal("a double close freed two slots")
	case <-time.After(200 * time.Millisecond):
	}
	b.Close()
	if accept() == nil {
		t.Fatal("the fourth was not accepted")
	}
}
