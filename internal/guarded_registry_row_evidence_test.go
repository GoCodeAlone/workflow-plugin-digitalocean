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

// Scope echoes are optional in the named DigitalOcean list-repository-tags
// response schema. Only true absence can inherit the authenticated request
// scope; contradictory or malformed supplied evidence is never normalized.
func TestGuardedRegistryScopedRowEvidence(t *testing.T) {
	const registry = "sample-registry"
	const repository = "sample/repo"
	const tag = "sample-tag"
	const digest = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const path = "/v2/registries/sample-registry/repositories/sample%2Frepo/tags"
	const token = "synthetic-credential-canary"
	scope := `"registry_name":"sample-registry","repository":"sample/repo"`
	tail := `"tag":"sample-tag","manifest_digest":"` + digest + `"`
	row := func(fields string) string { return "{" + fields + "}" }
	full := row(scope + "," + tail)
	for _, tc := range []struct {
		name, rows, category string
		total                int
	}{
		{"supplied_exact", full, "", 1},
		{"registry_absent", row(`"repository":"sample/repo",` + tail), "", 1},
		{"repository_absent", row(`"registry_name":"sample-registry",` + tail), "", 1},
		{"both_absent", row(tail), "", 1},
		{"registry_null", row(`"registry_name":null,"repository":"sample/repo",` + tail), "row_scope_shape", 1},
		{"registry_empty", row(`"registry_name":"","repository":"sample/repo",` + tail), "row_scope_shape", 1},
		{"registry_type", row(`"registry_name":123,"repository":"sample/repo",` + tail), "row_scope_shape", 1},
		{"registry_foreign", row(`"registry_name":"foreign","repository":"sample/repo",` + tail), "row_scope_mismatch", 1},
		{"repository_null", row(`"registry_name":"sample-registry","repository":null,` + tail), "row_scope_shape", 1},
		{"repository_empty", row(`"registry_name":"sample-registry","repository":"",` + tail), "row_scope_shape", 1},
		{"repository_type", row(`"registry_name":"sample-registry","repository":true,` + tail), "row_scope_shape", 1},
		{"repository_foreign", row(`"registry_name":"sample-registry","repository":"foreign",` + tail), "row_scope_mismatch", 1},
		{"registry_alias", row(`"Registry_name":"sample-registry",` + tail), "row_field_alias", 1},
		{"repository_alias", row(`"Repository":"sample/repo",` + tail), "row_field_alias", 1},
		{"tag_alias", row(`"Tag":"sample-tag","manifest_digest":"` + digest + `"`), "row_field_alias", 1},
		{"digest_alias", row(`"tag":"sample-tag","Manifest_digest":"` + digest + `"`), "row_field_alias", 1},
		{"tag_missing", row(`"manifest_digest":"` + digest + `"`), "row_tag_invalid", 1},
		{"tag_null", row(`"tag":null,"manifest_digest":"` + digest + `"`), "row_tag_invalid", 1},
		{"tag_empty", row(`"tag":"","manifest_digest":"` + digest + `"`), "row_tag_invalid", 1},
		{"tag_type", row(`"tag":123,"manifest_digest":"` + digest + `"`), "row_tag_invalid", 1},
		{"tag_malformed", row(`"tag":"bad/tag","manifest_digest":"` + digest + `"`), "row_tag_invalid", 1},
		{"digest_missing", row(`"tag":"sample-tag"`), "row_digest_invalid", 1},
		{"digest_null", row(`"tag":"sample-tag","manifest_digest":null`), "row_digest_invalid", 1},
		{"digest_empty", row(`"tag":"sample-tag","manifest_digest":""`), "row_digest_invalid", 1},
		{"digest_type", row(`"tag":"sample-tag","manifest_digest":123`), "row_digest_invalid", 1},
		{"digest_malformed", row(`"tag":"sample-tag","manifest_digest":"not-a-digest"`), "row_digest_invalid", 1},
		{"row_null", "null", "row_shape", 1},
		{"row_scalar", "42", "row_shape", 1},
		{"row_duplicate", full + "," + row(tail), "row_duplicate", 2},
		{"duplicate_raw_alias", row(scope + `,"Registry_name":"sample-registry",` + tail), "wire_shape", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			calls := 0
			err := runGuardedRegistryCLI(context.Background(), []string{"census", "--registry", registry, "--repository", repository, "--tag", tag}, token, registryTestTransport(func(req *http.Request) (*http.Response, error) {
				calls++
				if req.Method != "GET" || req.URL.Scheme != "https" || req.URL.Host != "api.digitalocean.com" ||
					req.URL.EscapedPath() != path || req.URL.Query().Get("page") != "1" ||
					req.URL.Query().Get("per_page") != "200" || req.Header.Get("Authorization") != "Bearer "+token || calls != 1 {
					t.Error("unexpected exact scoped SDK request")
				}
				return registryTestResponse(req, 200, fmt.Sprintf(`{"tags":[%s],"meta":{"total":%d}}`, tc.rows, tc.total)), nil
			}), &out)
			if calls != 1 || strings.Contains(out.String(), token) || strings.Contains(out.String(), "foreign") {
				t.Fatal("unexpected request count or provider data disclosure")
			}
			if tc.category == "" {
				var result registryCensus
				if err != nil || json.Unmarshal(out.Bytes(), &result) != nil || result != (registryCensus{Registry: registry, Repository: repository, Tag: tag, Present: true, ManifestDigest: digest, Total: 1}) {
					t.Fatalf("valid scoped evidence refused: %v", err)
				}
				return
			}
			stage := "page"
			if tc.category == "wire_shape" {
				stage = "request"
			}
			var result map[string]string
			if err == nil || json.Unmarshal(out.Bytes(), &result) != nil || len(result) != 3 ||
				result["version"] != "digitalocean.guarded-registry-census-refusal.v1" ||
				result["stage"] != stage || result["category"] != tc.category {
				t.Fatal("wrong closed row refusal")
			}
		})
	}
}

func TestGuardedRegistryOptionalScopeInventory(t *testing.T) {
	const registry = "sample-registry"
	const repository = "sample-repo"
	const digest = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	var out bytes.Buffer
	calls := 0
	err := runGuardedRegistryCLI(context.Background(), []string{"inventory", "--registry", registry, "--repository", repository}, "synthetic-credential-canary", registryTestTransport(func(req *http.Request) (*http.Response, error) {
		calls++
		if req.Method != "GET" || req.URL.Scheme != "https" || req.URL.Host != "api.digitalocean.com" ||
			req.URL.EscapedPath() != "/v2/registries/sample-registry/repositories/sample-repo/tags" ||
			req.URL.Query().Get("page") != "1" || req.URL.Query().Get("per_page") != "200" {
			t.Error("unexpected inventory SDK request")
		}
		return registryTestResponse(req, 200, `{"tags":[{"tag":"sample-tag","manifest_digest":"`+digest+`"}],"meta":{"total":1}}`), nil
	}), &out)
	var inv registryTagInventory
	if calls != 1 || err != nil || json.Unmarshal(out.Bytes(), &inv) != nil ||
		inv.Registry != registry || inv.Repository != repository || inv.Total != 1 || len(inv.Rows) != 1 ||
		inv.Rows[0].Tag != "sample-tag" || inv.Rows[0].ManifestDigest != digest {
		t.Fatal("complete inventory lost exact named-request scope")
	}
}
