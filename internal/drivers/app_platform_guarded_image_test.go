package drivers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

const guardedFixtureApp = "12345678-1111-4444-8888-123456789abc"
const guardedFixtureDeployment = "12345678-2222-4444-8888-123456789abc"
const guardedFixtureSpec = `{"name":"fixture","envs":[{"key":"PASSWORD","type":"SECRET","value":"EV[1:YWJj:ZGVm]"}],"services":[{"name":"web","envs":[{"key":"APP_CONFIG_DIGEST","type":"GENERAL","scope":"RUN_TIME","value":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}],"instance_count":1,"image":{"registry_type":"DOCR","registry":"fixture-registry","repository":"web","digest":"sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"},"opaque":{"extension":[true,false,null,17]}}],"workers":[{"name":"heartbeat","instance_count":1,"image":{"registry_type":"DOCR","registry":"fixture-registry","repository":"heart","digest":"sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"}}]}`
const guardedFixturePre = "d7abb4586a3398c931912a04aac8cf4048dfc8e1c16784df89a7aa0d7a56ddf2"
const guardedFixturePost = "a843ffe6af574ad9a090eda38222ce0c6fc3fc7f46b1a11bcde2b27a3158330b"

func guardedFixtureIntent() GuardedAppImageIntent {
	return GuardedAppImageIntent{AppID: guardedFixtureApp, ActiveDeploymentID: guardedFixtureDeployment, ExpectedSpecSHA256: guardedFixturePre,
		Targets: []GuardedAppImageTarget{{Kind: "services", Name: "web", RegistryType: "DOCR", Registry: "fixture-registry", Repository: "web", ExpectedDigest: "sha256:" + strings.Repeat("c", 64), NextDigest: "sha256:" + strings.Repeat("d", 64)}},
		EnvPin:  &AppImageEnvPin{ComponentKind: "services", ComponentName: "web", Key: "APP_CONFIG_DIGEST", ExpectedSHA256: strings.Repeat("a", 64), NextSHA256: strings.Repeat("b", 64)}}
}
func guardedFixtureAppRaw(spec string) []byte {
	return []byte(`{"app":{"id":"` + guardedFixtureApp + `","spec":` + spec + `,"active_deployment":{"id":"` + guardedFixtureDeployment + `","phase":"ACTIVE"}}}`)
}
func guardedFixtureDeploymentRaw(spec string) []byte {
	return []byte(`{"deployment":{"id":"` + guardedFixtureDeployment + `","phase":"ACTIVE","spec":` + spec + `}}`)
}

func TestPrepareGuardedAppImageExactOwnerHashAndOpaquePreservation(t *testing.T) {
	intent := guardedFixtureIntent()
	app := guardedFixtureAppRaw(guardedFixtureSpec)
	deployment := guardedFixtureDeploymentRaw(guardedFixtureSpec)
	before := bytes.Clone(app)
	plan, prepared, err := prepareGuardedAppImage(app, deployment, intent)
	if err != nil || plan.PreimageSHA256 != guardedFixturePre || plan.PostimageSHA256 != guardedFixturePost || !validRawSHA(plan.IntentSHA256) {
		t.Fatal("exact independent canonical plan hashes refused")
	}
	want := strings.Replace(guardedFixtureSpec, strings.Repeat("a", 64), strings.Repeat("b", 64), 1)
	want = strings.Replace(want, "sha256:"+strings.Repeat("c", 64), "sha256:"+strings.Repeat("d", 64), 1)
	if string(prepared) != want || !bytes.Equal(app, before) {
		t.Fatal("guarded image and existing general pin changed other bytes")
	}
	raw, err := json.Marshal(plan)
	if err != nil || bytes.Contains(raw, []byte("EV[1:")) || bytes.Contains(raw, []byte("PASSWORD")) || bytes.Contains(raw, []byte("APP_CONFIG_DIGEST")) {
		t.Fatal("plan leaks raw spec or secret metadata")
	}
}

