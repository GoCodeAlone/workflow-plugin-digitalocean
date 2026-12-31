package internal

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/GoCodeAlone/workflow-plugin-digitalocean/internal/drivers"
	"golang.org/x/oauth2"
)

const cliFixtureApp = "12345678-1111-4444-8888-123456789abc"
const cliFixtureActive = "12345678-2222-4444-8888-123456789abc"
const cliFixtureHistorical = "12345678-3333-4444-8888-123456789abc"
const cliFixtureSpec = `{"name":"fixture","envs":[{"key":"PASSWORD","type":"SECRET","value":"EV[1:YWJj:ZGVm]"}],"services":[{"name":"web","envs":[{"key":"APP_CONFIG_DIGEST","type":"GENERAL","scope":"RUN_TIME","value":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}],"instance_count":1,"image":{"registry_type":"DOCR","registry":"fixture-registry","repository":"web","digest":"sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"},"opaque":{"extension":[true,false,null,17]}}],"workers":[{"name":"heartbeat","instance_count":1,"image":{"registry_type":"DOCR","registry":"fixture-registry","repository":"heart","digest":"sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"}}]}`
const cliFixturePre = "d7abb4586a3398c931912a04aac8cf4048dfc8e1c16784df89a7aa0d7a56ddf2"
const cliFixturePost = "a843ffe6af574ad9a090eda38222ce0c6fc3fc7f46b1a11bcde2b27a3158330b"

func guardedCLIIntent() drivers.GuardedAppImageIntent {
	return drivers.GuardedAppImageIntent{AppID: cliFixtureApp, ActiveDeploymentID: cliFixtureActive, ExpectedSpecSHA256: cliFixturePre,
		Targets: []drivers.GuardedAppImageTarget{{Kind: "services", Name: "web", RegistryType: "DOCR", Registry: "fixture-registry", Repository: "web", ExpectedDigest: "sha256:" + strings.Repeat("c", 64), NextDigest: "sha256:" + strings.Repeat("d", 64)}},
		EnvPin:  &drivers.AppImageEnvPin{ComponentKind: "services", ComponentName: "web", Key: "APP_CONFIG_DIGEST", ExpectedSHA256: strings.Repeat("a", 64), NextSHA256: strings.Repeat("b", 64)}}
}

func guardedCLIFixture(t *testing.T, handler http.HandlerFunc) http.RoundTripper {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer synthetic-fixture-token" {
			t.Error("missing exact SDK authorization")
		}
		w.Header().Set("Content-Type", "application/json")
		handler(w, r)
	}))
	t.Cleanup(srv.Close)
	dest, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	return &oauth2.Transport{Source: &tokenSource{token: "synthetic-fixture-token"}, Base: inspectRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Scheme != "https" || r.URL.Host != "api.digitalocean.com" || r.URL.RawQuery != "" {
			t.Fatal("SDK escaped provider origin")
		}
		clone := r.Clone(r.Context())
		clone.URL.Scheme, clone.URL.Host = dest.Scheme, dest.Host
		return srv.Client().Transport.RoundTrip(clone)
	})}
}

func writeGuardedFixture(t *testing.T, path string, v any) {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil || os.WriteFile(path, raw, 0600) != nil {
		t.Fatal("fixture file")
	}
}

func guardedCLIApp(spec string) string {
	return `{"app":{"id":"` + cliFixtureApp + `","region":{"slug":"nyc"},"default_ingress":"https://fixture.example.invalid","spec":` + spec + `,"active_deployment":{"id":"` + cliFixtureActive + `","phase":"ACTIVE"}}}`
}
func guardedCLIDeployment(id, phase, spec string) string {
	return `{"deployment":{"id":"` + id + `","phase":"` + phase + `","spec":` + spec + `}}`
}

