package drivers_test

import (
	"context"
	"strings"
	"testing"

	"github.com/GoCodeAlone/workflow-plugin-digitalocean/internal/drivers"
	"github.com/GoCodeAlone/workflow/interfaces"
	"github.com/digitalocean/godo"
)

func TestAppPlatformDigestContract(t *testing.T) {
	const registry = "registry.digitalocean.com/test-registry/"
	digest := "sha256:" + strings.Repeat("a", 64)
	changed := "sha256:" + strings.Repeat("b", 64)
	for _, tc := range []struct {
		name  string
		image func(string, string) any
	}{
		{"flat", func(repo, d string) any { return registry + repo + "@" + d }},
		{"map", func(repo, d string) any {
			return map[string]any{"registry_type": "DOCR", "repository": repo, "digest": d}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			app := testApp()
			mock := &mockAppClient{app: app}
			driver := drivers.NewAppPlatformDriverWithClients(mock, &mockRegistryClient{reg: &godo.Registry{Name: "test-registry"}}, "nyc")
			ref := interfaces.ResourceRef{Name: "my-app", Type: "infra.container_service", ProviderID: app.ID}
			spec := interfaces.ResourceSpec{Name: ref.Name, Type: ref.Type, Config: map[string]any{
				"image": tc.image("application", digest),
				"jobs": []any{
					map[string]any{"name": "before", "kind": "pre_deploy", "image": tc.image("migration", digest)},
					map[string]any{"name": "after", "kind": "post_deploy", "image": tc.image("migration", digest)},
				},
				"workers": []any{map[string]any{"name": "worker", "image": tc.image("background", digest)}},
			}}
			if _, err := driver.Update(ctx, ref, spec); err != nil {
				t.Fatal(err)
			}
			wire := mock.lastUpdateReq.Spec
			requireImage := func(name, repo string, img *godo.ImageSourceSpec) {
				t.Helper()
				if img == nil || img.Repository != repo || img.Digest != digest || img.Tag != "" || img.RegistryType != godo.ImageSourceSpecRegistryType_DOCR {
					t.Errorf("%s: did not send exact exclusive digest selector: %#v", name, img)
				}
			}
			requireImage("service", "application", wire.Services[0].Image)
			requireImage("pre-deploy", "migration", wire.Jobs[0].Image)
			requireImage("post-deploy", "migration", wire.Jobs[1].Image)
			requireImage("worker", "background", wire.Workers[0].Image)
			app.Spec = wire
			app.ActiveDeployment = &godo.Deployment{ID: "synthetic-deployment", Phase: godo.DeploymentPhase_Active, Spec: wire}
			current, err := driver.Read(ctx, ref)
			if err != nil {
				t.Fatal(err)
			}
			if got, _ := current.Outputs["image"].(string); !strings.HasSuffix(got, "@"+digest) {
				t.Errorf("readback lost digest: %q", got)
			}
			output, _ := current.Outputs["active_deployment_image_digests"].(map[string]any)
			jobs, _ := output["jobs"].(map[string]any)
			if jobs["before"] != digest || jobs["after"] != digest {
				t.Errorf("active deployment migration image digests missing: %#v", jobs)
			}
			result, err := driver.Diff(ctx, spec, current)
			if err != nil || result.NeedsUpdate {
				t.Fatalf("exact digest reconcile: result=%+v err=%v", result, err)
			}
			spec.Config["jobs"].([]any)[1].(map[string]any)["image"] = tc.image("migration", changed)
			result, err = driver.Diff(ctx, spec, current)
			if err != nil || !result.NeedsUpdate {
				t.Errorf("post-deploy digest-only drift not detected: result=%+v err=%v", result, err)
			}
			spec.Config["jobs"].([]any)[1].(map[string]any)["image"] = tc.image("migration", digest)
			spec.Config["workers"].([]any)[0].(map[string]any)["image"] = tc.image("background", changed)
			result, err = driver.Diff(ctx, spec, current)
			if err != nil || !result.NeedsUpdate {
				t.Errorf("worker digest-only drift not detected: result=%+v err=%v", result, err)
			}
			spec.Config["workers"].([]any)[0].(map[string]any)["image"] = tc.image("background", digest)
			spec.Config["image"] = tc.image("application", changed)
			result, err = driver.Diff(ctx, spec, current)
			if err != nil || !result.NeedsUpdate {
				t.Errorf("service digest-only drift not detected: result=%+v err=%v", result, err)
			}
		})
	}
}

func TestAppPlatformDigestMalformedFailsBeforeMutation(t *testing.T) {
	digest := "sha256:" + strings.Repeat("a", 64)
	badImages := []any{
		"registry.digitalocean.com/test/app:latest@" + digest,
		"registry.digitalocean.com/test/app@sha256:abc",
		"registry.digitalocean.com/test/app@" + strings.ToUpper(digest),
		map[string]any{"repository": "app", "tag": "latest", "digest": digest},
		map[string]any{"repository": "app", "digest": "sha256:abc"},
		map[string]any{"repository": "app", "digest": ""},
		map[string]any{"repository": "app", "digest": false},
	}
	for _, component := range []string{"image", "jobs", "workers", "sidecars"} {
		t.Run(component, func(t *testing.T) {
			for _, bad := range badImages {
				app := testApp()
				mock := &mockAppClient{app: app}
				driver := drivers.NewAppPlatformDriverWithClient(mock, "nyc")
				spec := interfaces.ResourceSpec{Name: "my-app", Type: "infra.container_service", Config: map[string]any{"image": "registry.digitalocean.com/test/app:v1"}}
				if component == "image" {
					spec.Config["image"] = bad
				} else {
					spec.Config[component] = []any{map[string]any{"name": "component", "kind": "pre_deploy", "image": bad}}
				}
				ctx := context.Background()
				if _, err := driver.Diff(ctx, spec, nil); err == nil {
					t.Errorf("plan accepted malformed %s selector %#v", component, bad)
				}
				if _, err := driver.Update(ctx, interfaces.ResourceRef{Name: spec.Name, ProviderID: app.ID}, spec); err == nil || mock.lastUpdateReq != nil {
					t.Errorf("apply accepted malformed %s selector %#v: err=%v", component, bad, err)
				}
			}
		})
	}
}
