package internal

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/GoCodeAlone/workflow/interfaces"
	pb "github.com/GoCodeAlone/workflow/plugin/external/proto"
	"golang.org/x/oauth2"
)

func TestSpacesKeyInventoryRequiresCompleteTypedEvidence(t *testing.T) {
	for _, mode := range []string{
		"complete_two_short_pages", "empty_complete", "missing_meta", "missing_total", "total_drift",
		"duplicate_id", "null_row", "missing_rows", "foreign_next", "cyclic_next",
		"short_terminal_total", "second_page_failure", "folded_duplicate", "oversized",
		"invalid_id", "missing_created", "redirect", "nonterminal_cap",
		"grant_fullaccess", "grant_bucket", "grant_null", "grant_unknown", "grant_missing_bucket", "grant_contradiction",
	} {
		t.Run(mode, func(t *testing.T) {
			var count atomic.Int32
			var redirectTargetCalls atomic.Int32
			redirectTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				redirectTargetCalls.Add(1)
				w.WriteHeader(http.StatusForbidden)
			}))
			defer redirectTarget.Close()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls := int(count.Add(1))
				if r.Header.Get("Authorization") != "Bearer synthetic-inventory-token" {
					t.Error("initialized SDK bearer was not preserved")
				}
				if r.Method != http.MethodGet || r.URL.Path != "/v2/spaces/keys" || r.URL.Query().Get("per_page") != "200" {
					t.Error("unexpected provider request")
				}
				if (mode != "nonterminal_cap" && calls > 2) || calls > 8 {
					t.Error("pagination exceeded fixture bound")
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				d := map[string]any{"name": "fixture-key", "access_key": fmt.Sprintf("AK_TEST_%d", calls), "created_at": "2026-01-01T00:00:00Z", "secret_key": "private-canary"}
				rows := []any{d}
				total, next := 2, ""
				if calls == 1 {
					next = "/v2/spaces/keys?page=2&per_page=200"
				}
				switch mode {
				case "empty_complete":
					rows, total, next = []any{}, 0, ""
				case "missing_meta", "missing_total", "missing_rows":
					rows, total, next = []any{}, 0, ""
				case "total_drift":
					if calls == 2 {
						total = 3
					}
				case "duplicate_id":
					if calls == 2 {
						d["access_key"] = "AK_TEST_1"
					}
				case "null_row":
					rows, total, next = []any{nil}, 1, ""
				case "foreign_next":
					if calls == 1 {
						next = "https://foreign.invalid/v2/spaces/keys?page=2"
					}
				case "cyclic_next":
					if calls == 1 {
						next = "/v2/spaces/keys?page=1"
					}
				case "short_terminal_total":
					next = ""
				case "second_page_failure":
					if calls == 2 {
						w.WriteHeader(http.StatusForbidden)
						_, _ = fmt.Fprint(w, `{"message":"private-canary"}`)
						return
					}
				case "folded_duplicate":
					_, _ = fmt.Fprint(w, `{"keys":[{"name":"fixture-key","access_key":"AK_TEST_1","Access_key":"AK_OTHER","created_at":"2026-01-01T00:00:00Z"}],"meta":{"total":1}}`)
					return
				case "invalid_id":
					d["access_key"], total, next = "../other", 1, ""
				case "missing_created":
					delete(d, "created_at")
					total, next = 1, ""
				case "redirect":
					w.Header().Set("Location", redirectTarget.URL+"/private-canary")
					w.WriteHeader(http.StatusFound)
					_, _ = fmt.Fprint(w, `{"message":"private-canary"}`)
					return
				case "nonterminal_cap":
					total, next = 9, fmt.Sprintf("/v2/spaces/keys?page=%d", calls+1)
				case "grant_fullaccess":
					d["grants"], total, next = []any{map[string]any{"permission": "fullaccess"}}, 1, ""
				case "grant_bucket":
					d["grants"], total, next = []any{map[string]any{"permission": "readwrite", "bucket": "fixture-bucket"}}, 1, ""
				case "grant_null":
					d["grants"], total, next = []any{nil}, 1, ""
				case "grant_unknown":
					d["grants"], total, next = []any{map[string]any{"permission": "unknown"}}, 1, ""
				case "grant_missing_bucket":
					d["grants"], total, next = []any{map[string]any{"permission": "read"}}, 1, ""
				case "grant_contradiction":
					d["grants"], total, next = []any{map[string]any{"permission": "fullaccess", "bucket": "fixture-bucket"}}, 1, ""
				case "oversized":
					_, _ = fmt.Fprint(w, `{"keys":[],"meta":{"total":0},"private":"`+strings.Repeat("x", 1<<20)+`"}`)
					return
				}
				body := map[string]any{"keys": rows, "meta": map[string]any{"total": total}, "links": map[string]any{"pages": map[string]any{"next": next}}}
				if mode == "missing_meta" {
					delete(body, "meta")
				}
				if mode == "missing_total" {
					body["meta"] = map[string]any{}
				}
				if mode == "missing_rows" {
					delete(body, "keys")
				}
				_ = json.NewEncoder(w).Encode(body)
			}))
			defer srv.Close()
			redirects := 0
			srv.Client().CheckRedirect = func(*http.Request, []*http.Request) error {
				redirects++
				return http.ErrUseLastResponse
			}
			p := newDOProviderForTest(t, srv)
			p.client.HTTPClient.Transport = &oauth2.Transport{Source: &tokenSource{token: "synthetic-inventory-token"}, Base: p.client.HTTPClient.Transport}
			if mode == "second_page_failure" {
				p.client.HTTPClient.Transport = newLoggingRoundTripper(p.client.HTTPClient.Transport)
			}
			var diagnostic string
			var outs []*interfaces.ResourceOutput
			var err error
			if mode == "second_page_failure" {
				r, w, pipeErr := os.Pipe()
				if pipeErr != nil {
					t.Fatal(pipeErr)
				}
				defer r.Close()
				previous := os.Stderr
				os.Stderr = w
				func() {
					defer func() { os.Stderr = previous; _ = w.Close() }()
					outs, err = p.EnumerateAll(context.Background(), "infra.spaces_key")
				}()
				log, readErr := io.ReadAll(r)
				if readErr != nil {
					t.Fatal(readErr)
				}
				diagnostic = string(log)
			} else {
				outs, err = p.EnumerateAll(context.Background(), "infra.spaces_key")
			}
			calls := int(count.Load())
			if redirectTargetCalls.Load() != 0 || diagnostic != "" {
				t.Fatal("inventory followed redirect or logged private provider content")
			}
			switch mode {
			case "complete_two_short_pages":
				if err != nil || len(outs) != 2 || calls != 2 || outs[0].ProviderID != "AK_TEST_1" || outs[1].ProviderID != "AK_TEST_2" {
					t.Fatal("complete typed census did not preserve exact IDs")
				}
				for _, out := range outs {
					if out.Type != "infra.spaces_key" || out.Name != "fixture-key" || !out.Sensitive["access_key"] || out.Outputs["secret_key"] != nil {
						t.Fatal("typed census lost metadata or emitted secret")
					}
				}
			case "grant_fullaccess", "grant_bucket":
				if err != nil || len(outs) != 1 || calls != 1 {
					t.Fatal("valid exact grant was refused")
				}
				grants, ok := outs[0].Outputs["grants"].([]map[string]any)
				if !ok || len(grants) != 1 {
					t.Fatal("valid grant metadata lost")
				}
				wantPermission, wantBucket := "fullaccess", ""
				if mode == "grant_bucket" {
					wantPermission, wantBucket = "readwrite", "fixture-bucket"
				}
				if grants[0]["permission"] != wantPermission || grants[0]["bucket"] != wantBucket {
					t.Fatal("grant metadata changed")
				}
			case "empty_complete":
				if err != nil || len(outs) != 0 || calls != 1 {
					t.Fatal("explicit complete empty census was refused")
				}
			default:
				wantCalls := 1
				if mode == "total_drift" || mode == "duplicate_id" || mode == "second_page_failure" {
					wantCalls = 2
				}
				if mode == "nonterminal_cap" {
					wantCalls = 8
				}
				if err == nil || len(outs) != 0 || calls != wantCalls || redirects != 0 || strings.Contains(err.Error(), "private-canary") {
					t.Errorf("ambiguous inventory did not fail closed: calls=%d output_count=%d error_present=%t", calls, len(outs), err != nil)
				}
			}
		})
	}
}

