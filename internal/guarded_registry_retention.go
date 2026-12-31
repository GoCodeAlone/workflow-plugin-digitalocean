package internal

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"sort"
	"strings"
	"time"

	"github.com/GoCodeAlone/workflow-plugin-digitalocean/internal/drivers"
)

const (
	registryTagInventoryVersion    = "digitalocean.registry-tag-inventory.v1"
	registryRetentionPolicyVersion = "digitalocean.registry-retention-policy.v1"
	registryRetentionPlanVersion   = "digitalocean.registry-retention-plan.v1"
	registryRetentionPolicyLimit   = 16 << 10
	registryInventoryOutputLimit   = 4 << 20
	registryRetentionMaxAge        = 10 * 365 * 24 * 60 * 60
)

type registryInventoryRow struct {
	Tag            string  `json:"tag"`
	ManifestDigest string  `json:"manifest_digest"`
	UpdatedAt      *string `json:"updated_at,omitempty"`
}

type registryTagInventory struct {
	Version       string                 `json:"version"`
	Registry      string                 `json:"registry"`
	Repository    string                 `json:"repository"`
	Total         int                    `json:"total"`
	UniqueDigests int                    `json:"unique_digests"`
	ObservedAt    string                 `json:"observed_at"`
	Rows          []registryInventoryRow `json:"rows"`
}

// ProtectedSetComplete is an explicit caller assertion, not a plugin
// attestation of external deployments, consumers or outstanding operations.
type registryRetentionPolicy struct {
	Version                   string   `json:"version"`
	Registry                  string   `json:"registry"`
	Repository                string   `json:"repository"`
	KeepLatestDistinctDigests int      `json:"keep_latest_distinct_digests"`
	MinimumAgeSeconds         int      `json:"minimum_age_seconds"`
	ProtectedSetComplete      bool     `json:"protected_set_complete"`
	ProtectedDigests          []string `json:"protected_digests"`
	ProtectedTags             []string `json:"protected_tags"`
}

type registryRetentionDecision struct {
	Tag            string `json:"tag"`
	ManifestDigest string `json:"manifest_digest"`
	Disposition    string `json:"disposition"`
	Reason         string `json:"reason"`
}

type registryRetentionPlan struct {
	Version         string                      `json:"version"`
	Registry        string                      `json:"registry"`
	Repository      string                      `json:"repository"`
	ObservedAt      string                      `json:"observed_at"`
	InventorySHA256 string                      `json:"inventory_sha256"`
	PolicySHA256    string                      `json:"policy_sha256"`
	Decisions       []registryRetentionDecision `json:"decisions"`
	// This is always false. The read-only command does not authorize mutation.
	DeleteAuthorized bool `json:"delete_authorized"`
}

func parseRegistryRetentionPolicy(raw, registry, repository string) (registryRetentionPolicy, error) {
	var p registryRetentionPolicy
	if len(raw) == 0 || len(raw) > registryRetentionPolicyLimit {
		return p, errGuardedRegistry
	}
	body, ok := drivers.ReadBoundedJSONObject(io.NopCloser(strings.NewReader(raw)), registryRetentionPolicyLimit)
	var fields map[string]json.RawMessage
	if !ok || json.Unmarshal(body, &fields) != nil || len(fields) != 8 {
		return p, errGuardedRegistry
	}
	for _, key := range []string{"version", "registry", "repository", "keep_latest_distinct_digests", "minimum_age_seconds", "protected_set_complete", "protected_digests", "protected_tags"} {
		if _, ok := fields[key]; !ok {
			return p, errGuardedRegistry
		}
	}
	if json.Unmarshal(body, &p) != nil || !validRegistryRetentionPolicy(p, registry, repository) {
		return registryRetentionPolicy{}, errGuardedRegistry
	}
	return p, nil
}

func validRegistryRetentionPolicy(p registryRetentionPolicy, registry, repository string) bool {
	if p.Version != registryRetentionPolicyVersion || p.Registry != registry || p.Repository != repository ||
		!registryNamePattern.MatchString(registry) || !validRegistryRepository(repository) ||
		p.KeepLatestDistinctDigests < 1 || p.KeepLatestDistinctDigests > registryCensusLimit*registryCensusMaxPages ||
		p.MinimumAgeSeconds < 1 || p.MinimumAgeSeconds > registryRetentionMaxAge ||
		!p.ProtectedSetComplete || p.ProtectedDigests == nil || p.ProtectedTags == nil ||
		len(p.ProtectedDigests) > registryCensusLimit*registryCensusMaxPages || len(p.ProtectedTags) > registryCensusLimit*registryCensusMaxPages {
		return false
	}
	seen := map[string]bool{}
	for _, digest := range p.ProtectedDigests {
		if !registryDigestPattern.MatchString(digest) || seen[digest] {
			return false
		}
		seen[digest] = true
	}
	seen = map[string]bool{}
	for _, tag := range p.ProtectedTags {
		if !registryTagPattern.MatchString(tag) || seen[tag] {
			return false
		}
		seen[tag] = true
	}
	return true
}

