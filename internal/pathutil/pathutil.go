// Package pathutil provides shared path helpers used across domains.
package pathutil

import (
	"os"
	"path/filepath"
)

// ExpandHome expands a leading home-directory shorthand: "~", "~/…", or `~\…`.
// Inputs outside those forms are returned unchanged, and a failed home lookup
// leaves the input as-is. The input is not trimmed; callers that accept padded
// configuration values should trim before calling.
func ExpandHome(raw string) string {
	switch {
	case raw == "~":
		if home, err := os.UserHomeDir(); err == nil {
			return home
		}
	case len(raw) >= 2 && (raw[:2] == "~/" || raw[:2] == `~\`):
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, raw[2:])
		}
	}
	return raw
}