func TestGuardedAppImageCLIActualSDKOnePut(t *testing.T) {
	for _, mode := range []string{"exact", "stale_second_read", "unknown", "bad_ack", "short_receipt", "no_write_plan", "aliased_intent", "redirect"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			intentPath, reviewPath := filepath.Join(dir, "intent.json"), filepath.Join(dir, "review.json")
			intent := guardedCLIIntent()
			writeGuardedFixture(t, intentPath, intent)
			var appReads, depReads, puts atomic.Int32
			var applying atomic.Bool
			base := guardedCLIFixture(t, func(w http.ResponseWriter, r *http.Request) {
				path := "/v2/apps/" + cliFixtureApp
				switch {
				case r.Method == "GET" && r.URL.Path == path:
					read := appReads.Add(1)
					spec := cliFixtureSpec
					if applying.Load() && mode == "stale_second_read" && read == 2 {
						spec = strings.Replace(spec, `17]`, `18]`, 1)
					}
					if mode == "redirect" {
						w.Header().Set("Location", "https://evil.invalid/token")
						w.WriteHeader(302)
						fmt.Fprint(w, `{"message":"RAW-CANARY"}`)
						return
					}
					fmt.Fprint(w, guardedCLIApp(spec))
				case r.Method == "GET" && r.URL.Path == path+"/deployments/"+cliFixtureActive:
					depReads.Add(1)
					fmt.Fprint(w, guardedCLIDeployment(cliFixtureActive, "ACTIVE", cliFixtureSpec))
				case r.Method == "PUT" && r.URL.Path == path:
					puts.Add(1)
					var body map[string]json.RawMessage
					if json.NewDecoder(r.Body).Decode(&body) != nil || len(body) != 1 || body["spec"] == nil {
						t.Error("unexpected write request")
						w.WriteHeader(400)
						fmt.Fprint(w, `{"message":"RAW-CANARY"}`)
						return
					}
					want := strings.Replace(cliFixtureSpec, strings.Repeat("a", 64), strings.Repeat("b", 64), 1)
					want = strings.Replace(want, "sha256:"+strings.Repeat("c", 64), "sha256:"+strings.Repeat("d", 64), 1)
					if string(body["spec"]) != want {
						t.Error("write altered unrelated raw spec")
					}
					if mode == "unknown" {
						w.WriteHeader(500)
						fmt.Fprint(w, `{"message":"RAW-CANARY"}`)
						return
					}
					if mode == "bad_ack" {
						fmt.Fprint(w, guardedCLIApp(cliFixtureSpec))
						return
					}
					fmt.Fprint(w, guardedCLIApp(string(body["spec"])))
				default:
					t.Error("unexpected provider request")
					w.WriteHeader(400)
					fmt.Fprint(w, `{"message":"RAW-CANARY"}`)
				}
			})
			if mode == "aliased_intent" {
				raw, err := os.ReadFile(intentPath)
				if err != nil {
					t.Fatal(err)
				}
				raw = bytes.Replace(raw, []byte(`"app_id"`), []byte(`"APP_ID"`), 1)
				if os.WriteFile(intentPath, raw, 0600) != nil {
					t.Fatal("fixture mutation")
				}
			}
			var out bytes.Buffer
			err := runGuardedAppCLI(t.Context(), []string{"plan", "--intent", intentPath}, base, &out)
			if mode == "aliased_intent" || mode == "redirect" {
				wantReads := 0
				if mode == "redirect" {
					wantReads = 1
				}
				want := "{\"version\":\"digitalocean.guarded-app-image-plan-refusal.v1\",\"stage\":\"invocation\",\"category\":\"intent_file\"}\n"
				if mode == "redirect" {
					want = "{\"version\":\"digitalocean.guarded-app-image-plan-refusal.v1\",\"stage\":\"app_read\",\"category\":\"http_status\"}\n"
				}
				if err == nil || out.String() != want || appReads.Load() != int32(wantReads) || puts.Load() != 0 {
					t.Fatal("unsafe plan accepted or leaked")
				}
				return
			}
			var plan drivers.GuardedAppImagePlan
			if err != nil || json.Unmarshal(out.Bytes(), &plan) != nil || plan.PreimageSHA256 != cliFixturePre || plan.PostimageSHA256 != cliFixturePost ||
				appReads.Load() != 1 || depReads.Load() != 1 || puts.Load() != 0 || strings.Contains(out.String(), "EV[") {
				t.Fatal("read-only exact plan failed")
			}
			if mode == "no_write_plan" {
				return
			}
			writeGuardedFixture(t, reviewPath, plan)
			applying.Store(true)
			appReads.Store(0)
			depReads.Store(0)
			out.Reset()
			var resultWriter io.Writer = &out
			if mode == "short_receipt" {
				resultWriter = guardedCLIResultWriter(func(raw []byte) (int, error) { return len(raw) - 1, nil })
			}
			err = runGuardedAppCLI(t.Context(), []string{"apply", "--intent", intentPath, "--review", reviewPath}, base, resultWriter)
			if mode == "short_receipt" && err != errGuardedAppUnknown {
				t.Fatal("short result after actual SDK acknowledgement was not unknown")
			}
			wantPut := 1
			if mode == "stale_second_read" {
				wantPut = 0
			}
			if puts.Load() != int32(wantPut) || (mode == "exact") != (err == nil) || strings.Contains(out.String(), "EV[") ||
				(err != nil && (strings.Contains(err.Error(), "RAW-CANARY") || out.Len() != 0)) {
				t.Fatal("unknown or drift wrong write disposition")
			}
			if wantPut == 1 && (appReads.Load() != 2 || depReads.Load() != 2) {
				t.Fatal("sole PUT not bracketed by exact pair")
			}
			if mode == "exact" && !strings.Contains(out.String(), `"disposition":"acknowledged"`) {
				t.Fatal("missing bounded ack")
			}
		})
	}
}

