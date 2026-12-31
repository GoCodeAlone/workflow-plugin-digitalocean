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
const cliFixtureSpec = `{"name":"fixture","envs":[{"key":"APP_CONFIG_DIGEST","type":"GENERAL","scope":"RUN_TIME","value":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},{"key":"PASSWORD","type":"SECRET","value":"EV[1:YWJj:ZGVm]"}],"services":[{"name":"web","instance_count":1,"image":{"registry_type":"DOCR","registry":"fixture-registry","repository":"web","digest":"sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"},"opaque":{"extension":[true,false,null,17]}}],"workers":[{"name":"heartbeat","instance_count":1,"image":{"registry_type":"DOCR","registry":"fixture-registry","repository":"heart","digest":"sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"}}]}`
const cliFixturePre = "96a4293f86aac6f7e96ed18fd963943405539bdf441f0a8d4511a96f49e8e993"
const cliFixturePost = "49fcb306f2b89bb2c3e428e9905fba05f559127d09425c494f6680d582c7393f"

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
				if err == nil || out.Len() != 0 || appReads.Load() != int32(wantReads) || puts.Load() != 0 {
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
	for _, mode := range []string{"exact", "missing_instances", "duplicate_instances", "alias", "drift"} {
		t.Run(mode, func(t *testing.T) {
			var appReads, reads atomic.Int32
			base := guardedCLIFixture(t, func(w http.ResponseWriter, r *http.Request) {
				reads.Add(1)
				if r.Method != "GET" {
					t.Error("observe wrote provider")
				}
				path := "/v2/apps/" + cliFixtureApp
				switch r.URL.Path {
				case path:
					appReads.Add(1)
					spec := cliFixtureSpec
					if mode == "drift" && appReads.Load() == 2 {
						spec = strings.Replace(spec, `17]`, `18]`, 1)
					}
					fmt.Fprint(w, guardedCLIApp(spec))
				case path + "/deployments/" + cliFixtureActive:
					fmt.Fprint(w, guardedCLIDeployment(cliFixtureActive, "ACTIVE", cliFixtureSpec))
				case path + "/deployments/" + cliFixtureHistorical:
					fmt.Fprint(w, guardedCLIDeployment(cliFixtureHistorical, "SUPERSEDED", cliFixtureSpec))
				case path + "/health":
					fmt.Fprint(w, `{"app_health":{"components":[{"name":"web","state":"HEALTHY","replicas_desired":1,"replicas_ready":1},{"name":"heartbeat","state":"HEALTHY","replicas_desired":1,"replicas_ready":1}]}}`)
				case path + "/instances":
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
			var out bytes.Buffer
			err := runGuardedAppCLI(t.Context(), []string{"observe", "--app", cliFixtureApp, "--deployment", cliFixtureHistorical}, base, &out)
			if mode != "exact" {
				if err == nil || out.Len() != 0 || strings.Contains(err.Error(), "RAW-CANARY") {
					t.Fatal("invalid census accepted")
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
