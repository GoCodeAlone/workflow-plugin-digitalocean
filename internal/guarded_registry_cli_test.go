package internal

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

type registryTestTransport func(*http.Request) (*http.Response, error)

func (f registryTestTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func registryTestResponse(req *http.Request, status int, body string) *http.Response {
	return &http.Response{Request: req, StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
}

func TestGuardedRegistryNamedCredentialSink(t *testing.T) {
	if !registryPrivateSinkSupported {
		t.Skip("Linux/macOS private owner/mode sink only")
	}
	for _, mode := range []string{"read-only", "read-write"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.Chmod(dir, 0700); err != nil {
				t.Fatal(err)
			}
			r, ok := parseGuardedRegistryArgs([]string{"credentials", "--registry", "sample-registry",
				"--mode", mode, "--expiry-seconds", "900", "--docker-config-dir", dir})
			if !ok {
				t.Fatal("valid arguments refused")
			}
			secret := base64.StdEncoding.EncodeToString([]byte("fixture-user:fixture-secret"))
			config := `{"auths":{"registry.digitalocean.com":{"auth":"` + secret + `"}}}`
			calls := 0
			transport := registryTestTransport(func(req *http.Request) (*http.Response, error) {
				calls++
				if req.Method != http.MethodGet || req.URL.Path != "/v2/registries/sample-registry/docker-credentials" ||
					req.URL.Query().Get("expiry_seconds") != "900" ||
					(req.URL.Query().Get("read_write") == "true") != (mode == "read-write") {
					t.Fatal("wrong named credential request")
				}
				return registryTestResponse(req, 200, config), nil
			})
			var out bytes.Buffer
			if err := runGuardedRegistry(context.Background(), r, transport, &out); err != nil {
				t.Fatal(err)
			}
			var receipt registryCredentialReceipt
			if json.Unmarshal(out.Bytes(), &receipt) != nil || receipt.Registry != "sample-registry" ||
				receipt.Mode != mode || receipt.ExpirySeconds != 900 || !receipt.ConfigWritten ||
				strings.Contains(out.String(), secret) || strings.Contains(out.String(), "fixture-secret") || calls != 1 {
				t.Fatal("invalid redacted receipt")
			}
			path := filepath.Join(dir, "config.json")
			info, err := os.Stat(path)
			if err != nil || info.Mode().Perm() != 0600 {
				t.Fatal("private config mode not retained")
			}
			data, err := os.ReadFile(path)
			if err != nil || string(data) != config {
				t.Fatal("exact single-host config not written")
			}
			out.Reset()
			if runGuardedRegistry(context.Background(), r, transport, &out) == nil || calls != 1 || out.Len() != 0 {
				t.Fatal("existing sink was not refused before credential request")
			}
			after, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(data, after) {
				t.Fatal("existing private config modified")
			}
		})
	}
}

func TestGuardedRegistryCredentialRefusals(t *testing.T) {
	if !registryPrivateSinkSupported {
		t.Skip("Linux/macOS private owner/mode sink only")
	}
	auth := base64.StdEncoding.EncodeToString([]byte("fixture-user:fixture-secret"))
	good := `{"auths":{"registry.digitalocean.com":{"auth":"` + auth + `"}}}`
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"redirect", 302, good},
		{"denied", 403, `{"message":"fixture-secret"}`},
		{"extra-host", 200, `{"auths":{"registry.digitalocean.com":{"auth":"` + auth + `"},"foreign":{"auth":"` + auth + `"}}}`},
		{"helper", 200, `{"auths":{"registry.digitalocean.com":{"auth":"` + auth + `"}},"credsStore":"foreign"}`},
		{"duplicate", 200, `{"auths":{"registry.digitalocean.com":{"auth":"` + auth + `","AUTH":"bad"}}}`},
		{"trailing", 200, good + "{}"},
		{"oversized", 200, good + strings.Repeat(" ", inspectBodyLimit)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.Chmod(dir, 0700); err != nil {
				t.Fatal(err)
			}
			r := guardedRegistryRequest{operation: "credentials", registry: "sample-registry", mode: "read-only", expiry: 900, configDir: dir}
			var out bytes.Buffer
			calls := 0
			err := runGuardedRegistry(context.Background(), r, registryTestTransport(func(req *http.Request) (*http.Response, error) {
				calls++
				return registryTestResponse(req, tc.status, tc.body), nil
			}), &out)
			if err != errGuardedRegistry || out.Len() != 0 || calls != 1 {
				t.Fatal("invalid credential response not refused")
			}
			data, err := os.ReadFile(filepath.Join(dir, "config.json"))
			if err != nil || len(data) != 0 {
				t.Fatal("invalid provider credential was retained")
			}
		})
	}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0755); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	r := guardedRegistryRequest{operation: "credentials", registry: "sample-registry", mode: "read-only", expiry: 900, configDir: dir}
	if runGuardedRegistry(context.Background(), r, registryTestTransport(func(*http.Request) (*http.Response, error) {
		t.Fatal("nonprivate destination reached provider")
		return nil, nil
	}), &out) == nil {
		t.Fatal("nonprivate destination accepted")
	}
}