func TestGuardedAppObserveActualSDKCensus(t *testing.T) {
	for _, tc := range []struct {
		mode, stage, category string
		reads                 int32
	}{
		{"exact", "", "", 6},
		{"transport", "app_read", "transport", 0},
		{"app_auth", "app_read", "http_authorization", 1},
		{"app_wire", "app_read", "wire_shape", 1},
		{"active_id", "active_id", "app_identity", 1},
		{"active_missing", "active_id", "active_pointer_unavailable", 1},
		{"active_null", "active_id", "active_pointer_unavailable", 1},
		{"active_building", "active_id", "active_pointer_unavailable", 1},
		{"active_superseded", "active_id", "active_pointer_unavailable", 1},
		{"active_error", "active_id", "app_identity", 1},
		{"active_canceled", "active_id", "app_identity", 1},
		{"active_unknown_enum", "active_id", "app_identity", 1},
		{"active_unknown", "active_id", "app_identity", 1},
		{"active_alias", "active_id", "app_identity", 1},
		{"active_bad_id", "active_id", "app_identity", 1},
		{"active_bad_spec", "active_id", "app_identity", 1},
		{"active_missing_bad_desired", "active_id", "desired_spec", 1},
		{"active_missing_bad_pending", "active_id", "other_deployments", 1},
		{"active_missing_valid_pending", "active_id", "active_pointer_unavailable", 1},
		{"active_missing_pending_error", "active_id", "other_deployments", 1},
		{"active_missing_progress_canceled", "active_id", "other_deployments", 1},
		{"active_missing_pending_unknown", "active_id", "other_deployments", 1},
		{"active_missing_bad_pending_lineage", "active_id", "other_deployments", 1},
		{"active_missing_bad_progress_lineage", "active_id", "other_deployments", 1},
		{"active_missing_conflicting_other_lineage", "active_id", "other_deployments", 1},
		{"active_conflicting_pending_phase", "active_id", "other_deployments", 1},
		{"active_conflicting_progress_lineage", "active_id", "other_deployments", 1},
		{"second_active_missing", "second_projection", "active_pointer_unavailable", 6},
		{"second_active_building", "second_projection", "active_pointer_unavailable", 6},
		{"active_status", "active_deployment", "http_status", 2},
		{"selected_status", "selected_deployment", "http_status", 3},
		{"health_rate", "health_read", "http_rate_limited", 4},
		{"instances_status", "instances_read", "http_status", 5},
		{"reread_status", "app_reread", "http_status", 6},
		{"desired_spec", "first_projection", "desired_spec", 6},
		{"health_shape", "first_projection", "health_shape", 6},
		{"missing_instances", "first_projection", "instances_shape", 6},
		{"duplicate_instances", "first_projection", "instances_shape", 6},
		{"alias", "first_projection", "instances_shape", 6},
		{"second_projection", "second_projection", "app_identity", 6},
		{"drift", "census_drift", "observation_changed", 6},
	} {
		mode := tc.mode
		t.Run(mode, func(t *testing.T) {
			var appReads, reads atomic.Int32
			status := func(w http.ResponseWriter, code int) {
				w.WriteHeader(code)
				fmt.Fprint(w, `{"message":"RAW-CANARY"}`)
			}
			base := guardedCLIFixture(t, func(w http.ResponseWriter, r *http.Request) {
				reads.Add(1)
				if r.Method != "GET" {
					t.Error("observe wrote provider")
				}
				path := "/v2/apps/" + cliFixtureApp
				switch r.URL.Path {
				case path:
					appReads.Add(1)
					if mode == "app_auth" {
						status(w, http.StatusForbidden)
						return
					}
					if mode == "app_wire" {
						fmt.Fprint(w, `not-json RAW-CANARY`)
						return
					}
					if mode == "reread_status" && appReads.Load() == 2 {
						status(w, http.StatusServiceUnavailable)
						return
					}
					if mode == "active_id" {
						fmt.Fprint(w, `{"app":{"id":"WRONG-CANARY"}}`)
						return
					}
					spec := cliFixtureSpec
					if mode == "desired_spec" {
						spec = strings.Replace(spec, `17]`, `17.5]`, 1)
					}
					if mode == "drift" && appReads.Load() == 2 {
						spec = strings.Replace(spec, `17]`, `18]`, 1)
					}
					app := guardedCLIApp(spec)
					pointer := `"active_deployment":{"id":"` + cliFixtureActive + `","phase":"ACTIVE"}`
					switch mode {
					case "active_missing", "active_missing_bad_desired":
						app = strings.Replace(app, ","+pointer, "", 1)
						if mode == "active_missing_bad_desired" {
							app = strings.Replace(app, `17]`, `17.5]`, 1)
						}
					case "active_null":
						app = strings.Replace(app, pointer, `"active_deployment":null`, 1)
					case "active_building":
						app = strings.Replace(app, `"phase":"ACTIVE"`, `"phase":"BUILDING"`, 1)
					case "active_superseded":
						app = strings.Replace(app, `"phase":"ACTIVE"`, `"phase":"SUPERSEDED"`, 1)
					case "active_error":
						app = strings.Replace(app, `"phase":"ACTIVE"`, `"phase":"ERROR"`, 1)
					case "active_canceled":
						app = strings.Replace(app, `"phase":"ACTIVE"`, `"phase":"CANCELED"`, 1)
					case "active_unknown_enum":
						app = strings.Replace(app, `"phase":"ACTIVE"`, `"phase":"UNKNOWN"`, 1)
					case "active_unknown":
						app = strings.Replace(app, `"phase":"ACTIVE"`, `"phase":"RAW-CANARY"`, 1)
					case "active_alias":
						app = strings.Replace(app, `"active_deployment"`, `"ACTIVE_DEPLOYMENT"`, 1)
					case "active_bad_id":
						app = strings.Replace(app, pointer, `"active_deployment":{"id":"RAW-CANARY","phase":"BUILDING"}`, 1)
					case "active_bad_spec":
						app = strings.Replace(app, pointer, `"active_deployment":{"id":"`+cliFixtureActive+`","phase":"BUILDING","spec":[]}`, 1)
					case "active_missing_bad_pending":
						app = strings.Replace(app, pointer, `"pending_deployment":{"id":"RAW-CANARY","phase":"BUILDING"}`, 1)
					case "active_missing_valid_pending":
						app = strings.Replace(app, pointer, `"pending_deployment":{"id":"`+cliFixtureHistorical+`","phase":"BUILDING","previous_deployment_id":"`+cliFixtureActive+`","phase_last_updated_at":"2026-01-01T00:00:00Z"}`, 1)
					case "active_missing_pending_error":
						app = strings.Replace(app, pointer, `"pending_deployment":{"id":"`+cliFixtureHistorical+`","phase":"ERROR"}`, 1)
					case "active_missing_progress_canceled":
						app = strings.Replace(app, pointer, `"in_progress_deployment":{"id":"`+cliFixtureHistorical+`","phase":"CANCELED"}`, 1)
					case "active_missing_pending_unknown":
						app = strings.Replace(app, pointer, `"pending_deployment":{"id":"`+cliFixtureHistorical+`","phase":"UNKNOWN"}`, 1)
					case "active_missing_bad_pending_lineage":
						app = strings.Replace(app, pointer, `"pending_deployment":{"id":"`+cliFixtureHistorical+`","phase":"BUILDING","previous_deployment_id":"`+cliFixtureHistorical+`"}`, 1)
					case "active_missing_bad_progress_lineage":
						app = strings.Replace(app, pointer, `"in_progress_deployment":{"id":"`+cliFixtureHistorical+`","phase":"DEPLOYING","phase_last_updated_at":"RAW-CANARY"}`, 1)
					case "active_missing_conflicting_other_lineage":
						app = strings.Replace(app, pointer, `"pending_deployment":{"id":"`+cliFixtureHistorical+`","phase":"BUILDING","previous_deployment_id":"`+cliFixtureActive+`"},"in_progress_deployment":{"id":"`+cliFixtureHistorical+`","phase":"BUILDING","previous_deployment_id":"12345678-4444-4444-8888-123456789abc"}`, 1)
					case "active_conflicting_pending_phase":
						app = strings.Replace(app, pointer, `"active_deployment":{"id":"`+cliFixtureActive+`","phase":"SUPERSEDED"},"pending_deployment":{"id":"`+cliFixtureActive+`","phase":"BUILDING"}`, 1)
					case "active_conflicting_progress_lineage":
						app = strings.Replace(app, pointer, `"active_deployment":{"id":"`+cliFixtureActive+`","phase":"BUILDING","previous_deployment_id":"`+cliFixtureHistorical+`"},"pending_deployment":{"id":"12345678-5555-4444-8888-123456789abc","phase":"PENDING_BUILD"},"in_progress_deployment":{"id":"`+cliFixtureActive+`","phase":"BUILDING","previous_deployment_id":"12345678-4444-4444-8888-123456789abc"}`, 1)
					case "second_active_missing":
						if appReads.Load() == 2 {
							app = strings.Replace(app, ","+pointer, "", 1)
						}
					case "second_active_building":
						if appReads.Load() == 2 {
							app = strings.Replace(app, `"phase":"ACTIVE"`, `"phase":"BUILDING"`, 1)
						}
					}
					if mode == "second_projection" && appReads.Load() == 2 {
						app = strings.Replace(app, `"default_ingress":"https://fixture.example.invalid",`, "", 1)
					}
					fmt.Fprint(w, app)
				case path + "/deployments/" + cliFixtureActive:
					if mode == "active_status" {
						status(w, http.StatusNotFound)
						return
					}
					fmt.Fprint(w, guardedCLIDeployment(cliFixtureActive, "ACTIVE", cliFixtureSpec))
				case path + "/deployments/" + cliFixtureHistorical:
					if mode == "selected_status" {
						status(w, http.StatusNotFound)
						return
					}
					fmt.Fprint(w, guardedCLIDeployment(cliFixtureHistorical, "SUPERSEDED", cliFixtureSpec))
				case path + "/health":
					if mode == "health_rate" {
						status(w, http.StatusTooManyRequests)
						return
					}
					if mode == "health_shape" {
						fmt.Fprint(w, `{"message":"RAW-CANARY"}`)
						return
					}
					fmt.Fprint(w, `{"app_health":{"components":[{"name":"web","state":"HEALTHY","replicas_desired":1,"replicas_ready":1},{"name":"heartbeat","state":"HEALTHY","replicas_desired":1,"replicas_ready":1}]}}`)
				case path + "/instances":
					if mode == "instances_status" {
						status(w, http.StatusServiceUnavailable)
						return
					}
					row := `{"component_name":"web","component_type":"SERVICE","instance_name":"web-1","instance_alias":"web-a"}`
					worker := `{"component_name":"heartbeat","component_type":"WORKER","instance_name":"heart-1","instance_alias":"heart-a"}`
					if mode == "missing_instances" {
						fmt.Fprint(w, `{"message":"RAW-CANARY"}`)
						return
					}
					if mode == "duplicate_instances" {
						worker = row
					}
					if mode == "alias" {
						row = strings.Replace(row, `"instance_name"`, `"INSTANCE_NAME"`, 1)
					}
					fmt.Fprint(w, `{"instances":[`+row+","+worker+`]}`)
				default:
					t.Error("unapproved observation route")
					w.WriteHeader(400)
					fmt.Fprint(w, `{"message":"RAW-CANARY"}`)
				}
			})
			if mode == "transport" {
				base = inspectRoundTripFunc(func(*http.Request) (*http.Response, error) { return nil, errors.New("RAW-CANARY") })
			}
			var out bytes.Buffer
			err := runGuardedAppCLI(t.Context(), []string{"observe", "--app", cliFixtureApp, "--deployment", cliFixtureHistorical}, base, &out)
			if mode != "exact" {
				want, marshalErr := json.Marshal(guardedAppObservationRefusal{"digitalocean.guarded-app-observation-refusal.v1", guardedAppObserveStage(tc.stage), tc.category})
				if err == nil || marshalErr != nil || reads.Load() != tc.reads || !bytes.Equal(out.Bytes(), append(want, '\n')) || strings.Contains(err.Error(), "RAW-CANARY") ||
					strings.Contains(out.String(), "CANARY") || strings.Contains(out.String(), "PASSWORD") || strings.Contains(out.String(), cliFixtureApp) {
					t.Fatalf("invalid census classification; expected %s/%s", tc.stage, tc.category)
				}
				return
			}
			var got drivers.GuardedAppObservation
			if err != nil || json.Unmarshal(out.Bytes(), &got) != nil || reads.Load() != 6 || got.Active.ID != cliFixtureActive || got.Selected == nil ||
				got.Selected.ID != cliFixtureHistorical || got.Selected.Phase != "SUPERSEDED" || got.DesiredSpecSHA256 != cliFixturePre ||
				len(got.Instances) != 2 || len(got.HealthComponents) != 2 || strings.Contains(out.String(), "EV[") || strings.Contains(out.String(), "PASSWORD") {
				t.Fatal("sanitized exact census incorrect")
			}
		})
	}
}

