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
const guardedFixtureSpec = `{"name":"fixture","envs":[{"key":"APP_CONFIG_DIGEST","type":"GENERAL","scope":"RUN_TIME","value":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},{"key":"PASSWORD","type":"SECRET","value":"EV[1:YWJj:ZGVm]"}],"services":[{"name":"web","instance_count":1,"image":{"registry_type":"DOCR","registry":"fixture-registry","repository":"web","digest":"sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"},"opaque":{"extension":[true,false,null,17]}}],"workers":[{"name":"heartbeat","instance_count":1,"image":{"registry_type":"DOCR","registry":"fixture-registry","repository":"heart","digest":"sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"}}]}`
const guardedFixturePre = "96a4293f86aac6f7e96ed18fd963943405539bdf441f0a8d4511a96f49e8e993"
const guardedFixturePost = "49fcb306f2b89bb2c3e428e9905fba05f559127d09425c494f6680d582c7393f"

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
