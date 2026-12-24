package drivers_test

import (
	"strings"
	"testing"

	"github.com/GoCodeAlone/workflow-plugin-digitalocean/internal/drivers"
	"github.com/GoCodeAlone/workflow/interfaces"
	"github.com/digitalocean/godo"
)

func TestDigestSidecarDrift(t *testing.T) {
	const prefix = "registry.digitalocean.com/owned/"
	old := "sha256:" + strings.Repeat("a", 64)
	next := "sha256:" + strings.Repeat("b", 64)
	app := testApp()
	m := &mockAppClient{app: app}
	driver := drivers.NewAppPlatformDriverWithClients(m, &mockRegistryClient{reg: &godo.Registry{Name: "owned"}}, "nyc")
	ref := interfaces.ResourceRef{Name: "my-app", Type: "infra.container_service", ProviderID: app.ID}
	spec := interfaces.ResourceSpec{Name: ref.Name, Type: ref.Type, Config: map[string]any{"image": prefix + "app@" + old, "sidecars": []any{map[string]any{"name": "side", "image": prefix + "side@" + old}}}}
	if _, err := driver.Update(t.Context(), ref, spec); err != nil {
		t.Fatal(err)
	}
	app.Spec = m.lastUpdateReq.Spec
	app.ActiveDeployment = &godo.Deployment{ID: "synthetic", Phase: godo.DeploymentPhase_Active, Spec: app.Spec}
	if len(app.Spec.Services) != 2 || app.Spec.Services[1].Image.Digest != old {
		t.Fatal("sidecar image missing on update")
	}
	current, err := driver.Read(t.Context(), ref)
	if err != nil {
		t.Fatal(err)
	}
	diff, err := driver.Diff(t.Context(), spec, current)
	if err != nil || diff.NeedsUpdate {
		t.Fatalf("exact unchanged sidecar needs update: %+v %v", diff, err)
	}
	if hashes, ok := current.Outputs["sidecar_images_hash"].(map[string]any); !ok || len(hashes) != 1 || len(hashes["side"].(string)) != 64 {
		t.Fatal("readback must contain only named image hash, not primary or credentials")
	}
	legacy := *current
	legacy.Outputs = make(map[string]any, len(current.Outputs))
	for k, v := range current.Outputs {
		legacy.Outputs[k] = v
	}
	delete(legacy.Outputs, "sidecar_images_hash")
	if diff, err = driver.Diff(t.Context(), spec, &legacy); err != nil || !diff.NeedsUpdate {
		t.Fatalf("legacy state cannot establish digest no-op: %+v %v", diff, err)
	}
	spec.Config["sidecars"].([]any)[0].(map[string]any)["image"] = prefix + "side:v1"
	if diff, err = driver.Diff(t.Context(), spec, &legacy); err != nil || diff.NeedsUpdate {
		t.Fatalf("legacy tag-only sidecar behavior changed: %+v %v", diff, err)
	}
	spec.Config["sidecars"].([]any)[0].(map[string]any)["image"] = prefix + "side@" + next
	diff, err = driver.Diff(t.Context(), spec, current)
	if err != nil || !diff.NeedsUpdate {
		t.Fatalf("sidecar digest-only change was skipped: %+v %v", diff, err)
	}
}

func TestDigestRefRejectsSilentPathTruncation(t *testing.T) {
	digest := "sha256:" + strings.Repeat("a", 64)
	for _, image := range []string{"ghcr.io/owner/subpath/repo@" + digest, "docker.io/owner/subpath/repo@" + digest, "registry.digitalocean.com/registry/subpath/repo@" + digest, "unknown.example/owner/repo@" + digest, "unknown.example/repo@" + digest, "localhost/repo@" + digest} {
		if s, err := drivers.ParseImageRef(image); err == nil {
			t.Errorf("unsupported path silently reduced to %s/%s", s.Registry, s.Repository)
		}
	}
}

func TestDigestRefPreservesSupportedIdentities(t *testing.T) {
	digest := "sha256:" + strings.Repeat("a", 64)
	for _, tc := range []struct {
		ref, registry, repo string
		kind                godo.ImageSourceSpecRegistryType
	}{
		{"registry.digitalocean.com/owned-registry/app-name", "", "app-name", godo.ImageSourceSpecRegistryType_DOCR},
		{"ghcr.io/owner/app.name", "owner", "app.name", godo.ImageSourceSpecRegistryType_Ghcr},
		{"docker.io/library/alpine", "library", "alpine", godo.ImageSourceSpecRegistryType_DockerHub},
		{"owner/repo_name", "owner", "repo_name", godo.ImageSourceSpecRegistryType_DockerHub},
	} {
		got, err := drivers.ParseImageRef(tc.ref + "@" + digest)
		if err != nil || got.RegistryType != tc.kind || got.Registry != tc.registry || got.Repository != tc.repo || got.Digest != digest || got.Tag != "" {
			t.Fatalf("valid pinned selector %s lost identity: %#v %v", tc.ref, got, err)
		}
	}
	// Historical tag parsing behavior is deliberately unchanged.
	got, err := drivers.ParseImageRef("ghcr.io/owner/subpath/repo:legacy")
	if err != nil || got.Registry != "owner" || got.Repository != "repo" || got.Tag != "legacy" {
		t.Fatalf("legacy tag compatibility changed: %#v %v", got, err)
	}
}

func TestDigestMapRejectsAmbiguousRegistryIdentity(t *testing.T) {
	digest := "sha256:" + strings.Repeat("c", 64)
	for _, img := range []map[string]any{
		{"repository": "nested/repo", "digest": digest},
		{"repository": "app", "registry": "foreign", "digest": digest},
		{"repository": "app", "registry": false, "digest": digest},
		{"repository": "app", "registry_type": false, "digest": digest},
		{"repository": "app", "registry_type": "UNKNOWN", "digest": digest},
		{"repository": "app", "registry_type": "GHCR", "digest": digest},
		{"repository": "app", "registry_type": "DOCKER_HUB", "registry": "owner/path", "digest": digest},
		{"repository": "app", "tag": "", "digest": digest},
		{"repository": "app@" + digest, "tag": "latest"},
	} {
		app := testApp()
		mock := &mockAppClient{app: app}
		driver := drivers.NewAppPlatformDriverWithClient(mock, "nyc")
		spec := interfaces.ResourceSpec{Name: "my-app", Type: "infra.container_service", Config: map[string]any{"image": img}}
		if _, err := driver.Diff(t.Context(), spec, nil); err == nil {
			t.Error("ambiguous digest map accepted by plan")
		}
		if _, err := driver.Update(t.Context(), interfaces.ResourceRef{Name: spec.Name, ProviderID: app.ID}, spec); err == nil || mock.lastUpdateReq != nil {
			t.Error("ambiguous digest map accepted by update")
		}
	}
}