func TestPrepareGuardedAppImageRefusesDriftAndUnqualifiedValues(t *testing.T) {
	for _, tc := range []struct {
		name               string
		mutate             func(string) string
		independentlyRepin bool
	}{
		{"unqualified_secret", func(s string) string { return strings.Replace(s, "EV[1:YWJj:ZGVm]", "PLAINTEXT-CANARY", 1) }, true},
		{"noninteger", func(s string) string { return strings.Replace(s, `17]`, `17.25]`, 1) }, false},
		{"lone_env_alias", func(s string) string { return strings.Replace(s, `"scope":"RUN_TIME"`, `"SCOPE":"RUN_TIME"`, 1) }, true},
		{"secret_target", func(s string) string { return strings.Replace(s, `"type":"GENERAL"`, `"type":"SECRET"`, 1) }, true},
		{"build_only", func(s string) string { return strings.Replace(s, `"scope":"RUN_TIME"`, `"scope":"BUILD_TIME"`, 1) }, true},
		{"wrong_pin", func(s string) string { return strings.Replace(s, strings.Repeat("a", 64), strings.Repeat("f", 64), 1) }, true},
		{"unknown_spec_drift", func(s string) string { return strings.Replace(s, `17]`, `18]`, 1) }, false},
		{"duplicate_pin", func(s string) string {
			return strings.Replace(s, `"envs":[`, `"envs":[{"key":"APP_CONFIG_DIGEST","type":"GENERAL","scope":"RUN_TIME","value":"`+strings.Repeat("a", 64)+`"},`, 1)
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := tc.mutate(guardedFixtureSpec)
			if spec == guardedFixtureSpec {
				t.Fatal("fixture did not mutate")
			}
			intent := guardedFixtureIntent()
			if tc.independentlyRepin {
				pin, err := guardedAppHash([]byte(spec))
				if err != nil {
					t.Fatal("invalid synthetic control")
				}
				intent.ExpectedSpecSHA256 = pin
			}
			got, raw, err := prepareGuardedAppImage(guardedFixtureAppRaw(spec), guardedFixtureDeploymentRaw(spec), intent)
			if err == nil || raw != nil || got != (GuardedAppImagePlan{}) || strings.Contains(err.Error(), "PLAINTEXT-CANARY") {
				t.Fatal("invalid spec accepted or leaked")
			}
		})
	}
	intent := guardedFixtureIntent()
	drift := strings.Replace(guardedFixtureSpec, `17]`, `18]`, 1)
	if _, _, err := prepareGuardedAppImage(guardedFixtureAppRaw(guardedFixtureSpec), guardedFixtureDeploymentRaw(drift), intent); err == nil {
		t.Fatal("independently fetched active spec drift accepted")
	}
}

type guardedFixtureBackend struct {
	apps, deployments, puts int
	driftSecond             bool
	unknown                 bool
	last                    []byte
}

func (b *guardedFixtureBackend) ReadApp(_ context.Context, id string) ([]byte, error) {
	b.apps++
	if id != guardedFixtureApp {
		return nil, errors.New("wrong id")
	}
	spec := guardedFixtureSpec
	if b.driftSecond && b.apps == 2 {
		spec = strings.Replace(spec, `17]`, `18]`, 1)
	}
	return guardedFixtureAppRaw(spec), nil
}
func (b *guardedFixtureBackend) ReadDeployment(_ context.Context, app, dep string) ([]byte, error) {
	b.deployments++
	if app != guardedFixtureApp || dep != guardedFixtureDeployment {
		return nil, errors.New("wrong ids")
	}
	return guardedFixtureDeploymentRaw(guardedFixtureSpec), nil
}
func (b *guardedFixtureBackend) UpdateAppSpec(_ context.Context, id string, raw []byte) error {
	b.puts++
	if id != guardedFixtureApp {
		return errors.New("wrong id")
	}
	b.last = bytes.Clone(raw)
	if b.unknown {
		return errors.New("provider body CANARY")
	}
	return nil
}

