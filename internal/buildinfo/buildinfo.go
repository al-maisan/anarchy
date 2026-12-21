// SPDX-License-Identifier: AGPL-3.0-or-later

// Package buildinfo reports the version and commit of the running binary.
package buildinfo

import (
	"fmt"
	"runtime/debug"
)

// version is set at build time with
// -ldflags "-X github.com/al-maisan/anarchy/internal/buildinfo.version=<v>".
var version = "dev"

// Info describes one build.
type Info struct {
	Version string
	// Commit is the VCS revision, or "unknown" when the build has no VCS info.
	Commit string
	// Modified is true for a build from a changed tree and for a build
	// without VCS info (tarball, -buildvcs=false), see design 3.6.
	Modified bool
}

// Get returns the build info of the running binary.
func Get() Info {
	bi, _ := debug.ReadBuildInfo()
	return fromBuildInfo(version, bi)
}

func fromBuildInfo(v string, bi *debug.BuildInfo) Info {
	info := Info{Version: v, Commit: "unknown", Modified: true}
	if bi == nil {
		return info
	}
	var rev, modified string
	for _, s := range bi.Settings {
		switch s.Key {
		case "vcs.revision":
			rev = s.Value
		case "vcs.modified":
			modified = s.Value
		}
	}
	if rev == "" {
		return info
	}
	info.Commit = rev
	info.Modified = modified != "false"
	return info
}

// String formats the info as one line, e.g. "v1.0.0 0123abc" or
// "dev 0123abc (modified)".
func (i Info) String() string {
	s := fmt.Sprintf("%s %s", i.Version, i.Commit)
	if i.Modified {
		s += " (modified)"
	}
	return s
}