func TestGuardedRegistryCompleteNamedTagCensus(t *testing.T) {
	digest := "sha256:" + strings.Repeat("a", 64)
	row := `{"registry_name":"sample-registry","repository":"sample-repo","tag":"wanted","manifest_digest":"` + digest + `"}`
	foreign := strings.Replace(row, "sample-registry", "foreign-registry", 1)
	other := strings.Replace(row, "wanted", "other", 1)
	for _, tc := range []struct {
		name           string
		status         int
		body           string
		valid, present bool
		total          int
	}{
		{"present", 200, `{"tags":[` + row + `,` + other + `],"meta":{"total":2}}`, true, true, 2},
		{"absent", 200, `{"tags":[` + other + `],"meta":{"total":1}}`, true, false, 1},
		{"empty-explicit", 200, `{"tags":[],"meta":{"total":0}}`, true, false, 0},
		{"missing-total", 200, `{"tags":[],"meta":{}}`, false, false, 0},
		{"null-list", 200, `{"tags":null,"meta":{"total":0}}`, false, false, 0},
		{"missing-list", 200, `{"meta":{"total":0}}`, false, false, 0},
		{"partial", 200, `{"tags":[` + row + `],"meta":{"total":2}}`, false, false, 0},
		{"next-page", 200, `{"tags":[` + row + `],"meta":{"total":1},"links":{"pages":{"next":"https://api.digitalocean.com/next"}}}`, false, false, 0},
		{"matched-first-last", 200, `{"tags":[],"meta":{"total":0},"links":{"pages":{"first":"https://api.digitalocean.com/v2/registries/sample-registry/repositories/sample-repo/tags?page=1&per_page=200","last":"https://api.digitalocean.com/v2/registries/sample-registry/repositories/sample-repo/tags?per_page=200&page=1"}}}`, true, false, 0},
		{"contradictory-last", 200, `{"tags":[],"meta":{"total":0},"links":{"pages":{"last":"https://api.digitalocean.com/v2/registries/sample-registry/repositories/sample-repo/tags?page=2&per_page=200"}}}`, false, false, 0},
		{"foreign-first", 200, `{"tags":[],"meta":{"total":0},"links":{"pages":{"first":"https://api.digitalocean.com/v2/registries/foreign/repositories/sample-repo/tags?page=1&per_page=200"}}}`, false, false, 0},
		{"foreign-origin", 200, `{"tags":[],"meta":{"total":0},"links":{"pages":{"first":"https://foreign.example/v2/registries/sample-registry/repositories/sample-repo/tags?page=1&per_page=200"}}}`, false, false, 0},

		{"duplicate", 200, `{"tags":[` + row + `,` + row + `],"meta":{"total":2}}`, false, false, 0},
		{"foreign", 200, `{"tags":[` + foreign + `],"meta":{"total":1}}`, false, false, 0},
		{"malformed-digest", 200, `{"tags":[` + strings.Replace(row, digest, "unknown", 1) + `],"meta":{"total":1}}`, false, false, 0},
		{"not-found-is-unknown", 404, `{"id":"not_found"}`, false, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, ok := parseGuardedRegistryArgs([]string{"census", "--registry", "sample-registry",
				"--repository", "sample-repo", "--tag", "wanted"})
			if !ok {
				t.Fatal("valid census arguments refused")
			}
			var out bytes.Buffer
			calls := 0
			err := runGuardedRegistry(context.Background(), r, registryTestTransport(func(req *http.Request) (*http.Response, error) {
				calls++
				if req.URL.Path != "/v2/registries/sample-registry/repositories/sample-repo/tags" ||
					req.URL.Query().Get("per_page") != "200" {
					t.Fatal("wrong named census request")
				}
				return registryTestResponse(req, tc.status, tc.body), nil
			}), &out)
			if calls != 1 {
				t.Fatal("not exactly one provider census")
			}
			if !tc.valid {
				if !errors.Is(err, errGuardedRegistry) || out.Len() != 0 {
					t.Fatal("incomplete evidence treated as absence")
				}
				return
			}
			var result registryCensus
			if err != nil || json.Unmarshal(out.Bytes(), &result) != nil ||
				result.Registry != "sample-registry" || result.Repository != "sample-repo" || result.Tag != "wanted" ||
				result.Total != tc.total || result.Present != tc.present ||
				(tc.present && result.ManifestDigest != digest) || (!tc.present && result.ManifestDigest != "") {
				t.Fatal("wrong complete census result")
			}
		})
	}
}

