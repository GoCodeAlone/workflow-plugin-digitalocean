package drivers_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoCodeAlone/workflow-plugin-digitalocean/internal/drivers"
	"github.com/GoCodeAlone/workflow/interfaces"
	"github.com/digitalocean/godo"
)

const archiveFixtureID = "f81d4fae-7dec-11d0-a765-00a0c91e6bf6"

func archiveFixtureSpec(archive bool) map[string]any {
	return map[string]any{
		"name": "example-app",
		"region": "nyc",
		"maintenance": map[string]any{
			"archive": archive, "enabled": true,
			"offline_page_url": "https://example.invalid/offline",
		},
		"envs": []any{map[string]any{
			"key": "EXAMPLE_SECRET", "type": "SECRET",
			"scope": "RUN_TIME", "value": "EV[synthetic-opaque]",
		}},
		"services": []any{map[string]any{
			"name": "web", "instance_count": float64(2),
			"image": map[string]any{"registry_type": "DOCR", "repository": "example", "tag": "v1"},
		}},
		"workers": []any{map[string]any{"name": "queue", "instance_count": float64(1)}},
		"domains": []any{map[string]any{"domain": "example.invalid", "type": "PRIMARY"}},
	}
}

func archiveFixtureApp(spec map[string]any, depID string, pending bool) map[string]any {
	app := map[string]any{
		"id": archiveFixtureID, "spec": spec,
		"active_deployment": map[string]any{"id": depID, "phase": "ACTIVE", "spec": spec},
	}
	if pending {
		app["in_progress_deployment"] = map[string]any{"id": "pending", "phase": "DEPLOYING"}
	}
	return map[string]any{"app": app}
}

func archiveFixtureConfig(archive bool) map[string]any {
	return map[string]any{
		"provider": "do-provider",
		"image": "registry.digitalocean.com/example/example:v1",
		"instance_count": float64(2),
		"maintenance": map[string]any{"archive": archive},
	}
}

