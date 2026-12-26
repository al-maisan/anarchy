// SPDX-License-Identifier: AGPL-3.0-or-later

package api

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"syscall"
)

// Listeners takes the sockets systemd handed over (LISTEN_PID, LISTEN_FDS,
// LISTEN_FDNAMES, from file descriptor 3 on) and returns them by name.
// anarchy-api needs exactly "public" (the proxy's unix socket) and "sync"
// (core's loopback port); anything else, or one of them missing, is an
// error, so the service stops instead of running half-wired (design 3.9).
func Listeners(getenv func(string) string) (public, sync net.Listener, err error) {
	if pid, _ := strconv.Atoi(getenv("LISTEN_PID")); pid != os.Getpid() { // no number gives 0, never our pid
		return nil, nil, errors.New("listeners: not started by systemd socket activation for this process")
	}
	n, err := strconv.Atoi(getenv("LISTEN_FDS"))
	if err != nil || n < 1 || n > 8 {
		return nil, nil, errors.New("listeners: bad LISTEN_FDS")
	}
	names := strings.Split(getenv("LISTEN_FDNAMES"), ":")
	if len(names) != n {
		return nil, nil, errors.New("listeners: LISTEN_FDNAMES does not fit LISTEN_FDS")
	}
	got := map[string]net.Listener{}
	for i, name := range names {
		fd := 3 + i
		syscall.CloseOnExec(fd)
		if name != "public" && name != "sync" {
			return nil, nil, fmt.Errorf("listeners: unexpected socket %q", name)
		}
		if got[name] != nil {
			return nil, nil, fmt.Errorf("listeners: socket %q twice", name)
		}
		f := os.NewFile(uintptr(fd), name)
		l, err := net.FileListener(f)
		_ = f.Close() // FileListener works on its own copy of the descriptor
		if err != nil {
			return nil, nil, fmt.Errorf("listeners: socket %q: %w", name, err)
		}
		got[name] = l
	}
	if got["public"] == nil || got["sync"] == nil {
		return nil, nil, errors.New("listeners: need both \"public\" and \"sync\"")
	}
	return got["public"], got["sync"], nil
}

// ReadSyncKey reads anarchy-api's only credential, sync.key, from the
// systemd credential directory: exactly 32 bytes, not a symlink. The api
// reads no config file and no other credential (design 2, 3.4).
func ReadSyncKey(dir string) ([]byte, error) {
	f, err := os.OpenFile(dir+"/sync.key", os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("sync.key: %w", err)
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		return nil, errors.New("sync.key: want a regular file of exactly 32 bytes")
	}
	return readKey(f)
}

// readKey reads a key of exactly 32 bytes: the 33rd read must find the end
// of the input. A read error after 32 bytes is not the end (the file may
// be longer), so no key is taken.
func readKey(r io.Reader) ([]byte, error) {
	b := make([]byte, 33)
	if n, err := io.ReadFull(r, b); n != 32 || !errors.Is(err, io.ErrUnexpectedEOF) {
		return nil, errors.New("sync.key: want a regular file of exactly 32 bytes")
	}
	return b[:32], nil
}
