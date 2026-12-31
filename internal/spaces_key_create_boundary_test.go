package internal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	pb "github.com/GoCodeAlone/workflow/plugin/external/proto"
	sdk "github.com/GoCodeAlone/workflow/plugin/external/sdk"
	"github.com/digitalocean/godo"
	"golang.org/x/oauth2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

// Both allowed destinations are test-owned loopback servers. The SDK
// still originates the normal DigitalOcean URL and uses its initialized
// OAuth2 transport. In particular a cross-origin redirect cannot be hidden
// by remapping every host to the first fixture.
type spacesCreateBoundaryTransport struct {
	origin, redirected *httptest.Server
}

func (t spacesCreateBoundaryTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	var target *httptest.Server
	if req.URL.Scheme == "https" && req.URL.Host == "api.digitalocean.com" {
		target = t.origin
	} else if req.URL.Scheme == "http" && req.URL.Host == t.redirected.Listener.Addr().String() {
		target = t.redirected
	} else {
		return nil, errors.New("refused synthetic destination")
	}
	clone := req.Clone(req.Context())
	u := *clone.URL
	u.Scheme, u.Host = "http", target.Listener.Addr().String()
	clone.URL = &u
	clone.Host = u.Host
	return target.Client().Transport.RoundTrip(clone)
}