func TestGuardedRegistryArgumentRefusal(t *testing.T) {
	for _, args := range [][]string{
		{"census", "--registry", "../foreign", "--repository", "sample-repo", "--tag", "wanted"},
		{"census", "--registry", "sample", "--repository", "..", "--tag", "wanted"},
		{"census", "--registry", "sample", "--repository", "repo", "--tag", "wanted", "--tag", "other"},
		{"credentials", "--registry", "sample", "--mode", "write", "--expiry-seconds", "900", "--docker-config-dir", "/tmp/owned"},
		{"credentials", "--registry", "sample", "--mode", "read-write", "--expiry-seconds", "0", "--docker-config-dir", "/tmp/owned"},
		{"credentials", "--registry", "sample", "--mode", "read-write", "--expiry-seconds", "3601", "--docker-config-dir", "/tmp/owned"},
	} {
		var out bytes.Buffer
		if RunGuardedRegistryCLI(context.Background(), args, "synthetic-token", &out) != errGuardedRegistryArgs {
			t.Fatal("invalid CLI arguments accepted")
		}
		want := ""
		if args[0] == "census" {
			want = "{\"version\":\"digitalocean.guarded-registry-census-refusal.v1\",\"stage\":\"invocation\",\"category\":\"invalid_arguments\"}\n"
		}
		if out.String() != want {
			t.Fatal("invalid arguments emitted unexpected evidence")
		}
	}
}

func TestGuardedRegistryCredentialHandoffReplacement(t *testing.T) {
	if !registryPrivateSinkSupported {
		t.Skip("Linux/macOS private owner/mode sink only")
	}
	auth := base64.StdEncoding.EncodeToString([]byte("fixture-user:fixture-secret"))
	config := `{"auths":{"registry.digitalocean.com":{"auth":"` + auth + `"}}}`
	for _, kind := range []string{"directory", "file", "directory-mode", "file-mode"} {
		t.Run(kind, func(t *testing.T) {
			parent := t.TempDir()
			dir := filepath.Join(parent, "owned")
			if err := os.Mkdir(dir, 0700); err != nil {
				t.Fatal(err)
			}
			old := filepath.Join(parent, "original")
			visible := filepath.Join(dir, "config.json")
			var out bytes.Buffer
			calls := 0
			r := guardedRegistryRequest{operation: "credentials", registry: "sample-registry", mode: "read-only", expiry: 900, configDir: dir}
			err := runGuardedRegistry(context.Background(), r, registryTestTransport(func(req *http.Request) (*http.Response, error) {
				calls++
				switch kind {
				case "directory":
					if err := os.Rename(dir, old); err != nil {
						t.Fatal(err)
					}
					if err := os.Mkdir(dir, 0700); err != nil {
						t.Fatal(err)
					}
				case "file":
					if err := os.Rename(visible, old); err != nil {
						t.Fatal(err)
					}
				case "directory-mode":
					if err := os.Chmod(dir, 0755); err != nil {
						t.Fatal(err)
					}
				case "file-mode":
					if err := os.Chmod(visible, 0644); err != nil {
						t.Fatal(err)
					}
				}
				if kind == "directory" || kind == "file" {
					if err := os.WriteFile(visible, []byte("replacement"), 0600); err != nil {
						t.Fatal(err)
					}
				}
				return registryTestResponse(req, 200, config), nil
			}), &out)
			if err != errGuardedRegistry || calls != 1 || out.Len() != 0 {
				t.Fatal("changed custody acknowledged")
			}
			if kind == "directory" || kind == "file" {
				data, err := os.ReadFile(visible)
				if err != nil || string(data) != "replacement" {
					t.Fatal("replacement modified")
				}
			}
			original := visible
			if kind == "directory" {
				original = filepath.Join(old, "config.json")
			} else if kind == "file" {
				original = old
			}
			data, err := os.ReadFile(original)
			if err != nil || len(data) != 0 {
				t.Fatal("credential written after custody loss")
			}
		})
	}
}

