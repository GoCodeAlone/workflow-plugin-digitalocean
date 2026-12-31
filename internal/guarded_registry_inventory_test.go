package internal

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Test the registered owning CLI with the real godo transport path and inert
// responses. The complete list is not an atomic registry snapshot or an
// authorization to delete anything.
func TestGuardedRegistryCompleteTagInventory(t *testing.T) {
	const registry = "sample-registry"
	const repository = "sample-repo"
	const path = "/v2/registries/sample-registry/repositories/sample-repo/tags"
	digest := func(n int) string {
		if n == 1 {
			n = 0
		}
		return fmt.Sprintf("sha256:%064x", n+1)
	}
	for _, tc := range []struct {
		name, defect string
		valid        bool
	}{
		{"complete_inventory", "", true},
		{"explicit_null_age", "null_age", true},
		{"age_case_alias", "alias_age", false},
		{"age_malformed", "malformed_age", false},
		{"age_wrong_type", "wrong_type_age", false},
		{"age_duplicate", "duplicate_age", false},
		{"cancelled_after_final_response", "cancel", false},
		{"duplicate_cross_page", "duplicate", false},
		{"missing_final_total", "missing_total", false},
		{"failed_second_page", "forbidden", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			calls := 0
			err := runGuardedRegistryCLI(ctx, []string{"inventory", "--registry", registry, "--repository", repository}, "synthetic-credential-canary", registryTestTransport(func(req *http.Request) (*http.Response, error) {
				calls++
				if req.Method != "GET" || req.URL.Scheme != "https" || req.URL.Host != "api.digitalocean.com" ||
					req.URL.EscapedPath() != path || req.URL.Query().Get("page") != strconv.Itoa(calls) ||
					req.URL.Query().Get("per_page") != "200" || req.Header.Get("Authorization") != "Bearer synthetic-credential-canary" || calls > 2 {
					t.Fatal("unexpected exact named inventory request")
				}
				if calls == 2 && tc.defect == "forbidden" {
					return registryTestResponse(req, 403, `{"id":"forbidden","message":"synthetic-provider-raw-canary"}`), nil
				}
				begin, end := 0, 200
				if calls == 2 {
					begin, end = 200, 311
				}
				rows := []string{}
				for n := end - 1; n >= begin; n-- {
					v := n
					if calls == 2 && n == begin && tc.defect == "duplicate" {
						v = 0
					}
					stamp := ""
					if v != 0 {
						stamp = `,"updated_at":"2026-12-01T00:00:00Z"`
					}
					if calls == 2 && v == 200 {
						switch tc.defect {
						case "null_age":
							stamp = `,"updated_at":null`
						case "alias_age":
							stamp = `,"Updated_at":"2026-12-01T00:00:00Z"`
						case "malformed_age":
							stamp = `,"updated_at":"not-a-time"`
						case "wrong_type_age":
							stamp = `,"updated_at":123`
						case "duplicate_age":
							stamp = `,"updated_at":null,"updated_at":"2026-12-01T00:00:00Z"`
						}
					}
					rows = append(rows, fmt.Sprintf(`{"registry_name":%q,"repository":%q,"tag":"tag-%03d","manifest_digest":%q%s,"ignored":"synthetic-provider-raw-canary"}`, registry, repository, v, digest(v), stamp))
				}
				if calls == 1 {
					return registryTestResponse(req, 200, fmt.Sprintf(`{"tags":[%s],"meta":{"total":311},"links":{"pages":{"next":"https://api.digitalocean.com%s?page=2&per_page=200"}}}`, strings.Join(rows, ","), path)), nil
				}
				meta := `"total":311`
				if tc.defect == "missing_total" {
					meta = ""
				}
				if tc.defect == "cancel" {
					cancel()
				}
				return registryTestResponse(req, 200, fmt.Sprintf(`{"tags":[%s],"meta":{%s}}`, strings.Join(rows, ","), meta)), nil
			}), &out)
			if calls != 2 {
				t.Fatalf("inventory did not complete expected requests: %d", calls)
			}
			if !tc.valid {
				if err == nil || strings.Contains(out.String(), "digitalocean.registry-tag-inventory.v1") ||
					strings.Contains(out.String(), "synthetic-provider-raw-canary") ||
					strings.Contains(out.String(), "synthetic-credential-canary") {
					t.Fatal("partial inventory or provider data escaped")
				}
				return
			}
			var body struct {
				Version       string `json:"version"`
				Registry      string `json:"registry"`
				Repository    string `json:"repository"`
				Total         int    `json:"total"`
				UniqueDigests int    `json:"unique_digests"`
				ObservedAt    string `json:"observed_at"`
				Rows          []struct {
					Tag            string  `json:"tag"`
					ManifestDigest string  `json:"manifest_digest"`
					UpdatedAt      *string `json:"updated_at,omitempty"`
				} `json:"rows"`
			}
			decoder := json.NewDecoder(bytes.NewReader(out.Bytes()))
			decoder.DisallowUnknownFields()
			if err != nil || decoder.Decode(&body) != nil || body.Version != "digitalocean.registry-tag-inventory.v1" ||
				body.Registry != registry || body.Repository != repository || body.Total != 311 || body.UniqueDigests != 310 || len(body.Rows) != 311 {
				t.Fatal("complete exact tag inventory unavailable")
			}
			at, err := time.Parse(time.RFC3339Nano, body.ObservedAt)
			if err != nil || at.IsZero() || !strings.HasSuffix(body.ObservedAt, "Z") {
				t.Fatal("actual UTC inventory observation unavailable")
			}
			for i, row := range body.Rows {
				if row.Tag != fmt.Sprintf("tag-%03d", i) || row.ManifestDigest != digest(i) {
					t.Fatal("unexpected exact ordered tag/digest inventory")
				}
				if i == 0 || (i == 200 && tc.defect == "null_age") {
					if row.UpdatedAt != nil {
						t.Fatal("missing provider age was invented")
					}
				} else if row.UpdatedAt == nil || *row.UpdatedAt != "2026-12-01T00:00:00Z" {
					t.Fatal("known provider timestamp lost")
				}
			}
		})
	}
}
