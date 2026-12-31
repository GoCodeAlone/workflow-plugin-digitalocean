package internal

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

type inspectRoundTripFunc func(*http.Request) (*http.Response, error)

func (f inspectRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// All requests first pass the actual closed production transport and godo
// methods, then this test-only adapter dials a real loopback HTTP server.
func inspectFixture(t *testing.T, handler http.HandlerFunc) (http.RoundTripper, *[]string) {
	t.Helper()
	var calls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Error("unexpected provider write")
		}
		w.Header().Set("Content-Type", "application/json")
		handler(w, r)
	}))
	t.Cleanup(srv.Close)
	destination, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	return inspectRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method != "GET" || r.URL.Scheme != "https" || r.URL.Host != "api.digitalocean.com" {
			t.Fatal("request escaped fixed provider origin")
		}
		calls = append(calls, r.URL.Path+"?"+r.URL.RawQuery)
		clone := r.Clone(r.Context())
		clone.URL.Scheme, clone.URL.Host = destination.Scheme, destination.Host
		return srv.Client().Transport.RoundTrip(clone)
	}), &calls
}

func fixtureInspectSize(slug string) map[string]any {
	return map[string]any{"slug": slug, "available": true, "vcpus": 8, "memory": 16384, "disk": 320,
		"regions": []string{"test-region"}, "price_hourly": 0.14286, "price_monthly": 96, "description": "private-canary"}
}

func fixtureInspectDroplet(id int, tag string) map[string]any {
	return map[string]any{"id": id, "name": "fixture-node", "size": map[string]any{"slug": "fixture-size"},
		"region": map[string]any{"slug": "test-region"}, "image": map[string]any{"id": 42},
		"created_at": "2026-01-01T00:00:00Z", "tags": []string{tag}, "volume_ids": []string{},
		"backup_ids": []int{}, "features": []string{}, "networks": map[string]any{"private": "private-canary"}}
}

