// SPDX-License-Identifier: AGPL-3.0-or-later

package api

import (
	"net"
	"sync"
)

// Connection caps (design 3.15, 3.9): at most this many connections are
// open at once on each listener; further ones wait in the kernel's backlog
// until one closes. systemd's MaxConnections= does not apply to these
// sockets (it is for Accept=yes only), so the cap is here.
const (
	MaxPublicConns = 64
	MaxSyncConns   = 8
)

// LimitListener caps the open connections of l at n.
func LimitListener(l net.Listener, n int) net.Listener {
	return &limitListener{Listener: l, sem: make(chan struct{}, n)}
}

type limitListener struct {
	net.Listener
	sem chan struct{}
}

func (l *limitListener) Accept() (net.Conn, error) {
	l.sem <- struct{}{}
	c, err := l.Listener.Accept()
	if err != nil {
		<-l.sem
		return nil, err
	}
	return &limitConn{Conn: c, release: func() { <-l.sem }}, nil
}

type limitConn struct {
	net.Conn
	once    sync.Once
	release func()
}

func (c *limitConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(c.release)
	return err
}