func TestGuardedAppImageApplyOnePutAndFreshRecheck(t *testing.T) {
	intent := guardedFixtureIntent()
	planBackend := new(guardedFixtureBackend)
	reviewed, err := PlanGuardedAppImage(t.Context(), planBackend, intent)
	if err != nil || planBackend.apps != 1 || planBackend.deployments != 1 || planBackend.puts != 0 {
		t.Fatal("plan did not use read-only exact pair")
	}
	for _, name := range []string{"exact", "stale_review", "second_read_drift", "unknown"} {
		t.Run(name, func(t *testing.T) {
			b := new(guardedFixtureBackend)
			plan := reviewed
			switch name {
			case "stale_review":
				plan.PostimageSHA256 = strings.Repeat("f", 64)
			case "second_read_drift":
				b.driftSecond = true
			case "unknown":
				b.unknown = true
			}
			err := ApplyGuardedAppImage(t.Context(), b, intent, plan)
			wantPuts := 0
			if name == "exact" || name == "unknown" {
				wantPuts = 1
			}
			if b.puts != wantPuts || (name == "exact") != (err == nil) ||
				(err != nil && strings.Contains(err.Error(), "CANARY")) {
				t.Fatal("unreviewed write, retry, or raw error")
			}
			if wantPuts == 1 {
				post, err := guardedAppHash(b.last)
				if err != nil || post != guardedFixturePost || b.apps != 2 || b.deployments != 2 {
					t.Fatal("sole put did not follow exact second preimage")
				}
			}
		})
	}
}

func TestGuardedAppImageRetainedDOCRRegistryIdentity(t *testing.T) {
	for _, tc := range []struct {
		name, registry string
		valid          bool
	}{
		{"named", "fixture-registry", true},
		{"implicit", "", true},
		{"nested", "other/registry", false},
		{"uppercase", "UPPERCASE", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := guardedFixtureSpec
			if tc.registry == "" {
				spec = strings.ReplaceAll(spec, `"registry":"fixture-registry",`, "")
			} else {
				spec = strings.ReplaceAll(spec, "fixture-registry", tc.registry)
			}
			intent := guardedFixtureIntent()
			intent.Targets[0].Registry = tc.registry
			pin, err := guardedAppHash([]byte(spec))
			if err != nil {
				t.Fatal(err)
			}
			intent.ExpectedSpecSHA256 = pin
			_, prepared, err := prepareGuardedAppImage(guardedFixtureAppRaw(spec), guardedFixtureDeploymentRaw(spec), intent)
			if tc.valid != (err == nil) {
				t.Fatal("retained exact DOCR identity disposition")
			}
			if !tc.valid {
				return
			}
			want := strings.Replace(spec, strings.Repeat("a", 64), strings.Repeat("b", 64), 1)
			want = strings.Replace(want, "sha256:"+strings.Repeat("c", 64), "sha256:"+strings.Repeat("d", 64), 1)
			if string(prepared) != want {
				t.Fatal("registry namespace or unrelated spec changed")
			}
		})
	}
}