func TestInspectReadOnlySDK(t *testing.T) {
	cases := []struct {
		name   string
		args   []string
		path   string
		status int
		body   string
		want   string
	}{
		{"account", []string{"account"}, "/v2/account", 200, `{"account":{"status":"active","team":{"uuid":"fixture-team","name":"private-canary"},"email":"private-canary"}}`, `{"account":{"status":"active","team":{"uuid":"fixture-team"}}}`},
		{"image", []string{"image", "fixture-image"}, "/v2/images/fixture-image", 200, `{"image":{"id":42,"slug":"fixture-image","status":"available","regions":["test-region"],"description":"private-canary"}}`, `{"image":{"id":42,"slug":"fixture-image","status":"available","regions":["test-region"]}}`},
		{"droplet", []string{"droplet", "123"}, "/v2/droplets/123", 200, `{"droplet":{"id":123,"name":"fixture-node","size":{"slug":"fixture-size"},"region":{"slug":"test-region"},"image":{"id":42},"created_at":"2026-01-01T00:00:00Z","tags":["fixture-tag"],"volume_ids":[],"backup_ids":[],"features":[],"networks":{"private":"private-canary"}}}`, `{"droplet":{"id":123,"name":"fixture-node","size":{"slug":"fixture-size"},"region":{"slug":"test-region"},"image":{"id":42},"created_at":"2026-01-01T00:00:00Z","tags":["fixture-tag"],"volume_ids":[],"backup_ids":[],"features":[]}}`},
		{"exact_absence", []string{"droplet", "123"}, "/v2/droplets/123", 404, `{"id":"not_found","message":"private-canary"}`, `{"id":"not_found","provider_id":"123"}`},
		{"empty_owner_census", []string{"droplets-by-tag", "fixture:owner"}, "/v2/droplets", 200, `{"droplets":[],"meta":{"total":0}}`, `{"droplets":[],"meta":{"total":0}}`},
		{"missing_team", []string{"account"}, "/v2/account", 200, `{"account":{"status":"active","email":"private-canary"}}`, ""},
		{"wrong_image", []string{"image", "fixture-image"}, "/v2/images/fixture-image", 200, `{"image":{"id":42,"slug":"other","status":"available","regions":["test-region"]}}`, ""},
		{"wrong_id", []string{"droplet", "123"}, "/v2/droplets/123", 200, `{"droplet":{"id":456,"name":"fixture-node","size":{"slug":"fixture-size"},"region":{"slug":"test-region"},"image":{"id":42},"created_at":"2026-01-01T00:00:00Z","tags":["fixture-tag"],"volume_ids":[],"backup_ids":[],"features":[]}}`, ""},
		{"missing_arrays", []string{"droplet", "123"}, "/v2/droplets/123", 200, `{"droplet":{"id":123,"name":"fixture-node","size":{"slug":"fixture-size"},"region":{"slug":"test-region"},"image":{"id":42},"created_at":"2026-01-01T00:00:00Z","tags":["fixture-tag"],"volume_ids":[],"features":[]}}`, ""},
		{"missing_total", []string{"droplets-by-tag", "fixture:owner"}, "/v2/droplets", 200, `{"droplets":[],"meta":{}}`, ""},
		{"list_404_not_absence", []string{"droplets-by-tag", "fixture:owner"}, "/v2/droplets", 404, `{"id":"not_found","message":"private-canary"}`, ""},
		{"untyped_404", []string{"droplet", "123"}, "/v2/droplets/123", 404, `{"id":"other","message":"private-canary"}`, ""},
		{"forbidden", []string{"droplet", "123"}, "/v2/droplets/123", 403, `{"id":"forbidden","message":"private-canary"}`, ""},
		{"redirect", []string{"account"}, "/v2/account", 302, `{"message":"private-canary"}`, ""},
		{"trailing", []string{"account"}, "/v2/account", 200, `{"account":{"status":"active","team":{"uuid":"fixture-team"}}} {}`, ""},
		{"duplicate", []string{"account"}, "/v2/account", 200, `{"account":{"status":"inactive","status":"active","team":{"uuid":"fixture-team"}}}`, ""},
		{"folded_duplicate", []string{"account"}, "/v2/account", 200, `{"account":{"status":"inactive","Status":"active","team":{"uuid":"fixture-team"}}}`, ""},
		{"unicode_folded_duplicate", []string{"account"}, "/v2/account", 200, `{"account":{"status":"inactive","\u017ftatus":"active","team":{"uuid":"fixture-team"}}}`, ""},
		{"folded_absence", []string{"droplet", "123"}, "/v2/droplets/123", 404, `{"id":"not_found","ID":"other"}`, ""},
		{"invalid_utf8", []string{"account"}, "/v2/account", 200, `{"account":{"status":"active","team":{"uuid":"fixture-` + string([]byte{0xff}) + `"}}}`, ""},
		{"oversized", []string{"account"}, "/v2/account", 200, `{"private":"` + strings.Repeat("x", inspectBodyLimit) + `"}`, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			transport, calls := inspectFixture(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != tc.path {
					t.Error("wrong provider route")
				}
				if tc.name == "empty_owner_census" || tc.name == "missing_total" || tc.name == "list_404_not_absence" {
					if q := r.URL.Query(); q.Get("tag_name") != "fixture:owner" || q.Get("page") != "1" || q.Get("per_page") != "200" {
						t.Error("wrong exact tag selector")
					}
				}
				if tc.name == "redirect" {
					w.Header().Set("Location", "https://evil.invalid/private-canary")
				}
				w.WriteHeader(tc.status)
				_, _ = fmt.Fprint(w, tc.body)
			})
			var out bytes.Buffer
			err := runInspect(context.Background(), tc.args, transport, &out)
			if len(*calls) != 1 {
				t.Fatalf("provider read count %d", len(*calls))
			}
			if tc.want == "" {
				if err == nil || err.Error() != errInspect.Error() || out.Len() != 0 {
					t.Fatal("unsafe observation accepted or leaked")
				}
			} else if err != nil || strings.TrimSpace(out.String()) != tc.want {
				t.Fatal("typed projection differs")
			}
		})
	}
}