func TestGuardedAppObserveInvocationRefusal(t *testing.T) {
	for _, tc := range []struct {
		token, category string
		args            []string
	}{
		{" ", "credential_unavailable", []string{"observe", "--app", cliFixtureApp}},
		{" ", "credential_unavailable", []string{"observe-lineage", "--app", cliFixtureApp}},
		{" ", "credential_unavailable", []string{"reconcile", "--intent", "RAW-CANARY"}},
		{"synthetic-fixture-token", "invalid_arguments", []string{"reconcile", "--app", "RAW-CANARY"}},
		{"synthetic-fixture-token", "invalid_arguments", []string{"observe", "--app", "RAW-CANARY"}},
	} {
		var out bytes.Buffer
		err := RunGuardedAppCLI(t.Context(), tc.args, tc.token, &out)
		want, _ := json.Marshal(guardedAppObservationRefusal{"digitalocean.guarded-app-observation-refusal.v1", "invocation", tc.category})
		if err == nil || !bytes.Equal(out.Bytes(), append(want, '\n')) || strings.Contains(out.String(), "CANARY") {
			t.Fatal("invocation refusal was not safe or exact")
		}
	}
}

type guardedCLIResultWriter func([]byte) (int, error)

func (f guardedCLIResultWriter) Write(b []byte) (int, error) { return f(b) }