func TestGuardedAppEnvPinDefaultsAndClosedRefusals(t *testing.T) {
	for _, tc := range []struct {
		name, from, to, category string
	}{
		{"omitted_type", `"type":"GENERAL",`, "", ""},
		{"omitted_scope", `"scope":"RUN_TIME",`, "", ""},
		{"omitted_both", `"type":"GENERAL","scope":"RUN_TIME",`, "", ""},
		{"explicit_runtime_default", `"scope":"RUN_TIME"`, `"scope":"RUN_AND_BUILD_TIME"`, ""},
		{"null_type", `"type":"GENERAL"`, `"type":null`, "env_pin_type"},
		{"empty_type", `"type":"GENERAL"`, `"type":""`, "env_pin_type"},
		{"unknown_type", `"type":"GENERAL"`, `"type":"OTHER"`, "env_pin_type"},
		{"null_scope", `"scope":"RUN_TIME"`, `"scope":null`, "env_pin_scope"},
		{"empty_scope", `"scope":"RUN_TIME"`, `"scope":""`, "env_pin_scope"},
		{"build_scope", `"scope":"RUN_TIME"`, `"scope":"BUILD_TIME"`, "env_pin_scope"},
		{"unset_scope", `"scope":"RUN_TIME"`, `"scope":"UNSET"`, "env_pin_scope"},
		{"wrong_digest", strings.Repeat("a", 64), strings.Repeat("f", 64), "env_pin_value"},
		{"missing_value", `,"value":"` + strings.Repeat("a", 64) + `"`, "", "env_pin_value"},
		{"missing_pin", `"key":"APP_CONFIG_DIGEST"`, `"key":"OTHER_DIGEST"`, "env_pin_missing"},
		{"case_alias", `"key":"APP_CONFIG_DIGEST"`, `"key":"app_config_digest"`, "env_pin_duplicate"},
		{"malformed_env", `"envs":[{"key":"APP_CONFIG_DIGEST"`, `"envs":[{"key":null`, "env_pin_shape"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := strings.Replace(guardedFixtureSpec, tc.from, tc.to, 1)
			if spec == guardedFixtureSpec {
				t.Fatal("fixture did not change")
			}
			intent := guardedFixtureIntent()
			pre, err := guardedAppHash([]byte(spec))
			if err != nil {
				t.Fatal("fixture hash")
			}
			intent.ExpectedSpecSHA256 = pre
			plan, raw, err := prepareGuardedAppImage(guardedFixtureAppRaw(spec), guardedFixtureDeploymentRaw(spec), intent)
			if tc.category == "" {
				want := strings.Replace(spec, strings.Repeat("a", 64), strings.Repeat("b", 64), 1)
				want = strings.Replace(want, "sha256:"+strings.Repeat("c", 64), "sha256:"+strings.Repeat("d", 64), 1)
				if err != nil || string(raw) != want || plan.PreimageSHA256 != pre {
					t.Fatal("valid exact omitted/default metadata was not preserved")
				}
				return
			}
			var failure GuardedAppPlanFailure
			if !errors.As(err, &failure) || failure.Stage != "projection" || failure.Category != tc.category ||
				len(raw) != 0 || plan != (GuardedAppImagePlan{}) {
				t.Fatalf("incorrect closed refusal for %s", tc.category)
			}
		})
	}
	// Omitted defaults do not weaken independent complete-spec preimage
	// reconciliation. A desired/active structural discrepancy must still fail.
	intent := guardedFixtureIntent()
	omitted := strings.Replace(guardedFixtureSpec, `"type":"GENERAL","scope":"RUN_TIME",`, "", 1)
	if _, _, err := prepareGuardedAppImage(guardedFixtureAppRaw(guardedFixtureSpec), guardedFixtureDeploymentRaw(omitted), intent); err == nil {
		t.Fatal("active spec metadata drift accepted")
	}
}

