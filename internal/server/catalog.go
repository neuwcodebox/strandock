package server

import (
	"strconv"
	"strings"

	"github.com/neuwcodebox/strandock/internal/protocol"
)

// Compact only model IDs whose version and family can be identified from
// the provider's naming convention. Keep aliases and unknown forms visible.
func modelSeries(provider, id string) (string, []int, bool) {
	var family, version string
	switch provider {
	case "codex":
		if !strings.HasPrefix(id, "gpt-") {
			return "", nil, false
		}
		version, family, _ = strings.Cut(strings.TrimPrefix(id, "gpt-"), "-")
		for _, c := range family {
			if (c < 'a' || c > 'z') && c != '-' {
				return "", nil, false
			}
		}
		family = "gpt-" + family
	case "claude":
		parts := strings.Split(id, "-")
		if len(parts) < 3 || parts[0] != "claude" {
			return "", nil, false
		}
		switch parts[1] {
		case "opus", "sonnet", "haiku":
		default:
			return "", nil, false
		}
		family = "claude-" + parts[1]
		parts = parts[2:]
		// Preserve dated snapshots and aliases rather than guessing which
		// snapshot an undated alias currently resolves to.
		for _, part := range parts {
			if len(part) >= 8 {
				return "", nil, false
			}
		}
		version = strings.Join(parts, ".")
	default:
		return "", nil, false
	}
	var v []int
	for _, part := range strings.Split(version, ".") {
		if part == "" || len(part) > 3 {
			return "", nil, false
		}
		n, err := strconv.Atoi(part)
		if err != nil || n < 0 {
			return "", nil, false
		}
		v = append(v, n)
	}
	return family, v, true
}
func versionCompare(a, b []int) int {
	for i := 0; i < max(len(a), len(b)); i++ {
		x, y := 0, 0
		if i < len(a) {
			x = a[i]
		}
		if i < len(b) {
			y = b[i]
		}
		if x < y {
			return -1
		}
		if x > y {
			return 1
		}
	}
	return 0
}
func coversEfforts(newer, older protocol.Model) bool {
	for _, want := range older.Efforts {
		found := false
		for _, have := range newer.Efforts {
			if want == have {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// Summarize discovery without changing the actual worker catalog used for
// selection and validation. An older default or distinct capability remains
// selectable, and an explicitly requested full catalog is unchanged.
func latestModels(p protocol.Provider) []protocol.Model {
	type familyVersion struct {
		family  string
		version []int
		known   bool
	}
	identities := make([]familyVersion, len(p.Models))
	for i, m := range p.Models {
		family, version, ok := modelSeries(p.Name, m.ID)
		identities[i] = familyVersion{family, version, ok}
	}
	out := make([]protocol.Model, 0, len(p.Models))
	for i, m := range p.Models {
		id := identities[i]
		if !id.known || m.ID == p.DefaultModel || m.ResolvedID != "" && m.ResolvedID == p.DefaultModel {
			out = append(out, m)
			continue
		}
		superseded := false
		for j, newer := range p.Models {
			n := identities[j]
			if n.known && n.family == id.family && versionCompare(n.version, id.version) > 0 && coversEfforts(newer, m) {
				superseded = true
				break
			}
		}
		if !superseded {
			out = append(out, m)
		}
	}
	return out
}