func TestAppPlatformArchiveStateAwareWire(t *testing.T) {
	for _, tc := range []struct {
		name string
		old, want bool
		invalidPrior string
		pending, rejectPUT bool
		drift, postPending, postMismatch bool
		disabled, omitted, postUnrelated bool
		nameAlias bool
		localWaiter bool
	}{
		{name: "archive", want: true},
		{name: "archive-normalizes-enabled-false", want: true, disabled: true},
		{name: "archive-normalizes-enabled-omitted", want: true, omitted: true},
		{name: "restore-explicit-false", old: true},
		{name: "already-archived", old: true, want: true},
		{name: "already-restored"},
		{name: "prior-absent", want: true, invalidPrior: "absent"},
		{name: "prior-adopted", want: true, invalidPrior: "adoption"},
		{name: "prior-legacy", want: true, invalidPrior: "legacy"},
		{name: "prior-foreign", want: true, invalidPrior: "foreign"},
		{name: "prior-recovery-debt", want: true, invalidPrior: "debt"},
		{name: "prior-missing-observation", want: true, invalidPrior: "no-observation"},
		{name: "prior-observation-mismatch", want: true, invalidPrior: "observation"},
		{name: "unrelated-config-change", want: true, invalidPrior: "mixed"},
		{name: "pending-deployment", want: true, pending: true},
		{name: "fresh-get-unrelated-drift", want: true, drift: true},
		{name: "raw-spec-name-alias", want: true, nameAlias: true},
		{name: "local-ordinary-waiter", want: true, localWaiter: true},
		{name: "post-put-pending", want: true, postPending: true},
		{name: "post-put-active-mismatch", want: true, postMismatch: true},
		{name: "post-put-unrelated-drift", want: true, postUnrelated: true},
		{name: "uncertain-put-no-replay", want: true, rejectPUT: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := archiveFixtureSpec(tc.old)
			after := archiveFixtureSpec(tc.want)
			if tc.disabled {
				before["maintenance"].(map[string]any)["enabled"] = false
				after["maintenance"].(map[string]any)["enabled"] = false
			}
			if tc.omitted {
				delete(before["maintenance"].(map[string]any), "enabled")
				delete(after["maintenance"].(map[string]any), "enabled")
			}
			if tc.nameAlias {
				before["Name"] = before["name"]
				delete(before, "name")
			}
			current := archiveFixtureApp(before, "deployment-before", tc.pending)
			var mu sync.Mutex
			var puts, gets, other int
			var routes []string
			var mismatch bool
			ordinarySetup := tc.localWaiter
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path != "/v2/apps/"+archiveFixtureID {
					other++
					http.Error(w, "unexpected route", http.StatusBadRequest)
					return
				}
				routes = append(routes, r.Method)
				switch r.Method {
				case http.MethodGet:
					gets++
					if tc.drift && gets == 2 {
						drifted := archiveFixtureSpec(tc.old)
						drifted["maintenance"].(map[string]any)["offline_page_url"] = "https://example.invalid/changed"
						current = archiveFixtureApp(drifted, "deployment-before", false)
					}
					_ = json.NewEncoder(w).Encode(current)
				case http.MethodPut:
					puts++
					if ordinarySetup {
						// Ordinary Update receives the old active deployment, so its real waiter remains outstanding.
						_ = json.NewEncoder(w).Encode(current)
						return
					}
					var body map[string]any
					dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
					if err := dec.Decode(&body); err != nil ||
						!reflect.DeepEqual(body, map[string]any{"spec": after}) {
						mismatch = true
						http.Error(w, "wrong overlay", http.StatusBadRequest)
						return
					}
					terminalSpec := after
					if tc.disabled || tc.omitted {
						terminalSpec = archiveFixtureSpec(tc.want)
					}
					terminal := archiveFixtureApp(terminalSpec, "deployment-after", false)
					current = terminal
					if tc.rejectPUT {
						// The synthetic mutation committed; the client sees an uncertain result.
						http.Error(w, "synthetic unknown outcome", http.StatusServiceUnavailable)
						return
					}
					if tc.postPending {
						current = archiveFixtureApp(after, "deployment-after", true)
					}
					if tc.postMismatch {
						current = archiveFixtureApp(after, "deployment-after", false)
						current["app"].(map[string]any)["active_deployment"] = map[string]any{
							"id": "deployment-before", "phase": "ACTIVE", "spec": before,
						}
					}
					if tc.postUnrelated {
						drifted := archiveFixtureSpec(tc.want)
						drifted["maintenance"].(map[string]any)["offline_page_url"] = "https://example.invalid/changed"
						current = archiveFixtureApp(drifted, "deployment-after", false)
					}
					// The response claims terminal success; only a new GET can detect the mismatch.
					_ = json.NewEncoder(w).Encode(terminal)
				default:
					other++
					http.Error(w, "unexpected method", http.StatusBadRequest)
				}
			}))
			defer srv.Close()
			client := godo.NewClient(srv.Client())
			baseURL, err := url.Parse(srv.URL + "/")
			if err != nil {
				t.Fatal(err)
			}
			client.BaseURL = baseURL
			driver := drivers.NewAppPlatformDriver(client, "nyc")
			ref := interfaces.ResourceRef{Name: "example-app", Type: "infra.container_service", ProviderID: archiveFixtureID}
			spec := interfaces.ResourceSpec{Name: ref.Name, Type: ref.Type, Config: archiveFixtureConfig(tc.want)}
			prior := &interfaces.ResourceState{
				ID: "resource-example", Name: ref.Name, Type: ref.Type, Provider: "digitalocean",
				ProviderRef: "do-provider", ProviderID: ref.ProviderID, AppliedConfigSource: "apply",
				AppliedConfig: archiveFixtureConfig(tc.old),
				Outputs: map[string]any{"maintenance_archive": tc.old},
				Lifecycle: &interfaces.ResourceLifecycle{Generation: "owned-generation", Phase: interfaces.ResourcePhaseActive},
			}
			switch tc.invalidPrior {
			case "absent":
				prior = nil
			case "adoption":
				prior.AppliedConfigSource = "adoption"
			case "legacy":
				prior.AppliedConfigSource = ""
			case "foreign":
				prior.ProviderID = "94aef33b-510d-40bc-a207-3a1b562a0f49"
			case "debt":
				prior.Lifecycle.Phase = interfaces.ResourcePhaseCloudDeletePending
			case "no-observation":
				delete(prior.Outputs, "maintenance_archive")
			case "observation":
				prior.Outputs["maintenance_archive"] = !tc.old
			case "mixed":
				spec.Config["instance_count"] = float64(3)
			}
			if tc.localWaiter {
				setupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				_, setupErr := driver.Update(setupCtx, ref, interfaces.ResourceSpec{
					Name: ref.Name, Type: ref.Type,
					Config: map[string]any{"image": "docker.io/library/nginx:latest"},
				})
				cancel()
				mu.Lock()
				validSetup := setupErr == nil && reflect.DeepEqual(routes, []string{"GET", "PUT"}) && other == 0
				ordinarySetup = false
				routes, gets, puts, other = nil, 0, 0, 0
				mu.Unlock()
				if !validSetup {
					t.Fatal("ordinary update setup did not create its real waiter")
				}
			}
			updater, ok := any(driver).(interfaces.ResourceStateUpdater)
			if !ok {
				t.Fatal("app driver lacks authoritative state-aware update")
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			out, err := updater.UpdateWithState(ctx, ref, spec, prior)
			mu.Lock()
			defer mu.Unlock()
			if tc.invalidPrior != "" || tc.pending || tc.drift || tc.nameAlias || tc.localWaiter {
				if err == nil || out != nil || puts != 0 || other != 0 {
					t.Fatal("unqualified transition was not refused before effect")
				}
				if tc.localWaiter && len(routes) != 0 {
					t.Fatal("outstanding waiter was not refused before network action")
				}
				if tc.nameAlias && !reflect.DeepEqual(routes, []string{"GET"}) {
					t.Fatal("name alias refusal did not observe actual invalid response")
				}
				if tc.drift && !reflect.DeepEqual(routes, []string{"GET", "GET"}) {
					t.Fatal("drift refusal did not observe the fresh unrelated change")
				}
				return
			}
			if tc.rejectPUT {
				if err == nil || out != nil || puts != 1 || other != 0 || mismatch ||
					!reflect.DeepEqual(routes, []string{"GET", "GET", "PUT"}) {
					t.Fatal("uncertain committed put was replayed or misreported")
				}
				return
			}
			if tc.postPending || tc.postMismatch || tc.postUnrelated {
				if err == nil || out != nil || puts != 1 || other != 0 || mismatch ||
					!reflect.DeepEqual(routes, []string{"GET", "GET", "PUT", "GET"}) {
					t.Fatal("post-put readback was not independently refused")
				}
				return
			}
			wantPuts := 0
			wantRoutes := []string{"GET"}
			if tc.old != tc.want {
				wantPuts = 1
				wantRoutes = []string{"GET", "GET", "PUT", "GET"}
			}
			if err != nil || out == nil || out.ProviderID != ref.ProviderID ||
				out.Outputs["maintenance_archive"] != tc.want || puts != wantPuts ||
				gets < 1 || other != 0 || mismatch || !reflect.DeepEqual(routes, wantRoutes) {
				t.Fatal("owned transition did not preserve exact full-spec wire and custody")
			}
			wantStatus := "maintenance"
			if tc.want {
				wantStatus = "archived"
			}
			if out.Status != wantStatus {
				t.Fatal("terminal archive or maintained restore status was misreported")
			}
		})
	}
}