func TestSpacesKeyInventoryTypedHandlerNoPartialResult(t *testing.T) {
	for _, fail := range []bool{false, true} {
		name := "complete"
		if fail {
			name = "second_page_refusal"
		}
		t.Run(name, func(t *testing.T) {
			var requests atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := requests.Add(1)
				if r.Method != http.MethodGet || r.URL.Path != "/v2/spaces/keys" || n < 1 || n > 2 {
					t.Error("unexpected inventory request")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				if fail && n == 2 {
					w.WriteHeader(http.StatusForbidden)
					return
				}
				next := ""
				if n == 1 {
					next = "/v2/spaces/keys?page=2&per_page=200"
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"keys": []any{map[string]any{"name": "typed-credential", "access_key": fmt.Sprintf("AK_TYPED_%d", n), "created_at": "2026-01-01T00:00:00Z", "secret_key": "private-canary"}}, "meta": map[string]any{"total": 2}, "links": map[string]any{"pages": map[string]any{"next": next}}})
			}))
			defer srv.Close()
			typed := newDOIaCServer(newDOProviderForTest(t, srv))
			result, err := typed.EnumerateAll(t.Context(), &pb.EnumerateAllRequest{ResourceType: "infra.spaces_key"})
			if requests.Load() != 2 {
				t.Fatal("typed handler did not complete expected page requests")
			}
			if fail {
				if err == nil || result != nil {
					t.Fatal("typed handler emitted incomplete rows")
				}
				return
			}
			if err != nil || len(result.GetOutputs()) != 2 {
				t.Fatal("complete typed handler result unavailable")
			}
			for i, out := range result.GetOutputs() {
				if out.GetName() != "typed-credential" || out.GetType() != "infra.spaces_key" || out.GetProviderId() != fmt.Sprintf("AK_TYPED_%d", i+1) || !out.GetSensitive()["access_key"] || strings.Contains(string(out.GetOutputsJson()), "private-canary") {
					t.Fatal("typed handler lost exact row or exposed secret")
				}
			}
		})
	}
}
