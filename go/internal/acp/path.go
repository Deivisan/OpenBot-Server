package acp

import (
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// ResolvePath picks the opencode binary the way the Bun host does:
// OPENBOT_OPENCODE_PATH first, then the device shim, then the newest
// provider runtime, then "opencode" on PATH.
func ResolvePath() string {
	if p := os.Getenv("OPENBOT_OPENCODE_PATH"); p != "" {
		return p
	}
	if _, err := os.Stat(DefaultOpenCodePath); err == nil {
		return DefaultOpenCodePath
	}
	if p := newestOpencodeRuntime(); p != "" {
		return p
	}
	return "opencode"
}

// newestOpencodeRuntime mirrors the Bun newestOpencodeRuntime: the newest
// version directory under the provider-runtimes tree that holds
// bin/opencode. "" when the tree is absent.
func newestOpencodeRuntime() string {
	root := "/var/lib/openbot/.config/OpenBot/provider-runtimes/opencode/linux-arm64"
	entries, err := os.ReadDir(root)
	if err != nil {
		return ""
	}
	versions := []string{}
	for _, entry := range entries {
		if entry.IsDir() {
			versions = append(versions, entry.Name())
		}
	}
	sort.Slice(versions, func(i, j int) bool {
		return compareVersions(versions[i], versions[j]) > 0
	})
	for _, version := range versions {
		candidate := filepath.Join(root, version, "bin", "opencode")
		if _, err := os.Stat(candidate); err == nil {
			return candidate
		}
	}
	return ""
}

// compareVersions orders dotted version strings numerically per segment
// ("1.10.0" > "1.2.3"); non-numeric segments compare lexically.
func compareVersions(a, b string) int {
	pa := strings.Split(a, ".")
	pb := strings.Split(b, ".")
	for i := 0; i < len(pa) && i < len(pb); i++ {
		na, ea := strconv.Atoi(pa[i])
		nb, eb := strconv.Atoi(pb[i])
		if ea == nil && eb == nil {
			if na != nb {
				if na < nb {
					return -1
				}
				return 1
			}
			continue
		}
		if pa[i] != pb[i] {
			if pa[i] < pb[i] {
				return -1
			}
			return 1
		}
	}
	switch {
	case len(pa) < len(pb):
		return -1
	case len(pa) > len(pb):
		return 1
	default:
		return 0
	}
}