func TestAppPlatformArchiveTerminalObservation(t *testing.T) {
	for _, tc := range []struct {
		name string
		pending, activeArchive bool
		wantArchived bool
	}{
		{name: "active-confirmed", activeArchive: true, wantArchived: true},
		{name: "desired-only"},
		{name: "pending-not-terminal", pending: true, activeArchive: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := testApp()
			app.Spec.Maintenance = &godo.AppMaintenanceSpec{Archive: true, Enabled: true}
			app.ActiveDeployment = &godo.Deployment{
				ID: "deployment-current", Phase: godo.DeploymentPhase_Active,
				Spec: &godo.AppSpec{Maintenance: &godo.AppMaintenanceSpec{Archive: tc.activeArchive}},
			}
			if tc.pending {
				app.PendingDeployment = &godo.Deployment{ID: "deployment-pending"}
			}
			client := &mockAppClient{app: app}
			driver := drivers.NewAppPlatformDriverWithClient(client, "nyc")
			ref := interfaces.ResourceRef{Name: app.Spec.Name, Type: "infra.container_service", ProviderID: app.ID}
			out, err := driver.Read(context.Background(), ref)
			if err != nil || out == nil || (out.Status == "archived") != tc.wantArchived {
				t.Fatal("archive terminal observation did not reflect active deployment custody")
			}
			if out.Outputs["maintenance_archive"] != true {
				t.Fatal("desired flag and terminal status were conflated")
			}
			if client.lastUpdateReq != nil || client.lastCreateReq != nil || client.createDeploymentCalled {
				t.Fatal("read attempted mutation")
			}
		})
	}
}

