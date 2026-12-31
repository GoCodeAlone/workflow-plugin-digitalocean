package internal

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

func TestRegistryRetentionDryRun(t *testing.T) {
	digest := func(n int) string { return fmt.Sprintf("sha256:%064x", n) }
	old, recent, future := "2026-01-01T00:00:00Z", "2026-12-30T23:59:00Z", "2027-01-02T00:00:00Z"
	inv := registryTagInventory{Version: registryTagInventoryVersion, Registry: "sample", Repository: "sample/repo", ObservedAt: "2026-12-31T00:00:00Z", Total: 11, UniqueDigests: 9, Rows: []registryInventoryRow{
		{"active", digest(1), &old},
		{"active-alias", digest(1), &old},
		{"candidate", digest(2), &old},
		{"future", digest(3), &future},
		{"old-other", digest(8), &old},
		{"pending", digest(4), &old},
		{"recent", digest(5), &recent},
		{"recent-other", digest(9), &recent},
		{"rollback", digest(6), &old},
		{"same-unknown", digest(7), &old},
		{"unknown", digest(7), nil},
	}}
	p := registryRetentionPolicy{Version: registryRetentionPolicyVersion, Registry: inv.Registry, Repository: inv.Repository, KeepLatestDistinctDigests: 1, MinimumAgeSeconds: 3600, ProtectedSetComplete: true, ProtectedDigests: []string{digest(1), digest(4)}, ProtectedTags: []string{"rollback"}}
	plan, err := planRegistryRetention(inv, p)
	if err != nil || plan.DeleteAuthorized || len(plan.Decisions) != inv.Total || plan.Version != registryRetentionPlanVersion {
		t.Fatal("read-only exact plan unavailable")
	}
	want := map[string]string{"active": "protected_digest", "active-alias": "protected_digest", "candidate": "old_unprotected_tag", "future": "unknown_or_future_age", "pending": "protected_digest", "recent": "latest_distinct_digest", "recent-other": "minimum_age", "rollback": "protected_digest", "same-unknown": "unknown_or_future_age", "unknown": "unknown_or_future_age", "old-other": "old_unprotected_tag"}
	for i, d := range plan.Decisions {
		if d.Tag != inv.Rows[i].Tag || d.ManifestDigest != inv.Rows[i].ManifestDigest || d.Reason != want[d.Tag] || (d.Disposition == "candidate") != (d.Reason == "old_unprotected_tag") {
			t.Fatalf("wrong disposition for %s", d.Tag)
		}
	}
	hash, err := registryReceiptDigest(inv)
	if err != nil || plan.InventorySHA256 != hash {
		t.Fatal("inventory digest mismatch")
	}
	hash, err = registryReceiptDigest(p)
	if err != nil || plan.PolicySHA256 != hash {
		t.Fatal("policy digest mismatch")
	}
	b1, _ := json.Marshal(plan)
	repeated, err := planRegistryRetention(inv, p)
	b2, _ := json.Marshal(repeated)
	if err != nil || !bytes.Equal(b1, b2) {
		t.Fatal("nondeterministic plan")
	}
	for _, tc := range []struct {
		name   string
		modify func(*registryRetentionPolicy)
	}{
		{"incomplete", func(p *registryRetentionPolicy) { p.ProtectedSetComplete = false }},
		{"missing_protected_tag", func(p *registryRetentionPolicy) { p.ProtectedTags = []string{"not-observed"} }},
		{"missing_protected_digest", func(p *registryRetentionPolicy) { p.ProtectedDigests = []string{digest(99)} }},
		{"scope_mismatch", func(p *registryRetentionPolicy) { p.Repository = "other" }},
		{"no_keep", func(p *registryRetentionPolicy) { p.KeepLatestDistinctDigests = 0 }},
		{"no_age", func(p *registryRetentionPolicy) { p.MinimumAgeSeconds = 0 }},
		{"null_tags", func(p *registryRetentionPolicy) { p.ProtectedTags = nil }},
		{"duplicate_protection", func(p *registryRetentionPolicy) { p.ProtectedDigests = []string{digest(1), digest(1)} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad := p
			tc.modify(&bad)
			if _, err := planRegistryRetention(inv, bad); err == nil {
				t.Fatal("unsafe policy accepted")
			}
		})
	}
}

func TestGuardedRegistryRetentionCLI(t *testing.T) {
	p := registryRetentionPolicy{Version: registryRetentionPolicyVersion, Registry: "sample-registry", Repository: "sample-repo", KeepLatestDistinctDigests: 1, MinimumAgeSeconds: 3600, ProtectedSetComplete: true, ProtectedDigests: []string{}, ProtectedTags: []string{}}
	body, _ := json.Marshal(p)
	for _, tc := range []struct {
		name, policy string
		valid        bool
	}{
		{"valid", string(body), true},
		{"duplicate_key", strings.Replace(string(body), "\"registry\":", "\"registry\":\"other\",\"registry\":", 1), false},
		{"case_alias", strings.Replace(string(body), "\"registry\":", "\"Registry\":", 1), false},
		{"unknown_field", strings.TrimSuffix(string(body), "}") + ",\"unknown\":true}", false},
		{"incomplete", strings.Replace(string(body), "\"protected_set_complete\":true", "\"protected_set_complete\":false", 1), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			var out bytes.Buffer
			err := runGuardedRegistryCLI(context.Background(), []string{"retention-plan", "--registry", p.Registry, "--repository", p.Repository, "--policy-json", tc.policy}, "synthetic-credential-canary", registryTestTransport(func(req *http.Request) (*http.Response, error) {
				calls++
				if req.Method != "GET" || req.URL.Scheme != "https" || req.URL.Host != "api.digitalocean.com" || req.URL.EscapedPath() != "/v2/registries/sample-registry/repositories/sample-repo/tags" || req.URL.Query().Get("page") != "1" || req.URL.Query().Get("per_page") != "200" {
					t.Fatal("unexpected provider request")
				}
				return registryTestResponse(req, 200, `{"tags":[],"meta":{"total":0}}`), nil
			}), &out)
			if tc.valid {
				var plan registryRetentionPlan
				if err != nil || calls != 1 || json.Unmarshal(out.Bytes(), &plan) != nil || plan.Version != registryRetentionPlanVersion || plan.DeleteAuthorized || plan.Decisions == nil || len(plan.Decisions) != 0 {
					t.Fatal("valid empty exact plan unavailable")
				}
			} else if err == nil || calls != 0 || out.Len() != 0 {
				t.Fatal("invalid policy reached provider or emitted success")
			}
		})
	}
}