func TestGuardedAppCLIResultLossAfterPutIsUnknown(t *testing.T) {
	for _, attempted := range []bool{false, true} {
		for _, mode := range []string{"before_output_canceled", "marshal_failure", "oversize", "short_output", "failed_output", "during_output_canceled", "complete"} {
			t.Run(fmt.Sprintf("%t/%s", attempted, mode), func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				guard := new(guardedAppTransport)
				guard.putAttempted.Store(attempted)
				var result any = map[string]string{"disposition": "acknowledged"}
				var out bytes.Buffer
				var writer io.Writer = &out
				switch mode {
				case "before_output_canceled":
					cancel()
				case "marshal_failure":
					result = make(chan int)
				case "oversize":
					result = strings.Repeat("x", 64<<10)
				case "short_output":
					writer = guardedCLIResultWriter(func(b []byte) (int, error) { return len(b) - 1, nil })
				case "failed_output":
					writer = guardedCLIResultWriter(func(b []byte) (int, error) { return 0, errors.New("CANARY") })
				case "during_output_canceled":
					writer = guardedCLIResultWriter(func(b []byte) (int, error) { cancel(); return len(b), nil })
				}
				err := emitGuardedAppCLIResult(ctx, guard, writer, result)
				if mode == "complete" {
					if err != nil || out.Len() == 0 {
						t.Fatal("complete receipt refused")
					}
					return
				}
				want := errGuardedAppCLI
				if attempted {
					want = errGuardedAppUnknown
				}
				if err != want {
					t.Fatal("incomplete result did not preserve pre/post PUT disposition")
				}
			})
		}
	}
}