func TestGuardedAppEnvPinSharedScopeRequiresAllTargets(t *testing.T) {
	const pin = `{"key":"APP_CONFIG_DIGEST","type":"GENERAL","scope":"RUN_TIME","value":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}`
	// The old app-wide shape is only eligible if the request owns both
	// executable components; the component-local fixture remains independent.
	shared := strings.Replace(guardedFixtureSpec, `"envs":[`+pin+`],`, "", 1)
	shared = strings.Replace(shared, `"envs":[`, `"envs":[`+pin+`,`, 1)
	intent := guardedFixtureIntent()
	pre, err := guardedAppHash([]byte(shared))
	if err != nil {
		t.Fatal(err)
	}
	intent.ExpectedSpecSHA256 = pre
	var failure GuardedAppPlanFailure
	if _, raw, err := prepareGuardedAppImage(guardedFixtureAppRaw(shared), guardedFixtureDeploymentRaw(shared), intent); !errors.As(err, &failure) || failure.Category != "env_pin_shared_scope" || raw != nil {
		t.Fatal("app-wide pin affected an unowned worker")
	}
	intent.Targets = append(intent.Targets, GuardedAppImageTarget{
		Kind: "workers", Name: "heartbeat", RegistryType: "DOCR", Registry: "fixture-registry", Repository: "heart",
		ExpectedDigest: "sha256:" + strings.Repeat("c", 64), NextDigest: "sha256:" + strings.Repeat("e", 64),
	})
	_, raw, err := prepareGuardedAppImage(guardedFixtureAppRaw(shared), guardedFixtureDeploymentRaw(shared), intent)
	want := strings.Replace(shared, strings.Repeat("a", 64), strings.Repeat("b", 64), 1)
	want = strings.Replace(want, "sha256:"+strings.Repeat("c", 64), "sha256:"+strings.Repeat("d", 64), 1)
	want = strings.Replace(want, "sha256:"+strings.Repeat("c", 64), "sha256:"+strings.Repeat("e", 64), 1)
	if err != nil || string(raw) != want {
		t.Fatal("exact all-target shared pin rejected or unexpected edit")
	}
	for _, tc := range []struct{ name, spec, category string }{
		{"shadow", strings.Replace(shared, `"name":"heartbeat"`, `"name":"heartbeat","envs":[`+pin+`]`, 1), "env_pin_duplicate"},
		{"unowned_job", strings.Replace(shared, `"workers":[`, `"jobs":[{"name":"migration"}],"workers":[`, 1), "env_pin_shared_scope"},
		{"null_env", strings.Replace(shared, `"name":"heartbeat"`, `"name":"heartbeat","envs":null`, 1), "env_pin_shape"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repin := intent
			repin.ExpectedSpecSHA256, err = guardedAppHash([]byte(tc.spec))
			if err != nil {
				t.Fatal(err)
			}
			var failure GuardedAppPlanFailure
			if _, raw, err := prepareGuardedAppImage(guardedFixtureAppRaw(tc.spec), guardedFixtureDeploymentRaw(tc.spec), repin); !errors.As(err, &failure) || failure.Category != tc.category || raw != nil {
				t.Fatalf("incorrect closed refusal: %s", tc.category)
			}
		})
	}
}

func TestGuardedAppEnvPinIndependentEffectiveScope(t *testing.T) {
	// Test the existing primitive independent of the full preimage hash:
	// omission in either raw view has the documented effective default.
	omitted := strings.Replace(guardedFixtureSpec, `"type":"GENERAL","scope":"RUN_TIME",`, "", 1)
	explicit := strings.Replace(guardedFixtureSpec, `"scope":"RUN_TIME"`, `"scope":"RUN_AND_BUILD_TIME"`, 1)
	buildOnly := strings.Replace(guardedFixtureSpec, `"scope":"RUN_TIME"`, `"scope":"BUILD_TIME"`, 1)
	intent := guardedFixtureIntent()
	tgt := intent.Targets[0]
	req := appImageUpdate{AppID: intent.AppID, ActiveID: intent.ActiveDeploymentID, EnvPin: intent.EnvPin, retainedNamedDOCR: true,
		Targets: []appImageTarget{{Kind: tgt.Kind, Name: tgt.Name, Expected: appImageSelector{RegistryType: tgt.RegistryType, Registry: tgt.Registry, Repository: tgt.Repository, Digest: tgt.ExpectedDigest}, Digest: tgt.NextDigest}}}
	for _, tc := range []struct{ desired, active, category string }{
		{omitted, explicit, ""}, {explicit, omitted, ""}, {omitted, buildOnly, "env_pin_scope"}, {buildOnly, omitted, "env_pin_scope"},
		{omitted, guardedFixtureSpec, "env_pin_location"},
	} {
		body := []byte(`{"app":{"id":"` + intent.AppID + `","spec":` + tc.desired + `,"active_deployment":{"id":"` + intent.ActiveDeploymentID + `","phase":"ACTIVE","spec":` + tc.active + `}}}`)
		var category string
		raw, err := prepareAppImageSpecWithCategory(body, req, &category)
		if tc.category == "" {
			want := strings.Replace(tc.desired, strings.Repeat("a", 64), strings.Repeat("b", 64), 1)
			want = strings.Replace(want, "sha256:"+strings.Repeat("c", 64), "sha256:"+strings.Repeat("d", 64), 1)
			if err != nil || string(raw) != want {
				t.Fatal("effective defaults not accepted independently")
			}
		} else if err == nil || category != tc.category || raw != nil {
			t.Fatal("wrong primitive refusal")
		}
	}
}