func TestInspectCompleteSizeCatalog(t *testing.T) {
	for _, mode := range []string{"complete", "second_page_target", "duplicate_target", "duplicate_unrelated", "wrong_total", "foreign_next", "repeat_next", "second_failure", "missing_next", "missing_meta", "missing_second_meta", "full_final", "full_incomplete", "short_nonterminal", "short_complete"} {
		t.Run(mode, func(t *testing.T) {
			transport, calls := inspectFixture(t, func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				if r.URL.Path != "/v2/sizes" || q.Get("per_page") != "200" {
					t.Error("wrong sizes route")
				}
				page := q.Get("page")
				count, offset := 200, 0
				if page == "2" {
					count, offset = 111, 200
				} else if page != "1" {
					t.Error("unexpected page")
				}
				if page == "1" && mode == "short_nonterminal" {
					count = 199
				}
				if mode == "short_complete" {
					count = 1
				}
				rows := make([]map[string]any, 0, count)
				for i := 0; i < count; i++ {
					rows = append(rows, fixtureInspectSize(fmt.Sprintf("fixture-%d", offset+i)))
				}
				if page == "1" && mode != "second_page_target" || page == "2" && (mode == "second_page_target" || mode == "duplicate_target") {
					rows[0] = fixtureInspectSize("target")
				}
				if page == "2" && mode == "duplicate_unrelated" {
					rows[1] = fixtureInspectSize("fixture-1")
				}
				total := 311
				if mode == "short_complete" {
					total = 2
				}
				if mode == "full_final" {
					total = 200
				}
				if mode == "full_incomplete" {
					total = 201
				}
				if page == "2" && mode == "wrong_total" {
					total = 312
				}
				next := ""
				if page == "1" {
					next = "https://api.digitalocean.com/v2/sizes?page=2&per_page=200"
					switch mode {
					case "foreign_next":
						next = "https://evil.invalid/v2/sizes?page=2"
					case "repeat_next":
						next = "/v2/sizes?page=1"
					case "missing_next", "full_final", "full_incomplete":
						next = ""
					}
				}
				if page == "2" && mode == "second_failure" {
					w.WriteHeader(503)
					_, _ = fmt.Fprint(w, `{"message":"private-canary"}`)
					return
				}
				body := map[string]any{"sizes": rows, "meta": map[string]any{"total": total}, "links": map[string]any{"pages": map[string]any{"next": next}}}
				if mode == "missing_meta" && page == "1" || mode == "missing_second_meta" && page == "2" {
					delete(body, "meta")
				}
				_ = json.NewEncoder(w).Encode(body)
			})
			var out bytes.Buffer
			err := runInspect(t.Context(), []string{"size", "target"}, transport, &out)
			wantCalls := 2
			if mode == "foreign_next" || mode == "repeat_next" || mode == "missing_next" || mode == "missing_meta" || mode == "full_final" || mode == "full_incomplete" {
				wantCalls = 1
			}
			if len(*calls) != wantCalls {
				t.Fatalf("read count=%d want=%d", len(*calls), wantCalls)
			}
			if mode == "complete" || mode == "second_page_target" || mode == "full_final" || mode == "short_complete" {
				const want = `{"sizes":[{"slug":"target","available":true,"vcpus":8,"memory":16384,"disk":320,"regions":["test-region"],"price_hourly":0.14286,"price_monthly":96}],"meta":{"total":1}}`
				if err != nil || strings.TrimSpace(out.String()) != want {
					t.Fatal("complete unique size not observed")
				}
			} else {
				category := map[string]string{
					"duplicate_target": "row_duplicate", "duplicate_unrelated": "row_duplicate",
					"wrong_total": "page_total", "foreign_next": "page_links", "repeat_next": "page_links",
					"second_failure": "http_other", "missing_next": "page_total", "missing_meta": "page_total",
					"missing_second_meta": "page_total", "full_incomplete": "page_total", "short_nonterminal": "page_total",
				}[mode]
				stage := "page"
				if mode == "second_failure" {
					stage = "request"
				}
				want := fmt.Sprintf("{\"schema\":\"digitalocean.inspect-size-refusal.v1\",\"stage\":%q,\"category\":%q}\n", stage, category)
				if category == "" || err == nil || err.Error() != errInspect.Error() || out.String() != want {
					t.Fatal("unsafe catalog accepted or leaked")
				}
			}
		})
	}
}