func registryReceiptDigest(value any) (string, error) {
	data, err := json.Marshal(value)
	if err != nil || len(data) > registryInventoryOutputLimit {
		return "", errGuardedRegistry
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

func writeRegistryInventoryReceipt(out io.Writer, value any) error {
	data, err := json.Marshal(value)
	if err != nil || len(data)+1 > registryInventoryOutputLimit || out == nil {
		return errGuardedRegistry
	}
	data = append(data, '\n')
	n, err := out.Write(data)
	if err != nil || n != len(data) {
		return errGuardedRegistry
	}
	return nil
}

type registryDigestAge struct {
	digest  string
	newest  time.Time
	unknown bool
}

// The exact current observed list and explicit external protected set are
// inputs, not an atomic snapshot or authorization. Keep the entire digest
// group if any alias is protected, unknown/future or too recent.
func planRegistryRetention(inv registryTagInventory, p registryRetentionPolicy) (registryRetentionPlan, error) {
	var empty registryRetentionPlan
	at, err := time.Parse(time.RFC3339Nano, inv.ObservedAt)
	if err != nil || at.IsZero() || !strings.HasSuffix(inv.ObservedAt, "Z") ||
		inv.Version != registryTagInventoryVersion || !validRegistryRetentionPolicy(p, inv.Registry, inv.Repository) ||
		inv.Rows == nil || inv.Total != len(inv.Rows) || inv.Total > registryCensusLimit*registryCensusMaxPages {
		return empty, errGuardedRegistry
	}
	tags := make(map[string]string, inv.Total)
	groups := make(map[string]*registryDigestAge)
	last := ""
	for _, row := range inv.Rows {
		if !registryTagPattern.MatchString(row.Tag) || !registryDigestPattern.MatchString(row.ManifestDigest) || row.Tag <= last {
			return empty, errGuardedRegistry
		}
		last = row.Tag
		tags[row.Tag] = row.ManifestDigest
		g := groups[row.ManifestDigest]
		if g == nil {
			g = &registryDigestAge{digest: row.ManifestDigest}
			groups[row.ManifestDigest] = g
		}
		if row.UpdatedAt == nil {
			g.unknown = true
			continue
		}
		stamp, err := time.Parse(time.RFC3339Nano, *row.UpdatedAt)
		if err != nil || stamp.IsZero() || !strings.HasSuffix(*row.UpdatedAt, "Z") {
			return empty, errGuardedRegistry
		}
		if stamp.After(at) {
			g.unknown = true
		}
		if stamp.After(g.newest) {
			g.newest = stamp
		}
	}
	if inv.UniqueDigests != len(groups) {
		return empty, errGuardedRegistry
	}
	protected := map[string]bool{}
	for _, digest := range p.ProtectedDigests {
		if groups[digest] == nil {
			return empty, errGuardedRegistry
		}
		protected[digest] = true
	}
	for _, tag := range p.ProtectedTags {
		digest, ok := tags[tag]
		if !ok {
			return empty, errGuardedRegistry
		}
		protected[digest] = true
	}
	var known []*registryDigestAge
	for _, g := range groups {
		if !g.unknown {
			known = append(known, g)
		}
	}
	sort.Slice(known, func(i, j int) bool {
		if known[i].newest.Equal(known[j].newest) {
			return known[i].digest < known[j].digest
		}
		return known[i].newest.After(known[j].newest)
	})
	latest := map[string]bool{}
	for _, g := range known[:min(len(known), p.KeepLatestDistinctDigests)] {
		latest[g.digest] = true
	}
	inventoryHash, err := registryReceiptDigest(inv)
	if err != nil {
		return empty, err
	}
	// Preserve the caller's exact list ordering in the recorded policy digest.
	policyHash, err := registryReceiptDigest(p)
	if err != nil {
		return empty, err
	}
	plan := registryRetentionPlan{Version: registryRetentionPlanVersion, Registry: inv.Registry, Repository: inv.Repository, ObservedAt: inv.ObservedAt, InventorySHA256: inventoryHash, PolicySHA256: policyHash, Decisions: []registryRetentionDecision{}}
	minimumAge := time.Duration(p.MinimumAgeSeconds) * time.Second
	for _, row := range inv.Rows {
		g := groups[row.ManifestDigest]
		d := registryRetentionDecision{Tag: row.Tag, ManifestDigest: row.ManifestDigest, Disposition: "preserve"}
		switch {
		case protected[row.ManifestDigest]:
			d.Reason = "protected_digest"
		case g.unknown:
			d.Reason = "unknown_or_future_age"
		case latest[row.ManifestDigest]:
			d.Reason = "latest_distinct_digest"
		case at.Sub(g.newest) < minimumAge:
			d.Reason = "minimum_age"
		default:
			d.Disposition, d.Reason = "candidate", "old_unprotected_tag"
		}
		plan.Decisions = append(plan.Decisions, d)
	}
	return plan, nil
}