// Calls the actual registered ResourceDriver gRPC service, which dispatches
// to the real SpacesKeyDriver and initialized godo SDK. The synthetic
// credential is never sent outside the owned local transport. Existing
// valid controls must pass; invalid preflight must send no POST, and any
// unqualified post-send response must yield no typed output, no cleanup,
// no retry, and no private value in logs/errors.
func TestSpacesKeyCreateRequiresExactOneTimeEvidence(t *testing.T) {
	for _, mode := range []string{
		"valid_full", "valid_bucket", "valid_reordered_grants",
		"request_missing_grants", "request_unknown_grant", "request_missing_bucket", "request_fullaccess_bucket", "request_duplicate_grant", "request_wrong_type",
		"missing_secret", "empty_secret", "missing_access", "wrong_name", "missing_created", "invalid_created", "missing_grants", "wrong_grants", "null_grant", "duplicate_access_alias", "malformed_json", "trailing_json", "invalid_utf8", "oversized", "unexpected_status", "raw_error", "lost_reply", "redirect", "expired_before_send", "deadline_after_send",
	} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv(EnvDebugAPI, "1")
			var posts, other, redirects atomic.Int32
			redirectTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { redirects.Add(1); w.WriteHeader(http.StatusForbidden) }))
			defer redirectTarget.Close()
			grant := func(permission, bucket string) map[string]any {
				g := map[string]any{"permission": permission}
				if bucket != "" {
					g["bucket"] = bucket
				}
				return g
			}
			requestGrants := []any{grant("fullaccess", "")}
			wantGrants := []any{grant("fullaccess", "")}
			switch mode {
			case "valid_bucket":
				requestGrants = []any{grant("readwrite", "fixture-bucket")}
				wantGrants = []any{grant("readwrite", "fixture-bucket")}
			case "valid_reordered_grants":
				requestGrants = []any{grant("read", "fixture-alpha"), grant("readwrite", "fixture-beta")}
				wantGrants = []any{grant("readwrite", "fixture-beta"), grant("read", "fixture-alpha")}
			case "request_missing_grants":
				requestGrants = nil
			case "request_unknown_grant":
				requestGrants = []any{grant("unknown", "fixture-bucket")}
			case "request_missing_bucket":
				requestGrants = []any{grant("read", "")}
			case "request_fullaccess_bucket":
				requestGrants = []any{grant("fullaccess", "fixture-bucket")}
			case "request_duplicate_grant":
				requestGrants = []any{grant("fullaccess", ""), grant("fullaccess", "")}
			}
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/v2/spaces/keys" {
					other.Add(1)
					w.WriteHeader(http.StatusMethodNotAllowed)
					return
				}
				posts.Add(1)
				if r.Header.Get("Authorization") != "Bearer synthetic-create-token" {
					t.Error("initialized SDK credential was not preserved")
				}
				var submitted godo.SpacesKeyCreateRequest
				if err := json.NewDecoder(r.Body).Decode(&submitted); err != nil {
					t.Error("unexpected request encoding")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				if !strings.HasPrefix(mode, "request_") {
					expectedJSON, _ := json.Marshal(requestGrants)
					var expected []*godo.Grant
					_ = json.Unmarshal(expectedJSON, &expected)
					actualJSON, _ := json.Marshal(submitted.Grants)
					canonicalJSON, _ := json.Marshal(expected)
					if submitted.Name != "fixture-key" || string(actualJSON) != string(canonicalJSON) {
						t.Error("declared grant/name changed on actual provider request")
					}
				}
				w.Header().Set("Content-Type", "application/json")
				key := map[string]any{"name": "fixture-key", "access_key": "SYNTHETIC_ACCESS_CANARY", "secret_key": "synthetic-one-time-canary", "created_at": "2026-01-01T00:00:00Z", "grants": wantGrants}
				status := http.StatusCreated
				switch mode {
				case "missing_secret":
					delete(key, "secret_key")
				case "empty_secret":
					key["secret_key"] = ""
				case "missing_access":
					delete(key, "access_key")
				case "wrong_name":
					key["name"] = "other-key"
				case "missing_created":
					delete(key, "created_at")
				case "invalid_created":
					key["created_at"] = "not-a-time"
				case "missing_grants":
					delete(key, "grants")
				case "wrong_grants":
					key["grants"] = []any{grant("readwrite", "other-bucket")}
				case "null_grant":
					key["grants"] = []any{nil}
				case "duplicate_access_alias":
					w.WriteHeader(status)
					_, _ = fmt.Fprint(w, `{"key":{"name":"fixture-key","access_key":"SYNTHETIC_ACCESS_CANARY","Access_Key":"OTHER_ID","secret_key":"synthetic-one-time-canary","created_at":"2026-01-01T00:00:00Z","grants":[{"permission":"fullaccess"}]}}`)
					return
				case "malformed_json":
					w.WriteHeader(status)
					_, _ = fmt.Fprint(w, `{"key":`)
					return
				case "trailing_json":
					w.WriteHeader(status)
					_ = json.NewEncoder(w).Encode(map[string]any{"key": key})
					_, _ = fmt.Fprint(w, `{}`)
					return
				case "invalid_utf8":
					w.WriteHeader(status)
					data, _ := json.Marshal(map[string]any{"key": key, "extra": "invalid-UTF8"})
					data = []byte(strings.Replace(string(data), "invalid-UTF8", string([]byte{0xff}), 1))
					_, _ = w.Write(data)
					return
				case "oversized":
					key["extra"] = strings.Repeat("x", 1<<20)
				case "unexpected_status":
					status = http.StatusOK
				case "raw_error":
					w.WriteHeader(http.StatusBadRequest)
					_, _ = fmt.Fprint(w, `{"message":"synthetic-private-body-canary SYNTHETIC_ACCESS_CANARY synthetic-one-time-canary"}`)
					return
				case "deadline_after_send":
					<-r.Context().Done()
					return
				case "lost_reply":
					hijacker, ok := w.(http.Hijacker)
					if !ok {
						t.Error("fixture did not support response loss")
						return
					}
					conn, _, err := hijacker.Hijack()
					if err != nil {
						t.Error("fixture response loss failed")
						return
					}
					_ = conn.Close()
					return
				case "redirect":
					w.Header().Set("Location", redirectTarget.URL+"/v2/spaces/keys")
					w.WriteHeader(http.StatusTemporaryRedirect)
					return
				}
				w.WriteHeader(status)
				_ = json.NewEncoder(w).Encode(map[string]any{"key": key})
			}))
			defer origin.Close()
			p := NewDOProvider()
			ctx := context.WithValue(t.Context(), oauth2.HTTPClient, &http.Client{Transport: spacesCreateBoundaryTransport{origin: origin, redirected: redirectTarget}})
			if err := p.Initialize(ctx, map[string]any{"token": "synthetic-create-token", "region": "nyc3"}); err != nil {
				t.Fatal(err)
			}
			listener := bufconn.Listen(iacServerTestBufSize)
			t.Cleanup(func() { _ = listener.Close() })
			server := grpc.NewServer()
			if err := sdk.RegisterAllIaCProviderServices(server, newDOIaCServer(p)); err != nil {
				t.Fatal(err)
			}
			go func() { _ = server.Serve(listener) }()
			t.Cleanup(server.Stop)
			conn, err := grpc.NewClient("passthrough:///spaces-create", grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }), grpc.WithTransportCredentials(insecure.NewCredentials()))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = conn.Close() })
			driver := pb.NewResourceDriverClient(conn)
			conf := map[string]any{"name": "fixture-key"}
			if requestGrants != nil {
				conf["grants"] = requestGrants
			}
			configJSON, err := json.Marshal(conf)
			if err != nil {
				t.Fatal(err)
			}
			specType := "infra.spaces_key"
			if mode == "request_wrong_type" {
				specType = "infra.other"
			}
			reader, writer, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer reader.Close()
			previous := os.Stderr
			os.Stderr = writer
			var result *pb.ResourceCreateResponse
			var createErr error
			func() {
				defer func() { os.Stderr = previous; _ = writer.Close() }()
				deadline := iacServerTestRPCDeadline
				if mode == "expired_before_send" {
					deadline = -time.Second
				}
				if mode == "deadline_after_send" {
					deadline = 2 * time.Second
				}
				work, cancel := context.WithTimeout(t.Context(), deadline)
				defer cancel()
				result, createErr = driver.Create(work, &pb.ResourceCreateRequest{ResourceType: "infra.spaces_key", Spec: &pb.ResourceSpec{Name: "fixture-key", Type: specType, ConfigJson: configJSON}})
				// Wait for the actual registered handler to settle after a caller
				// deadline before restoring process diagnostics.
				server.GracefulStop()
			}()
			diagnostic, err := io.ReadAll(reader)
			if err != nil {
				t.Fatal(err)
			}
			for _, canary := range []string{"synthetic-create-token", "synthetic-private-body-canary", "SYNTHETIC_ACCESS_CANARY", "synthetic-one-time-canary"} {
				if strings.Contains(string(diagnostic), canary) || (createErr != nil && strings.Contains(createErr.Error(), canary)) {
					t.Error("sensitive provider data escaped to diagnostic")
				}
			}
			wantPosts := int32(1)
			if strings.HasPrefix(mode, "request_") || mode == "expired_before_send" {
				wantPosts = 0
			}
			if posts.Load() != wantPosts || other.Load() != 0 || redirects.Load() != 0 {
				t.Errorf("unexpected effect count: POST=%d want=%d other=%d redirect=%d", posts.Load(), wantPosts, other.Load(), redirects.Load())
			}
			if strings.HasPrefix(mode, "valid_") {
				out := result.GetOutput()
				if createErr != nil || out == nil || out.GetProviderId() != "SYNTHETIC_ACCESS_CANARY" || out.GetName() != "fixture-key" || out.GetType() != "infra.spaces_key" || len(out.GetSensitive()) != 2 || !out.GetSensitive()["access_key"] || !out.GetSensitive()["secret_key"] {
					t.Fatal("qualified typed output unavailable")
				}
				var fields map[string]json.RawMessage
				if json.Unmarshal(out.GetOutputsJson(), &fields) != nil || string(fields["access_key"]) != `"SYNTHETIC_ACCESS_CANARY"` || string(fields["secret_key"]) != `"synthetic-one-time-canary"` || string(fields["created_at"]) != `"2026-01-01T00:00:00Z"` {
					t.Fatal("qualified one-time output was incomplete")
				}
				var gotGrants []map[string]any
				if json.Unmarshal(fields["grants"], &gotGrants) != nil || len(gotGrants) != len(wantGrants) {
					t.Fatal("qualified grant evidence missing")
				}
				for i, wanted := range wantGrants {
					want := wanted.(map[string]any)
					bucket, _ := want["bucket"].(string)
					if len(gotGrants[i]) != 2 || gotGrants[i]["permission"] != want["permission"] || gotGrants[i]["bucket"] != bucket {
						t.Fatal("qualified grant evidence changed")
					}
				}
			} else {
				if createErr == nil || result != nil {
					t.Error("unqualified create emitted typed success or deletion identity")
				}
				wantCode := codes.Unknown
				if strings.HasPrefix(mode, "request_") {
					wantCode = codes.InvalidArgument
				}
				if mode == "expired_before_send" || mode == "deadline_after_send" {
					wantCode = codes.DeadlineExceeded
				}
				if status.Code(createErr) != wantCode {
					t.Errorf("typed create disposition=%s want=%s", status.Code(createErr), wantCode)
				}
			}
		})
	}
}