func TestGuardedAppReconcileActualSDKReadOnly(t *testing.T) {
	for _, tc := range []struct {
		mode, command, stage, category string
	}{
		{"exact", "reconcile", "", ""},
		{"lineage", "observe-lineage", "", ""},
		{"optional_absent", "observe-lineage", "", ""},
		{"legacy", "observe", "", ""},
		{"wrong_predecessor", "reconcile", "first_projection", "reconciliation_unproved"},
		{"missing_predecessor", "reconcile", "first_projection", "reconciliation_unproved"},
		{"missing_old_timestamp", "reconcile", "first_projection", "reconciliation_unproved"},
		{"malformed_active_timestamp", "reconcile", "first_projection", "active_deployment"},
		{"malformed_old_timestamp", "reconcile", "first_projection", "other_deployments"},
		{"pointer_lineage_conflict", "reconcile", "first_projection", "active_deployment"},
		{"wrong_postimage", "reconcile", "first_projection", "reconciliation_unproved"},
		{"wrong_preimage", "reconcile", "first_projection", "reconciliation_unproved"},
		{"wrong_old_phase", "reconcile", "first_projection", "reconciliation_unproved"},
		{"desired_active_mismatch", "reconcile", "first_projection", "reconciliation_unproved"},
		{"pending", "reconcile", "first_projection", "reconciliation_unproved"},
		{"reread_region_drift", "reconcile", "census_drift", "observation_changed"},
		{"reread_pointer_missing", "reconcile", "second_projection", "active_pointer_unavailable"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			intent := guardedCLIIntent()
			intentPath := filepath.Join(t.TempDir(), "intent.json")
			writeGuardedFixture(t, intentPath, intent)
			post := strings.Replace(cliFixtureSpec, strings.Repeat("a", 64), strings.Repeat("b", 64), 1)
			post = strings.Replace(post, "sha256:"+strings.Repeat("c", 64), "sha256:"+strings.Repeat("d", 64), 1)
			old := cliFixtureSpec
			activeSpec := post
			if tc.mode == "wrong_postimage" {
				post = strings.Replace(post, "sha256:"+strings.Repeat("d", 64), "sha256:"+strings.Repeat("e", 64), 1)
				activeSpec = post
			}
			if tc.mode == "wrong_preimage" {
				old = strings.Replace(old, `17]`, `18]`, 1)
			}
			if tc.mode == "desired_active_mismatch" {
				post = cliFixtureSpec
			}
			const otherID = "12345678-4444-4444-8888-123456789abc"
			const activeTimestamp = "2026-01-01T01:02:03.4+01:00"
			const previousTimestamp = "2026-01-01T00:02:03.5Z"
			activeMeta := `,"previous_deployment_id":"` + cliFixtureActive + `","phase_last_updated_at":"` + activeTimestamp + `"`
			oldMeta := `,"phase_last_updated_at":"` + previousTimestamp + `"`
			switch tc.mode {
			case "wrong_predecessor":
				activeMeta = strings.Replace(activeMeta, cliFixtureActive, otherID, 1)
			case "missing_predecessor":
				activeMeta = `,"phase_last_updated_at":"` + activeTimestamp + `"`
			case "missing_old_timestamp":
				oldMeta = ""
			case "optional_absent":
				activeMeta, oldMeta = "", ""
			case "malformed_active_timestamp":
				activeMeta = strings.Replace(activeMeta, activeTimestamp, "RAW-CANARY", 1)
			case "malformed_old_timestamp":
				oldMeta = strings.Replace(oldMeta, previousTimestamp, "RAW-CANARY", 1)
			}
			withMetadata := func(raw, metadata string) string {
				return strings.Replace(raw, `,"spec":`, metadata+`,"spec":`, 1)
			}
			var reads, appReads atomic.Int32
			base := guardedCLIFixture(t, func(w http.ResponseWriter, r *http.Request) {
				reads.Add(1)
				if r.Method != "GET" {
					t.Error("reconciliation attempted a provider mutation")
				}
				path := "/v2/apps/" + cliFixtureApp
				switch r.URL.Path {
				case path:
					read := appReads.Add(1)
					app := strings.Replace(guardedCLIApp(post), cliFixtureActive, cliFixtureHistorical, 1)
					pointer := `"active_deployment":{"id":"` + cliFixtureHistorical + `","phase":"ACTIVE"}`
					if tc.mode == "pointer_lineage_conflict" {
						app = strings.Replace(app, pointer, strings.TrimSuffix(pointer, "}")+`,"previous_deployment_id":"`+otherID+`"}`, 1)
					}
					if tc.mode == "pending" {
						app = strings.Replace(app, pointer, pointer+`,"pending_deployment":{"id":"`+otherID+`","phase":"BUILDING"}`, 1)
					}
					if tc.mode == "reread_region_drift" && read == 2 {
						app = strings.Replace(app, `"slug":"nyc"`, `"slug":"sfo"`, 1)
					}
					if tc.mode == "reread_pointer_missing" && read == 2 {
						app = strings.Replace(app, ","+pointer, "", 1)
					}
					fmt.Fprint(w, app)
				case path + "/deployments/" + cliFixtureHistorical:
					fmt.Fprint(w, withMetadata(guardedCLIDeployment(cliFixtureHistorical, "ACTIVE", activeSpec), activeMeta))
				case path + "/deployments/" + cliFixtureActive:
					phase := "SUPERSEDED"
					if tc.mode == "wrong_old_phase" {
						phase = "ERROR"
					}
					fmt.Fprint(w, withMetadata(guardedCLIDeployment(cliFixtureActive, phase, old), oldMeta))
				case path + "/health":
					fmt.Fprint(w, `{"app_health":{"components":[{"name":"web","state":"HEALTHY","replicas_desired":1,"replicas_ready":1},{"name":"heartbeat","state":"HEALTHY","replicas_desired":1,"replicas_ready":1}]}}`)
				case path + "/instances":
					fmt.Fprint(w, `{"instances":[{"component_name":"web","component_type":"SERVICE","instance_name":"web-1","instance_alias":"web-a"},{"component_name":"heartbeat","component_type":"WORKER","instance_name":"heart-1","instance_alias":"heart-a"}]}`)
				default:
					t.Error("unexpected reconciliation route")
					w.WriteHeader(http.StatusBadRequest)
				}
			})
			args := []string{tc.command, "--app", cliFixtureApp, "--deployment", cliFixtureActive}
			if tc.command == "reconcile" {
				args = []string{"reconcile", "--intent", intentPath}
			}
			var out bytes.Buffer
			err := runGuardedAppCLI(t.Context(), args, base, &out)
			if reads.Load() != 6 || strings.Contains(out.String(), "RAW-CANARY") || strings.Contains(out.String(), "PASSWORD") || strings.Contains(out.String(), "EV[") || strings.Contains(out.String(), "opaque") {
				t.Fatal("unexpected read scope or raw evidence leaked")
			}
			if tc.category != "" {
				want, _ := json.Marshal(guardedAppObservationRefusal{"digitalocean.guarded-app-observation-refusal.v1", guardedAppObserveStage(tc.stage), tc.category})
				if err == nil || !bytes.Equal(out.Bytes(), append(want, '\n')) {
					t.Fatalf("expected closed refusal %s/%s", tc.stage, tc.category)
				}
				return
			}
			if err != nil {
				t.Fatal("exact read-only evidence refused")
			}
			switch tc.command {
			case "reconcile":
				var got drivers.GuardedAppImageReconciliation
				var keys map[string]json.RawMessage
				if json.Unmarshal(out.Bytes(), &got) != nil || json.Unmarshal(out.Bytes(), &keys) != nil || len(keys) != 9 ||
					got.Version != "digitalocean.guarded-app-image-reconciliation.v1" || got.AppID != cliFixtureApp ||
					got.PreviousDeploymentID != cliFixtureActive || got.ActiveDeploymentID != cliFixtureHistorical ||
					got.PreimageSHA256 != cliFixturePre || got.PostimageSHA256 != cliFixturePost || len(got.IntentSHA256) != 64 ||
					got.ActivePhaseUpdatedAt.Format("2006-01-02T15:04:05.999999999Z07:00") != "2026-01-01T00:02:03.4Z" ||
					got.PreviousPhaseUpdatedAt.Format("2006-01-02T15:04:05.999999999Z07:00") != previousTimestamp {
					t.Fatal("exact reconciliation proof differs")
				}
			case "observe-lineage":
				var got drivers.GuardedAppLineageObservation
				if json.Unmarshal(out.Bytes(), &got) != nil || got.Version != "digitalocean.guarded-app-observation-lineage.v1" ||
					got.Observation.Version != "digitalocean.guarded-app-observation.v1" || got.ActiveLineage.ID != cliFixtureHistorical ||
					got.SelectedLineage == nil || got.SelectedLineage.ID != cliFixtureActive {
					t.Fatal("exact lineage projection differs")
				}
				if tc.mode == "optional_absent" {
					if got.ActiveLineage.PreviousDeploymentID != "" || got.ActiveLineage.PhaseLastUpdatedAt != nil || got.SelectedLineage.PhaseLastUpdatedAt != nil ||
						strings.Contains(out.String(), "previous_deployment_id") || strings.Contains(out.String(), "phase_last_updated_at") {
						t.Fatal("missing evidence invented")
					}
				} else if got.ActiveLineage.PreviousDeploymentID != cliFixtureActive || got.ActiveLineage.PhaseLastUpdatedAt == nil || got.SelectedLineage.PhaseLastUpdatedAt == nil {
					t.Fatal("actual lineage evidence absent")
				}
			case "observe":
				var got drivers.GuardedAppObservation
				if json.Unmarshal(out.Bytes(), &got) != nil || got.Version != "digitalocean.guarded-app-observation.v1" ||
					strings.Contains(out.String(), "previous_deployment_id") || strings.Contains(out.String(), "phase_last_updated_at") ||
					strings.Contains(out.String(), "active_lineage") {
					t.Fatal("legacy observation schema changed")
				}
			}
		})
	}
}
