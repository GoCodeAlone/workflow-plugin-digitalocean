package drivers_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/GoCodeAlone/workflow-plugin-digitalocean/internal/drivers"
	"github.com/GoCodeAlone/workflow/interfaces"
	"github.com/digitalocean/godo"
)

// Regression discovered by independent reviewer Ada. An explicitly named
// registry cannot silently become the implicit account registry.
func TestExplicitDOCRDigestRequiresKnownRegistryIdentity(t *testing.T) {
	digest := "sha256:" + strings.Repeat("a", 64)
	for _, tc := range []struct {
		name     string
		registry drivers.RegistryClient
	}{
		{"nil_client", nil},
		{"different_registry", &mockRegistryClient{reg: &godo.Registry{Name: "actual-registry"}}},
		{"api_denied", &mockRegistryClient{err: errors.New("synthetic registry GET denied")}},
		{"nil_registry", &mockRegistryClient{}},
		{"missing_registry_name", &mockRegistryClient{reg: &godo.Registry{}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := testApp()
			client := &mockAppClient{app: app}
			driver := drivers.NewAppPlatformDriverWithClients(client, tc.registry, "nyc")
			ref := interfaces.ResourceRef{Name: "my-app", Type: "infra.container_service", ProviderID: app.ID}
			spec := interfaces.ResourceSpec{Name: ref.Name, Type: ref.Type, Config: map[string]any{"image": "registry.digitalocean.com/declared-but-unverified/app@" + digest}}
			_, err := driver.Diff(t.Context(), spec, nil)
			if err == nil {
				t.Error("planning accepted an unverified named registry")
			} else if strings.Contains(err.Error(), "synthetic registry GET denied") {
				t.Error("raw registry API error escaped verification")
			}
			if _, err := driver.Create(t.Context(), spec); err == nil || client.lastCreateReq != nil {
				t.Error("unverified registry create reached mutation")
			}
			_, err = driver.Update(t.Context(), ref, spec)
			if err == nil || client.lastUpdateReq != nil {
				if client.lastUpdateReq != nil {
					t.Errorf("unverified registry Update transmitted implicit registry=%q repository=%q digest=%q", client.lastUpdateReq.Spec.Services[0].Image.Registry, client.lastUpdateReq.Spec.Services[0].Image.Repository, client.lastUpdateReq.Spec.Services[0].Image.Digest)
				}
				t.Errorf("expected refusal before cloud mutation, error=%v", err)
			}
		})
	}
}

func TestDOCRDigestRegistryIdentityCompatibility(t *testing.T) {
	digest := "sha256:" + strings.Repeat("a", 64)
	for _, tc := range []struct {
		name     string
		registry drivers.RegistryClient
		image    any
	}{
		{"verified_named", &mockRegistryClient{reg: &godo.Registry{Name: "declared"}}, "registry.digitalocean.com/declared/app@" + digest},
		{"implicit_nil_client", nil, map[string]any{"repository": "app", "digest": digest}},
		{"implicit_denied", &mockRegistryClient{err: errors.New("synthetic-private-error")}, map[string]any{"repository": "app", "digest": digest}},
		{"tag_nil_client", nil, "registry.digitalocean.com/legacy/app:v1"},
		{"tag_denied", &mockRegistryClient{err: errors.New("synthetic-private-error")}, "registry.digitalocean.com/legacy/app:v1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := testApp()
			client := &mockAppClient{app: app}
			driver := drivers.NewAppPlatformDriverWithClients(client, tc.registry, "nyc")
			ref := interfaces.ResourceRef{Name: "my-app", Type: "infra.container_service", ProviderID: app.ID}
			spec := interfaces.ResourceSpec{Name: ref.Name, Type: ref.Type, Config: map[string]any{"image": tc.image}}
			if diff, err := driver.Diff(t.Context(), spec, nil); err != nil || !diff.NeedsUpdate {
				t.Fatalf("legitimate selector plan failed: %+v %v", diff, err)
			}
			if _, err := driver.Update(t.Context(), ref, spec); err != nil || client.lastUpdateReq == nil {
				t.Fatalf("legitimate selector update failed: %v", err)
			}
			wire := client.lastUpdateReq.Spec.Services[0].Image
			if wire.Registry != "" || wire.Repository != "app" {
				t.Fatal("DOCR expected implicit registry only on wire")
			}
			if tc.name == "verified_named" || strings.HasPrefix(tc.name, "implicit") {
				if wire.Digest != digest || wire.Tag != "" {
					t.Fatal("exact digest lost")
				}
			} else if wire.Tag != "v1" || wire.Digest != "" {
				t.Fatal("legacy tag changed")
			}
		})
	}
}

func TestNamedChildDOCRDigestRequiresVerifiedRegistryIdentity(t *testing.T) {
	digest := "sha256:" + strings.Repeat("a", 64)
	for _, key := range []string{"jobs", "workers", "sidecars"} {
		t.Run(key, func(t *testing.T) {
			app := testApp()
			client := &mockAppClient{app: app}
			driver := drivers.NewAppPlatformDriverWithClient(client, "nyc")
			ref := interfaces.ResourceRef{Name: "my-app", Type: "infra.container_service", ProviderID: app.ID}
			spec := interfaces.ResourceSpec{Name: ref.Name, Type: ref.Type, Config: map[string]any{"image": "registry.digitalocean.com/legacy/app:v1", key: []any{map[string]any{"name": "child", "image": "registry.digitalocean.com/declared/child@" + digest}}}}
			if _, err := driver.Diff(t.Context(), spec, nil); err == nil {
				t.Fatal("child registry identity was not verified")
			}
			if _, err := driver.Create(t.Context(), spec); err == nil || client.lastCreateReq != nil {
				t.Fatal("unverified child reached create")
			}
			if _, err := driver.Update(t.Context(), ref, spec); err == nil || client.lastUpdateReq != nil {
				t.Fatal("unverified child reached update")
			}
		})
	}
}
