// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"errors"

	"github.com/al-maisan/anarchy/internal/buildinfo"
)

// upstream is the project's repository; the default source link points to
// the build's commit there.
const upstream = "https://github.com/al-maisan/anarchy"

// Source is the "Source" link of the pages (AGPL-3.0 section 13): the
// configured source_url, else the upstream repository at the build's
// commit. A modified build, and a build without VCS info, must have
// source_url set (design 3.6).
func (m *Main) Source(bi buildinfo.Info) (string, error) {
	if m.SourceURL != "" {
		return m.SourceURL, nil
	}
	if bi.Modified {
		return "", errors.New("source_url: required for a modified build or one without VCS info")
	}
	return upstream + "/tree/" + bi.Commit, nil
}
