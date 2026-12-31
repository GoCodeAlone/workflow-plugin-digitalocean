package internal

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

func TestInspectSizeClosedRefusal(t *testing.T) {
	const target = "target"
	for _, tc := range []struct {
		name, stage, category string
		status                int
		calls                 int
	}{
		{"unauthorized", "request", "http_401", 401, 1},
		{"forbidden", "request", "http_403", 403, 1},
		{"rate_limited", "request", "http_429", 429, 1},
		{"server", "request", "http_other", 503, 1},
		{"malformed", "request", "wire_shape", 200, 1},
		{"missing_total", "page", "page_total", 200, 1},
		{"total_drift", "page", "page_total", 200, 2},
		{"foreign_next", "page", "page_links", 200, 1},
		{"duplicate", "page", "row_duplicate", 200, 2},
		{"invalid_slug", "page", "row_identity", 200, 2},
		{"missing_target", "selection", "target_absent", 200, 2},
		{"invalid_target", "selection", "target_invalid", 200, 2},
		{"second_forbidden", "request", "http_403", 200, 2},
		{"complete", "", "", 200, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			transport, calls := inspectFixture(t, func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				page := q.Get("page")
				if r.URL.Path != "/v2/sizes" || q.Get("per_page") != "200" || (page != "1" && page != "2") {
					t.Error("unexpected size route or page")
				}
				if tc.status != 200 || (tc.name == "second_forbidden" && page == "2") {
					status := tc.status
					if tc.name == "second_forbidden" {
						status = 403
					}
					w.WriteHeader(status)
					_, _ = fmt.Fprint(w, `{"id":"provider-error","message":"private-canary"}`)
					return
				}
				if tc.name == "malformed" {
					_, _ = fmt.Fprint(w, `{"sizes":[],"meta":{"total":0},"private":"private-canary"} {}`)
					return
				}
				count, offset, total := 200, 0, 311
				next := "https://api.digitalocean.com/v2/sizes?page=2&per_page=200"
				if page == "2" {
					count, offset, next = 111, 200, ""
				}
				rows := make([]map[string]any, 0, count)
				for i := range count {
					rows = append(rows, fixtureInspectSize(fmt.Sprintf("fixture-%d", offset+i)))
				}
				if page == "2" && tc.name != "missing_target" {
					rows[0] = fixtureInspectSize(target)
				}
				if page == "2" {
					switch tc.name {
					case "total_drift":
						total++
					case "duplicate":
						rows[1] = fixtureInspectSize("fixture-1")
					case "invalid_slug":
						rows[1] = fixtureInspectSize("")
					case "invalid_target":
						rows[0]["disk"] = 0
					}
				}
				if tc.name == "foreign_next" {
					next = "https://evil.invalid/v2/sizes?page=2"
				}
				body := map[string]any{"sizes": rows, "meta": map[string]any{"total": total}, "links": map[string]any{"pages": map[string]any{"next": next}}}
				if tc.name == "missing_total" {
					body["meta"] = map[string]any{}
				}
				_ = json.NewEncoder(w).Encode(body)
			})
			var out bytes.Buffer
			err := runInspect(t.Context(), []string{"size", target}, transport, &out)
			if len(*calls) != tc.calls {
				t.Fatalf("read count=%d want=%d", len(*calls), tc.calls)
			}
			if tc.name == "complete" {
				const want = `{"sizes":[{"slug":"target","available":true,"vcpus":8,"memory":16384,"disk":320,"regions":["test-region"],"price_hourly":0.14286,"price_monthly":96}],"meta":{"total":1}}`
				if err != nil || strings.TrimSpace(out.String()) != want {
					t.Fatal("complete catalog success changed")
				}
				return
			}
			want := fmt.Sprintf("{\"schema\":\"digitalocean.inspect-size-refusal.v1\",\"stage\":%q,\"category\":%q}\n", tc.stage, tc.category)
			if !errors.Is(err, errInspect) || out.String() != want || strings.Contains(out.String(), "private-canary") || strings.Contains(err.Error(), "private-canary") {
				t.Fatal("closed size refusal absent or wrong")
			}
		})
	}
}

func TestInspectSizeClosedDeadline(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	transport := inspectRoundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("cancelled command read provider")
		return nil, nil
	})
	var out bytes.Buffer
	err := runInspect(ctx, []string{"size", "target"}, transport, &out)
	const want = "{\"schema\":\"digitalocean.inspect-size-refusal.v1\",\"stage\":\"request\",\"category\":\"deadline\"}\n"
	if !errors.Is(err, errInspect) || out.String() != want {
		t.Fatal("closed deadline refusal absent or wrong")
	}
}