func TestAppPlatformArchiveOrdinaryMaintenanceWaitUnchanged(t *testing.T) {
	app := testApp()
	app.Spec.Maintenance = &godo.AppMaintenanceSpec{Enabled: true}
	app.ActiveDeployment.ID = "dep-old"
	app.ActiveDeployment.Spec = &godo.AppSpec{Maintenance: &godo.AppMaintenanceSpec{Enabled: true}}
	mock := &mockAppClient{app: app}
	dns := &mockDomainsClient{domain: &godo.Domain{Name: "example.com"}, expectedDomain: "example.com",
		records: []godo.DomainRecord{{ID: 10, Type: "CNAME", Name: "www", Data: "old.ondigitalocean.app.", TTL: 1800}}}
	d := drivers.NewAppPlatformDriverWithDNSClient(mock, dns, "nyc3")
	ref := interfaces.ResourceRef{Name: "my-app", ProviderID: app.ID}
	if _, err := d.Update(context.Background(), ref, interfaces.ResourceSpec{
		Name: ref.Name, Config: map[string]any{"image": "registry.digitalocean.com/myrepo/myapp:v2"},
	}); err != nil {
		t.Fatal("ordinary update failed")
	}
	if mock.lastUpdateReq == nil {
		t.Fatal("ordinary update did not reach the existing mutation path")
	}
	result, err := d.HealthCheck(context.Background(), ref)
	if err != nil || result == nil || result.Healthy ||
		!strings.Contains(result.Message, "waiting for deployment after update") {
		t.Fatal("ordinary maintenance bypassed update target wait")
	}
	// A foreign terminal archive observation cannot satisfy the outstanding ordinary update.
	app.Spec.Maintenance.Archive = true
	app.ActiveDeployment.Spec.Maintenance.Archive = true
	app.ActiveDeployment.ID = "dep-other"
	app.DefaultIngress = "https://new.ondigitalocean.app"
	app.Spec.Domains = []*godo.AppDomainSpec{{Domain: "www.example.com", Zone: "example.com"}}
	result, err = d.HealthCheck(context.Background(), ref)
	if err != nil || result == nil || result.Healthy ||
		len(dns.editedRecords) != 0 || len(dns.createdRecords) != 0 || len(dns.deletedRecords) != 0 {
		t.Fatal("external archive improperly completed ordinary waiter or mutated DNS")
	}
	app.Spec.Maintenance.Archive = false
	app.ActiveDeployment.Spec.Maintenance.Archive = false
	app.ActiveDeployment.ID = "dep-old"
	app.Spec.Domains = nil
	mock.deployments = []*godo.Deployment{{
		ID: "dep-new", Phase: godo.DeploymentPhase_Active, PreviousDeploymentID: "dep-old",
	}}
	result, err = d.HealthCheck(context.Background(), ref)
	if err != nil || result == nil || !result.Healthy {
		t.Fatal("ordinary maintenance did not finish existing deployment target wait")
	}
}
