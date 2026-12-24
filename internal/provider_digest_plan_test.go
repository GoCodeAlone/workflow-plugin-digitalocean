package internal

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/GoCodeAlone/workflow-plugin-digitalocean/internal/drivers"
	"github.com/GoCodeAlone/workflow/interfaces"
	"github.com/digitalocean/godo"
)

// Exercise the same provider Plan and app driver update consumed by wfctl,
// with godo's actual wire serialization and a disposable synthetic HTTP API.
func TestDOProviderPlanApplyDigestSelectors(t *testing.T) {
	digest := "sha256:" + strings.Repeat("a", 64)
	nextDigest := "sha256:" + strings.Repeat("b", 64)
	image := func(repo, digest string) *godo.ImageSourceSpec {
		return &godo.ImageSourceSpec{RegistryType: godo.ImageSourceSpecRegistryType_DOCR, Repository: repo, Digest: digest}
	}
	app := &godo.App{
		ID: "f8b6200c-3bba-48a7-8bf1-7a3e3a885eb5", Spec: &godo.AppSpec{
			Name: "app", Region: "nyc",
			Services: []*godo.AppServiceSpec{
				{Name: "app", Image: image("app", digest), HTTPPort: 8080, InstanceCount: 1},
				{Name: "side", Image: image("side", digest)},
			},
			Workers: []*godo.AppWorkerSpec{{Name: "worker", Image: image("worker", digest)}},
			Jobs: []*godo.AppJobSpec{
				{Name: "before", Kind: godo.AppJobSpecKind_PreDeploy, Image: image("migrate", digest)},
				{Name: "after", Kind: godo.AppJobSpecKind_PostDeploy, Image: image("migrate", digest)},
			},
		},
	}
	app.ActiveDeployment = &godo.Deployment{ID: "previous", Phase: godo.DeploymentPhase_Active, Spec: app.Spec}
	var mu sync.Mutex
	updates := 0
	wantSidecar := digest
	manifestLookups := map[string]int{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method == http.MethodGet && r.URL.Path == "/v2/registry" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"registry": &godo.Registry{Name: "example"}})
			return
		}
		if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v2/registry/example/repositories/") && strings.HasSuffix(r.URL.Path, "/digests") {
			repo := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v2/registry/example/repositories/"), "/digests")
			manifestLookups[repo]++
			if repo != "app" && repo != "migrate" && repo != "side" && repo != "worker" {
				t.Errorf("unexpected manifest repository %s", repo)
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"manifests": []*godo.RepositoryManifest{{RegistryName: "example", Repository: repo, Digest: digest}, {RegistryName: "example", Repository: repo, Digest: nextDigest}}})
			return
		}
		if r.URL.Path != "/v2/apps/f8b6200c-3bba-48a7-8bf1-7a3e3a885eb5" {
			t.Errorf("unexpected API method/path: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		switch r.Method {
		case http.MethodGet:
		case http.MethodPut:
			var req godo.AppUpdateRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Spec == nil {
				t.Errorf("invalid update request: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			for _, job := range req.Spec.Jobs {
				if job.Image == nil || job.Image.Digest != nextDigest || job.Image.Tag != "" || job.Image.Repository != "migrate" {
					t.Errorf("migration selector was not pinned: %+v", job.Image)
				}
			}
			if req.Spec.Services[0].Image.Digest != digest || req.Spec.Services[0].Image.Tag != "" {
				t.Error("unmodified service digest lost")
			}
			if len(req.Spec.Services) != 2 || req.Spec.Services[1].Name != "side" || req.Spec.Services[1].Image == nil || req.Spec.Services[1].Image.Repository != "side" || req.Spec.Services[1].Image.Digest != wantSidecar || req.Spec.Services[1].Image.Tag != "" {
				t.Error("sidecar request lost named exact digest")
			}
			if len(req.Spec.Workers) != 1 || req.Spec.Workers[0].Image == nil || req.Spec.Workers[0].Image.Digest != digest || req.Spec.Workers[0].Image.Tag != "" {
				t.Error("unmodified worker digest lost")
			}
			updates++
			app.Spec = req.Spec
			app.ActiveDeployment = &godo.Deployment{ID: "new-" + strconv.Itoa(updates), Phase: godo.DeploymentPhase_Active, Spec: app.Spec}
		default:
			t.Errorf("unexpected mutation: %s", r.Method)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"app": app})
	}))
	defer server.Close()
	p := newDOProviderForTest(t, server)
	driver := drivers.NewAppPlatformDriverWithClients(p.client.Apps, p.client.Registry, "nyc")
	p.drivers = map[string]interfaces.ResourceDriver{"infra.container_service": driver}
	ref := interfaces.ResourceRef{Name: "app", Type: "infra.container_service", ProviderID: "f8b6200c-3bba-48a7-8bf1-7a3e3a885eb5"}
	spec := interfaces.ResourceSpec{Name: ref.Name, Type: ref.Type, Config: map[string]any{
		"image":    "registry.digitalocean.com/example/app@" + digest,
		"region":   "nyc",
		"sidecars": []any{map[string]any{"name": "side", "image": "registry.digitalocean.com/example/side@" + digest}},
		"workers":  []any{map[string]any{"name": "worker", "image": "registry.digitalocean.com/example/worker@" + digest}},
		"jobs": []any{
			map[string]any{"name": "before", "kind": "pre_deploy", "image": "registry.digitalocean.com/example/migrate@" + nextDigest},
			map[string]any{"name": "after", "kind": "post_deploy", "image": "registry.digitalocean.com/example/migrate@" + nextDigest},
		},
	}}
	read := func() interfaces.ResourceState {
		t.Helper()
		out, err := driver.Read(t.Context(), ref)
		if err != nil {
			t.Fatal(err)
		}
		return interfaces.ResourceState{Name: ref.Name, Type: ref.Type, ProviderID: out.ProviderID, Outputs: out.Outputs}
	}
	current := read()
	plan, err := p.Plan(t.Context(), []interfaces.ResourceSpec{spec}, []interfaces.ResourceState{current})
	if err != nil || len(plan.Actions) != 1 || plan.Actions[0].Action != "update" || plan.Actions[0].Current.ProviderID != ref.ProviderID {
		t.Fatalf("digest-only migration change must yield exact existing app update: plan=%+v err=%v", plan, err)
	}
	if _, err := driver.Update(t.Context(), ref, plan.Actions[0].Resource); err != nil {
		t.Fatal(err)
	}
	plan, err = p.Plan(t.Context(), []interfaces.ResourceSpec{spec}, []interfaces.ResourceState{read()})
	if err != nil || len(plan.Actions) != 0 {
		t.Fatalf("exact digest readback must yield no-op: plan=%+v err=%v", plan, err)
	}
	mu.Lock()
	if updates != 1 {
		t.Errorf("expected one update, got %d", updates)
	}
	mu.Unlock()
	// Independently change only the sidecar digest, with real godo transport.
	mu.Lock()
	wantSidecar = nextDigest
	mu.Unlock()
	spec.Config["sidecars"].([]any)[0].(map[string]any)["image"] = "registry.digitalocean.com/example/side@" + nextDigest
	plan, err = p.Plan(t.Context(), []interfaces.ResourceSpec{spec}, []interfaces.ResourceState{read()})
	if err != nil || len(plan.Actions) != 1 || plan.Actions[0].Action != "update" || plan.Actions[0].Current.ProviderID != ref.ProviderID {
		t.Fatalf("sidecar-only change must plan update: %+v %v", plan, err)
	}
	if _, err = driver.Update(t.Context(), ref, plan.Actions[0].Resource); err != nil {
		t.Fatal(err)
	}
	observed := read()
	active, _ := observed.Outputs["active_deployment_image_digests"].(map[string]any)
	services, _ := active["services"].(map[string]any)
	if services["side"] != nextDigest || services["app"] != digest {
		t.Fatal("active readback lost sidecar or primary digest")
	}
	plan, err = p.Plan(t.Context(), []interfaces.ResourceSpec{spec}, []interfaces.ResourceState{observed})
	if err != nil || len(plan.Actions) != 0 {
		t.Fatalf("sidecar exact readback should no-op: %+v %v", plan, err)
	}
	mu.Lock()
	if updates != 2 {
		t.Errorf("expected two exact updates; got %d", updates)
	}
	for _, repo := range []string{"app", "migrate", "side", "worker"} {
		if manifestLookups[repo] == 0 {
			t.Errorf("actual godo digest manifest GET missing for %s", repo)
		}
	}
	mu.Unlock()
	// A stale state from before component image evidence cannot establish a
	// no-op for an explicit digest. It must require reconciliation.
	legacy := read()
	delete(legacy.Outputs, "jobs_hash")
	plan, err = p.Plan(t.Context(), []interfaces.ResourceSpec{spec}, []interfaces.ResourceState{legacy})
	if err != nil || len(plan.Actions) != 1 || plan.Actions[0].Action != "update" {
		t.Errorf("missing legacy migration image evidence incorrectly treated as no-op: plan=%+v err=%v", plan, err)
	}
}