// Actual SDK transport receives a complete synthetic two-page catalog,
// not a reimplementation of the census. No external provider is contacted.
func TestGuardedRegistryBoundedPagedTagCensus(t *testing.T) {
	const path = "/v2/registries/sample-registry/repositories/sample-repo/tags"
	const origin = "https://api.digitalocean.com"
	digest := "sha256:" + strings.Repeat("b", 64)
	link := func(n int) string { return fmt.Sprintf("%s%s?page=%d&per_page=200", origin, path, n) }
	row := func(n int) string {
		return fmt.Sprintf(`{"registry_name":"sample-registry","repository":"sample-repo","tag":"tag-%03d","manifest_digest":%q}`, n, digest)
	}
	for _, tc := range []struct {
		name, target, defect string
		valid, present       bool
		calls                int
	}{
		{"target_on_last_page", "tag-310", "", true, true, 2},
		{"early_target_requires_complete", "tag-000", "", true, true, 2},
		{"complete_absence", "absent", "", true, false, 2},
		{"page_only_links", "tag-310", "page_only_links", true, true, 2},
		{"optional_scope_across_pages", "tag-310", "optional_scope", true, true, 2},
		{"missing_next", "absent", "missing_next", false, false, 1},
		{"foreign_next", "absent", "foreign_next", false, false, 1},
		{"repeated_next", "absent", "repeated_next", false, false, 1},
		{"wrong_last", "absent", "wrong_last", false, false, 1},
		{"short_first", "absent", "short_first", false, false, 1},
		{"bounded_total", "absent", "bounded_total", false, false, 1},
		{"changed_total", "tag-000", "changed_total", false, false, 2},
		{"duplicate_cross_page", "tag-000", "duplicate", false, false, 2},
		{"duplicate_cross_page_omitted_scope", "tag-000", "duplicate_omitted_scope", false, false, 2},
		{"foreign_row", "tag-000", "foreign_row", false, false, 2},
		{"short_final", "tag-000", "short_final", false, false, 2},
		{"unexpected_final_next", "tag-000", "final_next", false, false, 2},
		{"failed_second_page", "tag-000", "failed_second", false, false, 2},
		{"wrong_previous", "tag-000", "wrong_prev", false, false, 2},
		{"missing_final_total", "tag-000", "missing_total", false, false, 2},
		{"null_final_total", "tag-000", "null_total", false, false, 2},
		{"duplicate_final_total", "tag-000", "duplicate_total", false, false, 2},
		{"aliased_final_link", "tag-000", "alias_link", false, false, 2},
		{"null_final_links", "tag-000", "null_links", false, false, 2},
		{"null_final_pages", "tag-000", "null_pages", false, false, 2},
		{"aliased_final_row", "tag-000", "alias_row", false, false, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, ok := parseGuardedRegistryArgs([]string{"census", "--registry", "sample-registry", "--repository", "sample-repo", "--tag", tc.target})
			if !ok {
				t.Fatal("valid arguments refused")
			}
			var out bytes.Buffer
			calls := 0
			err := runGuardedRegistry(context.Background(), r, registryTestTransport(func(req *http.Request) (*http.Response, error) {
				calls++
				if req.Method != "GET" || req.URL.Scheme != "https" || req.URL.Host != "api.digitalocean.com" ||
					req.URL.Path != path || req.URL.Query().Get("page") != strconv.Itoa(calls) || req.URL.Query().Get("per_page") != "200" || calls > 2 {
					t.Fatal("unexpected provider request")
				}
				if calls == 2 && tc.defect == "failed_second" {
					return registryTestResponse(req, 403, `{"id":"forbidden"}`), nil
				}
				begin, end, total := 0, 200, 311
				pages := map[string]string{"last": link(2), "next": link(2)}
				if calls == 2 {
					begin, end = 200, 311
					pages = map[string]string{"first": link(1), "prev": link(1)}
				}
				if calls == 1 {
					switch tc.defect {
					case "missing_next":
						delete(pages, "next")
					case "foreign_next":
						pages["next"] = strings.Replace(link(2), origin, "https://foreign.invalid", 1)
					case "repeated_next":
						pages["next"] = link(1)
					case "wrong_last":
						pages["last"] = link(3)
					case "short_first":
						end--
					case "bounded_total":
						total = 6401
					}
				} else {
					switch tc.defect {
					case "changed_total":
						total++
					case "short_final":
						end--
					case "final_next":
						pages["next"] = link(3)
					case "wrong_prev":
						pages["prev"] = link(2)
					case "alias_link":
						delete(pages, "prev")
						pages["Prev"] = link(1)
					}
				}
				rows := []string{}
				for i := begin; i < end; i++ {
					rows = append(rows, row(i))
				}
				if calls == 2 {
					if tc.defect == "duplicate" {
						rows[0] = row(0)
					}
					if tc.defect == "duplicate_omitted_scope" {
						rows[0] = strings.Replace(row(0), `"registry_name":"sample-registry","repository":"sample-repo",`, "", 1)
					}
					if tc.defect == "foreign_row" {
						rows[0] = strings.Replace(rows[0], "sample-repo", "foreign-repo", 1)
					}
					if tc.defect == "alias_row" {
						rows[0] = strings.Replace(rows[0], "registry_name", "Registry_Name", 1)
					}
				}
				if tc.defect == "optional_scope" {
					for i := range rows {
						rows[i] = strings.Replace(rows[i], `"registry_name":"sample-registry","repository":"sample-repo",`, "", 1)
					}
				}
				if tc.defect == "page_only_links" {
					for k, v := range pages {
						pages[k] = strings.TrimSuffix(v, "&per_page=200")
					}
				}
				pagination, _ := json.Marshal(pages)
				body := fmt.Sprintf(`{"tags":[%s],"meta":{"total":%d},"links":{"pages":%s}}`, strings.Join(rows, ","), total, pagination)
				if calls == 2 {
					switch tc.defect {
					case "null_links":
						body = fmt.Sprintf(`{"tags":[%s],"meta":{"total":%d},"links":null}`, strings.Join(rows, ","), total)
					case "null_pages":
						body = fmt.Sprintf(`{"tags":[%s],"meta":{"total":%d},"links":{"pages":null}}`, strings.Join(rows, ","), total)
					case "missing_total":
						body = strings.Replace(body, fmt.Sprintf(`"total":%d`, total), "", 1)
					case "null_total":
						body = strings.Replace(body, fmt.Sprintf(`"total":%d`, total), `"total":null`, 1)
					case "duplicate_total":
						body = strings.Replace(body, fmt.Sprintf(`"total":%d`, total), fmt.Sprintf(`"total":%d,"Total":%d`, total, total), 1)
					}
				}
				return registryTestResponse(req, 200, body), nil
			}), &out)
			if calls != tc.calls {
				t.Fatalf("unexpected request count: got %d want %d", calls, tc.calls)
			}
			if !tc.valid {
				if err == nil || out.Len() != 0 {
					t.Fatal("partial or foreign evidence produced receipt")
				}
				var fault registryCensusFailure
				if !errors.As(err, &fault) {
					t.Fatal("census refusal was not classified")
				}
				want := registryCensusFailure{"page", "page_links"}
				switch tc.defect {
				case "short_first", "short_final", "changed_total":
					want = registryCensusFailure{"page", "page_total"}
				case "bounded_total":
					want = registryCensusFailure{"page", "page_bound"}
				case "duplicate", "duplicate_omitted_scope":
					want = registryCensusFailure{"page", "row_duplicate"}
				case "foreign_row":
					want = registryCensusFailure{"page", "row_scope_mismatch"}
				case "alias_row":
					want = registryCensusFailure{"page", "row_field_alias"}
				case "failed_second":
					want = registryCensusFailure{"request", "http_authorization"}
				case "missing_total", "null_total", "duplicate_total":
					want = registryCensusFailure{"request", "wire_shape"}
				}
				if fault != want {
					t.Fatalf("wrong closed refusal: got %v want %v", fault, want)
				}
				return
			}
			var got registryCensus
			if err != nil || json.Unmarshal(out.Bytes(), &got) != nil || got.Registry != "sample-registry" || got.Repository != "sample-repo" ||
				got.Tag != tc.target || got.Total != 311 || got.Present != tc.present || (tc.present && got.ManifestDigest != digest) || (!tc.present && got.ManifestDigest != "") {
				t.Fatal("complete two-page census did not return exact result")
			}
		})
	}
}

