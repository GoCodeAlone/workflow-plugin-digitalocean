package internal

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/GoCodeAlone/workflow-plugin-digitalocean/internal/drivers"
)

func TestGuardedAppPlanClosedRefusal(t *testing.T) {
	for _, tc := range []struct {
		mode, stage, category string
		appReads, depReads int32
	}{
		{"exact", "", "", 1, 1},
		{"arguments", "invocation", "invalid_arguments", 0, 0},
		{"credential", "invocation", "credential_unavailable", 0, 0},
		{"missing_file", "invocation", "intent_file", 0, 0},
		{"invalid_intent", "intent", "invalid_intent", 0, 0},
		{"app_auth", "app_read", "http_authorization", 1, 0},
		{"deployment_rate", "deployment_read", "http_rate_limited", 1, 1},
		{"raw_app_shape", "projection", "raw_app_shape", 1, 1},
		{"app_identity", "projection", "app_identity", 1, 1},
		{"active_pointer", "projection", "active_pointer", 1, 1},
		{"deployment_identity", "projection", "deployment_identity", 1, 1},
		{"preimage", "projection", "preimage_digest", 1, 1},
		{"pointer_digest", "projection", "pointer_digest", 1, 1},
		{"secret_envelope", "projection", "secret_envelope", 1, 1},
		{"image_selector", "projection", "image_selector", 1, 1},
		{"env_pin", "projection", "env_pin", 1, 1},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			intent := guardedCLIIntent()
			spec := cliFixtureSpec
			switch tc.mode {
			case "invalid_intent":
				intent.Targets[0].NextDigest = intent.Targets[0].ExpectedDigest
			case "preimage":
				intent.ExpectedSpecSHA256 = strings.Repeat("b", 64)
			case "secret_envelope":
				spec = strings.Replace(spec, "EV[1:YWJj:ZGVm]", "RAW-CANARY-SECRET", 1)
				var obj any
				if err := json.Unmarshal([]byte(spec), &obj); err != nil { t.Fatal(err) }
				raw, err := json.Marshal(obj)
				if err != nil { t.Fatal(err) }
				intent.ExpectedSpecSHA256 = fmt.Sprintf("%x", sha256.Sum256(append(raw, '\n')))
			case "image_selector":
				intent.Targets[0].ExpectedDigest = "sha256:" + strings.Repeat("e", 64)
			case "env_pin":
				intent.EnvPin.ExpectedSHA256 = strings.Repeat("e", 64)
			}
			path := filepath.Join(t.TempDir(), "intent.json")
			if tc.mode != "missing_file" { writeGuardedFixture(t, path, intent) }
			var appReads, depReads, puts atomic.Int32
			base := guardedCLIFixture(t, func(w http.ResponseWriter, r *http.Request) {
				appPath := "/v2/apps/" + cliFixtureApp
				if r.Method != "GET" {
					puts.Add(1)
					t.Error("plan attempted write")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				switch r.URL.Path {
				case appPath:
					appReads.Add(1)
					switch tc.mode {
					case "app_auth":
						w.WriteHeader(http.StatusForbidden)
						fmt.Fprint(w, `{"message":"RAW-CANARY"}`)
						return
					case "raw_app_shape":
						fmt.Fprint(w, `{"app":{}}`)
						return
					}
					body := guardedCLIApp(spec)
					switch tc.mode {
					case "app_identity":
						body = strings.Replace(body, cliFixtureApp, cliFixtureHistorical, 1)
					case "active_pointer":
						body = strings.Replace(body, cliFixtureActive, cliFixtureHistorical, 1)
					case "pointer_digest":
						body = strings.Replace(body, `"phase":"ACTIVE"}`, `"phase":"ACTIVE","spec":{"name":"other"}}`, 1)
					}
					fmt.Fprint(w, body)
				case appPath + "/deployments/" + cliFixtureActive:
					depReads.Add(1)
					if tc.mode == "deployment_rate" {
						w.WriteHeader(http.StatusTooManyRequests)
						fmt.Fprint(w, `{"message":"RAW-CANARY"}`)
						return
					}
					id := cliFixtureActive
					if tc.mode == "deployment_identity" { id = cliFixtureHistorical }
					fmt.Fprint(w, guardedCLIDeployment(id, "ACTIVE", spec))
				default:
					t.Error("unexpected GET path")
					w.WriteHeader(http.StatusBadRequest)
				}
			})
			args := []string{"plan", "--intent", path}
			if tc.mode == "arguments" { args = []string{"plan"} }
			var out bytes.Buffer
			var err error
			if tc.mode == "credential" {
				err = RunGuardedAppCLI(context.Background(), args, "", &out)
			} else {
				err = runGuardedAppCLI(t.Context(), args, base, &out)
			}
			if appReads.Load() != tc.appReads || depReads.Load() != tc.depReads || puts.Load() != 0 {
				t.Fatalf("unexpected plan effects app=%d deployment=%d write=%d", appReads.Load(), depReads.Load(), puts.Load())
			}
			if tc.stage == "" {
				var plan drivers.GuardedAppImagePlan
				if err != nil || json.Unmarshal(out.Bytes(), &plan) != nil || plan.PreimageSHA256 != cliFixturePre || plan.PostimageSHA256 != cliFixturePost {
					t.Fatal("exact plan failed")
				}
				return
			}
			want := fmt.Sprintf("{\"version\":\"digitalocean.guarded-app-image-plan-refusal.v1\",\"stage\":%q,\"category\":%q}\n", tc.stage, tc.category)
			if err == nil || out.String() != want || strings.Contains(err.Error(), "RAW-CANARY") {
				t.Fatalf("wrong closed plan refusal %s:%s", tc.stage, tc.category)
			}
		})
	}
}