func TestInspectCompleteOwnerCensus(t *testing.T) {
	for _, mode := range []string{"complete", "duplicate_id", "wrong_tag", "wrong_total", "missing_next", "second_failure"} {
		t.Run(mode, func(t *testing.T) {
			transport, calls := inspectFixture(t, func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				if r.URL.Path != "/v2/droplets" || q.Get("tag_name") != "fixture:owner" || q.Get("per_page") != "200" {
					t.Error("wrong scoped route")
				}
				page := q.Get("page")
				count, offset := 200, 0
				if page == "2" {
					count, offset = 1, 200
				} else if page != "1" {
					t.Error("unexpected page")
				}
				rows := make([]map[string]any, 0, count)
				for i := 0; i < count; i++ {
					rows = append(rows, fixtureInspectDroplet(offset+i+1, "fixture:owner"))
				}
				total, next := 201, ""
				if page == "1" && mode != "missing_next" {
					next = "/v2/droplets?page=2&per_page=200&tag_name=fixture%3Aowner"
				}
				if page == "2" {
					switch mode {
					case "duplicate_id":
						rows[0]["id"] = 1
					case "wrong_tag":
						rows[0]["tags"] = []string{"other"}
					case "wrong_total":
						total = 202
					case "second_failure":
						w.WriteHeader(503)
						_, _ = fmt.Fprint(w, `{"message":"private-canary"}`)
						return
					}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"droplets": rows, "meta": map[string]any{"total": total}, "links": map[string]any{"pages": map[string]any{"next": next}}})
			})
			var out bytes.Buffer
			err := runInspect(t.Context(), []string{"droplets-by-tag", "fixture:owner"}, transport, &out)
			wantCalls := 2
			if mode == "missing_next" {
				wantCalls = 1
			}
			if len(*calls) != wantCalls {
				t.Fatal("unexpected provider read count")
			}
			if mode == "complete" {
				var result struct {
					Droplets []inspectDroplet `json:"droplets"`
					Meta     inspectMeta      `json:"meta"`
				}
				if err != nil || json.Unmarshal(out.Bytes(), &result) != nil || result.Meta.Total != 201 || len(result.Droplets) != 201 ||
					result.Droplets[0].ID != 1 || result.Droplets[200].ID != 201 || strings.Contains(out.String(), "private-canary") {
					t.Fatal("incomplete/unsafe tag projection")
				}
			} else if err == nil || out.Len() != 0 || err.Error() != errInspect.Error() {
				t.Fatal("unsafe tag census accepted")
			}
		})
	}
}

func TestInspectInvalidSelectorsNeverRead(t *testing.T) {
	for _, args := range [][]string{{}, {"delete", "123"}, {"account", "extra"}, {"droplet", "0123"}, {"droplet", "0"}, {"droplet", "9007199254740992"}, {"droplets-by-tag", "tag&other=all"}, {"image", "../account"}, {"size", "https://evil.invalid"}} {
		var out bytes.Buffer
		transport := inspectRoundTripFunc(func(*http.Request) (*http.Response, error) { t.Fatal("invalid command read provider"); return nil, nil })
		if err := runInspect(t.Context(), args, transport, &out); err != errInspectArgs || out.Len() != 0 {
			t.Fatal("invalid command not rejected")
		}
	}
}

func TestInspectSizeInvocationAndTransportRefusal(t *testing.T) {
	var out bytes.Buffer
	const credentials = "{\"schema\":\"digitalocean.inspect-size-refusal.v1\",\"stage\":\"invocation\",\"category\":\"credential_unavailable\"}\n"
	if err := RunInspectCLI(t.Context(), []string{"size", "target"}, "", &out); err != errInspect || out.String() != credentials {
		t.Fatal("missing credential was not classified")
	}
	out.Reset()
	transport := inspectRoundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, fmt.Errorf("private-canary")
	})
	const unavailable = "{\"schema\":\"digitalocean.inspect-size-refusal.v1\",\"stage\":\"request\",\"category\":\"transport\"}\n"
	if err := runInspect(t.Context(), []string{"size", "target"}, transport, &out); err != errInspect || out.String() != unavailable {
		t.Fatal("transport failure was not classified")
	}
}

func TestInspectSizeAdditionalClosedRefusals(t *testing.T) {
	for _, tc := range []struct {
		name, stage, category string
	}{
		{"page_bound", "page", "page_bound"},
		{"sdk_shape", "request", "request_unproved"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			transport, calls := inspectFixture(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v2/sizes" || r.URL.Query().Get("page") != "1" || r.URL.Query().Get("per_page") != "200" {
					t.Error("wrong size route")
				}
				if tc.name == "sdk_shape" {
					_, _ = fmt.Fprint(w, `{"sizes":{"private-canary":"invalid"},"meta":{"total":1}}`)
					return
				}
				rows := make([]map[string]any, 0, 201)
				for i := range 201 {
					rows = append(rows, fixtureInspectSize(fmt.Sprintf("fixture-%d", i)))
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"sizes": rows, "meta": map[string]any{"total": 201}})
			})
			var out bytes.Buffer
			err := runInspect(t.Context(), []string{"size", "target"}, transport, &out)
			want := fmt.Sprintf("{\"schema\":\"digitalocean.inspect-size-refusal.v1\",\"stage\":%q,\"category\":%q}\n", tc.stage, tc.category)
			if err != errInspect || out.String() != want || len(*calls) != 1 {
				t.Fatal("expected bounded closed size refusal")
			}
		})
	}
}