func TestGuardedRegistryCensusCLIClosedRefusal(t *testing.T) {
	for _, tc := range []struct {
		name     string
		args     []string
		category string
	}{
		{"invalid_arguments", []string{"census"}, "invalid_arguments"},
		{"missing_credential", []string{"census", "--registry", "sample-registry", "--repository", "sample-repo", "--tag", "wanted"}, "credential_unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			err := RunGuardedRegistryCLI(context.Background(), tc.args, "", &out)
			want := fmt.Sprintf(`{"version":"digitalocean.guarded-registry-census-refusal.v1","stage":"invocation","category":%q}`, tc.category) + "\n"
			wantErr := errGuardedRegistry
			if tc.category == "invalid_arguments" {
				wantErr = errGuardedRegistryArgs
			}
			if err != wantErr || out.String() != want {
				t.Fatal("unexpected closed invocation refusal")
			}
		})
	}
}

func TestGuardedRegistryCensusCLISecondPageRefusal(t *testing.T) {
	var out bytes.Buffer
	calls := 0
	digest := "sha256:" + strings.Repeat("c", 64)
	err := runGuardedRegistryCLI(context.Background(), []string{"census", "--registry", "sample-registry", "--repository", "sample-repo", "--tag", "tag-000"}, "synthetic-token-canary", registryTestTransport(func(req *http.Request) (*http.Response, error) {
		calls++
		if req.Header.Get("Authorization") != "Bearer synthetic-token-canary" || req.URL.Query().Get("page") != strconv.Itoa(calls) {
			t.Fatal("wrong synthetic owning SDK request")
		}
		if calls == 2 {
			return registryTestResponse(req, 403, `{"id":"forbidden","message":"synthetic-provider-error-body-canary"}`), nil
		}
		rows := []string{}
		for i := 0; i < 200; i++ {
			rows = append(rows, fmt.Sprintf(`{"registry_name":"sample-registry","repository":"sample-repo","tag":"tag-%03d","manifest_digest":%q}`, i, digest))
		}
		body := fmt.Sprintf(`{"tags":[%s],"meta":{"total":201},"links":{"pages":{"next":"https://api.digitalocean.com/v2/registries/sample-registry/repositories/sample-repo/tags?page=2&per_page=200"}}}`, strings.Join(rows, ","))
		return registryTestResponse(req, 200, body), nil
	}), &out)
	want := "{\"version\":\"digitalocean.guarded-registry-census-refusal.v1\",\"stage\":\"request\",\"category\":\"http_authorization\"}\n"
	if calls != 2 || err != errGuardedRegistry || out.String() != want {
		t.Fatal("whole CLI did not emit exact closed second-page refusal")
	}
}

func TestGuardedRegistryCensusEncodedRepository(t *testing.T) {
	var out bytes.Buffer
	calls := 0
	digest := "sha256:" + strings.Repeat("d", 64)
	err := runGuardedRegistryCLI(context.Background(), []string{"census", "--registry", "sample-registry", "--repository", "sample/repo", "--tag", "wanted"}, "synthetic-token-canary", registryTestTransport(func(req *http.Request) (*http.Response, error) {
		calls++
		if req.URL.EscapedPath() != "/v2/registries/sample-registry/repositories/sample%2Frepo/tags" || req.URL.Query().Get("page") != "1" {
			t.Fatal("nested repository not encoded in exact owning SDK path")
		}
		body := fmt.Sprintf(`{"tags":[{"registry_name":"sample-registry","repository":"sample/repo","tag":"wanted","manifest_digest":%q}],"meta":{"total":1}}`, digest)
		return registryTestResponse(req, 200, body), nil
	}), &out)
	var got registryCensus
	if calls != 1 || err != nil || json.Unmarshal(out.Bytes(), &got) != nil || !got.Present || got.Repository != "sample/repo" || got.ManifestDigest != digest || got.Total != 1 {
		t.Fatal("encoded repository exact receipt unavailable")
	}
}
