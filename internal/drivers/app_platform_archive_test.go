package drivers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"

	"github.com/GoCodeAlone/workflow/interfaces"
	"github.com/digitalocean/godo"
)

const archiveFixtureID = "f8b6200c-3bba-48a7-8bf1-7a3e3a885eb5"

func archiveFixtureConfig() map[string]any {
	return map[string]any{
		"image":          "ghcr.io/example/app:v1",
		"region":         "nyc",
		"instance_count": 1,
	}
}

func TestAppArchiveExplicitWire(t *testing.T) {
	for _, archive := range []bool{true, false} {
		p := archiveAppUpdateWire{Spec: archiveAppSpecWire{
			AppSpec: &godo.AppSpec{
				Name: "fixture",
				// The explicit wire must override the SDK's omitempty field.
				Maintenance: &godo.AppMaintenanceSpec{Enabled: !archive, Archive: !archive},
			},
			Maintenance: archiveMaintenanceWire{Enabled: archive, Archive: archive},
		}}
		body, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		var out struct {
			Spec struct {
				Name        string `json:"name"`
				Maintenance struct {
					Enabled *bool `json:"enabled"`
					Archive *bool `json:"archive"`
				} `json:"maintenance"`
			} `json:"spec"`
		}
		if err := json.Unmarshal(body, &out); err != nil {
			t.Fatal(err)
		}
		if out.Spec.Name != "fixture" || out.Spec.Maintenance.Enabled == nil ||
			out.Spec.Maintenance.Archive == nil || *out.Spec.Maintenance.Enabled != archive ||
			*out.Spec.Maintenance.Archive != archive {
			t.Fatalf("explicit archive=%v not preserved", archive)
		}
	}
}

func TestAppArchiveExistingPairedLifecycle(t *testing.T) {
	ctx := context.Background()
	config := archiveFixtureConfig()
	initial, err := buildAppSpec("fixture", config, "nyc")
	if err != nil {
		t.Fatal(err)
	}
	app := &godo.App{
		ID:   archiveFixtureID,
		Spec: initial,
		ActiveDeployment: &godo.Deployment{
			ID: "active-before", Phase: godo.DeploymentPhase_Active, Spec: initial,
		},
	}
	var mu sync.Mutex
	var puts int
	var rejectUnknownField bool
	var alterAcknowledgement bool
	var lastWireArchive bool
	var lastWirePresent bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != "/v2/apps/"+archiveFixtureID {
			http.Error(w, "unexpected fixture route", http.StatusBadRequest)
			return
		}
		switch r.Method {
		case http.MethodGet:
			if rejectUnknownField {
				raw, _ := json.Marshal(app)
				var projected map[string]any
				_ = json.Unmarshal(raw, &projected)
				projected["spec"].(map[string]any)["new_provider_field"] = "unmanaged"
				_ = json.NewEncoder(w).Encode(map[string]any{"app": projected})
				return
			}
		case http.MethodPut:
			puts++
			var wire struct {
				Spec                    json.RawMessage `json:"spec"`
				UpdateAllSourceVersions bool            `json:"update_all_source_versions"`
			}
			var maintenance struct {
				Maintenance struct {
					Archive *bool `json:"archive"`
					Enabled *bool `json:"enabled"`
				} `json:"maintenance"`
			}
			var typed godo.AppSpec
			if json.NewDecoder(r.Body).Decode(&wire) != nil ||
				json.Unmarshal(wire.Spec, &maintenance) != nil ||
				json.Unmarshal(wire.Spec, &typed) != nil ||
				wire.UpdateAllSourceVersions || maintenance.Maintenance.Archive == nil ||
				maintenance.Maintenance.Enabled == nil ||
				*maintenance.Maintenance.Archive != *maintenance.Maintenance.Enabled ||
				!sameNonMaintenanceSpec(app.Spec, &typed) {
				http.Error(w, "invalid fixture write", http.StatusBadRequest)
				return
			}
			lastWirePresent, lastWireArchive = true, *maintenance.Maintenance.Archive
			app.Spec = &typed
			app.InProgressDeployment = &godo.Deployment{
				ID:    "target-" + map[bool]string{true: "archive", false: "restore"}[lastWireArchive],
				Phase: godo.DeploymentPhase_Deploying, Spec: &typed,
			}
			if alterAcknowledgement {
				wrong := *app.Spec
				wrong.Region = "sfo"
				ack := *app
				ack.Spec = &wrong
				_ = json.NewEncoder(w).Encode(map[string]any{"app": &ack})
				return
			}
		default:
			http.Error(w, "unexpected fixture method", http.StatusMethodNotAllowed)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"app": app})
	}))
	defer srv.Close()
	client := godo.NewClient(srv.Client())
	client.BaseURL, err = url.Parse(srv.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	driver := NewAppPlatformDriver(client, "nyc")
	ref := interfaces.ResourceRef{Name: "fixture", ProviderID: archiveFixtureID}
	spec := interfaces.ResourceSpec{Name: "fixture", Config: config}

	for _, archive := range []bool{true, false} {
		config["maintenance"] = map[string]any{"archive": archive}
		start, err := driver.Read(ctx, ref)
		if err != nil {
			t.Fatal(err)
		}
		diff, err := driver.Diff(ctx, spec, start)
		if err != nil || diff == nil || !diff.NeedsUpdate || diff.NeedsReplace ||
			len(diff.Changes) != 1 || diff.Changes[0].Path != "maintenance.archive" {
			t.Fatalf("archive=%v: missing exclusive archive diff: %v", archive, err)
		}

		if archive {
			mu.Lock()
			rejectUnknownField = true
			mu.Unlock()
			if _, err := driver.Update(ctx, ref, spec); err == nil {
				t.Fatal("unknown provider spec field accepted")
			}
			mu.Lock()
			rejectUnknownField = false
			mu.Unlock()

			config["instance_count"] = 2
			if _, err := driver.Update(ctx, ref, spec); err == nil {
				t.Fatal("unrelated instance-count change accepted")
			}
			config["instance_count"] = 1
			if _, err := driver.Update(ctx, interfaces.ResourceRef{Name: "fixture"}, spec); err == nil {
				t.Fatal("archive name-only identity accepted")
			}
			mu.Lock()
			before := puts
			mu.Unlock()
			if before != 0 {
				t.Fatal("refused lifecycle performed write")
			}
		}

		if archive {
			// The provider accepted the request but returned a different
			// nonmaintenance spec in its acknowledgement. Preserve the
			// original authorization and prohibit a blind second write.
			mu.Lock()
			alterAcknowledgement = true
			mu.Unlock()
		}
		pending, err := driver.Update(ctx, ref, spec)
		if archive {
			mu.Lock()
			alterAcknowledgement = false
			mu.Unlock()
			if err == nil || pending != nil {
				t.Fatal("altered acknowledgement accepted")
			}
			if _, err := driver.Update(ctx, ref, spec); err == nil {
				t.Fatal("unconfirmed archive was replayed")
			}
			pending, err = driver.Read(ctx, ref)
			if err != nil {
				t.Fatal(err)
			}
		} else if err != nil {
			t.Fatalf("archive=%v: %v", archive, err)
		}
		if pending.Status != "pending" {
			t.Fatalf("archive=%v: pending target reported %q", archive, pending.Status)
		}
		mu.Lock()
		wireOK := lastWirePresent && lastWireArchive == archive
		mu.Unlock()
		if !wireOK {
			t.Fatalf("archive=%v: absent or wrong explicit wire", archive)
		}
		health, err := driver.HealthCheck(ctx, ref)
		if err != nil || health == nil || health.Healthy {
			t.Fatalf("archive=%v: stale active or deploying target accepted", archive)
		}
		mu.Lock()
		app.ActiveDeployment = app.InProgressDeployment
		app.ActiveDeployment.Phase = godo.DeploymentPhase_Active
		app.InProgressDeployment = nil
		correctSpec := app.ActiveDeployment.Spec
		wrongSpec := *correctSpec
		wrongSpec.Maintenance = &godo.AppMaintenanceSpec{Archive: !archive, Enabled: !archive}
		app.ActiveDeployment.Spec = &wrongSpec
		mu.Unlock()
		health, err = driver.HealthCheck(ctx, ref)
		if err != nil || health == nil || health.Healthy {
			t.Fatalf("archive=%v: ACTIVE target with wrong archive state accepted", archive)
		}
		mu.Lock()
		wrongEnabled := *correctSpec
		wrongEnabled.Maintenance = &godo.AppMaintenanceSpec{Archive: archive, Enabled: !archive}
		app.ActiveDeployment.Spec = &wrongEnabled
		mu.Unlock()
		health, err = driver.HealthCheck(ctx, ref)
		if err != nil || health == nil || health.Healthy {
			t.Fatalf("archive=%v: ACTIVE target with wrong enabled state accepted", archive)
		}
		mu.Lock()
		wrongApp := *correctSpec
		wrongApp.Name = "foreign-spec"
		app.ActiveDeployment.Spec = &wrongApp
		mu.Unlock()
		health, err = driver.HealthCheck(ctx, ref)
		if err != nil || health == nil || health.Healthy {
			t.Fatalf("archive=%v: ACTIVE target with unrelated spec mismatch accepted", archive)
		}
		mu.Lock()
		app.ActiveDeployment.Spec = correctSpec
		originalAppSpec := app.Spec
		drift := *correctSpec
		drift.Region = "sfo"
		// Both snapshots agree with one another, but they are not the
		// immutable authorized desired spec.
		app.Spec, app.ActiveDeployment.Spec = &drift, &drift
		mu.Unlock()
		health, err = driver.HealthCheck(ctx, ref)
		if err != nil || health == nil || health.Healthy {
			t.Fatalf("archive=%v: both-drifted ACTIVE target accepted", archive)
		}
		mu.Lock()
		drift = *correctSpec
		drift.Maintenance = &godo.AppMaintenanceSpec{
			Archive: archive, Enabled: archive, OfflinePageURL: "https://example.invalid/other",
		}
		app.Spec, app.ActiveDeployment.Spec = &drift, &drift
		mu.Unlock()
		health, err = driver.HealthCheck(ctx, ref)
		if err != nil || health == nil || health.Healthy {
			t.Fatalf("archive=%v: both-drifted offline page accepted", archive)
		}
		mu.Lock()
		app.Spec = originalAppSpec
		app.ActiveDeployment.Spec = correctSpec
		mu.Unlock()
		health, err = driver.HealthCheck(ctx, ref)
		if err != nil || health == nil || !health.Healthy {
			t.Fatalf("archive=%v: matching active target not verified: %v", archive, err)
		}
		final, err := driver.Read(ctx, ref)
		if err != nil {
			t.Fatal(err)
		}
		wantStatus := "running"
		if archive {
			wantStatus = "archived"
		}
		if final.Status != wantStatus {
			t.Fatalf("archive=%v: status %q, want %q", archive, final.Status, wantStatus)
		}
		diff, err = driver.Diff(ctx, spec, final)
		if err != nil || diff == nil || diff.NeedsUpdate {
			t.Fatalf("archive=%v: settled target not idempotent: %v", archive, err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if puts != 2 {
		t.Fatalf("expected exactly two lifecycle writes, observed %d", puts)
	}
}

func TestAppArchiveIntentAndUnknownReadback(t *testing.T) {
	driver := NewAppPlatformDriverWithClient(nil, "nyc")
	cfg := archiveFixtureConfig()
	current := &interfaces.ResourceOutput{Outputs: map[string]any{}}
	for _, value := range []any{"true", nil, 1} {
		cfg["maintenance"] = map[string]any{"archive": value}
		if _, err := driver.Diff(context.Background(), interfaces.ResourceSpec{Config: cfg}, current); err == nil {
			t.Fatalf("nonboolean archive accepted")
		}
	}
	cfg["maintenance"] = map[string]any{"archive": true, "enabled": false}
	if _, err := driver.Diff(context.Background(), interfaces.ResourceSpec{Config: cfg}, current); err == nil {
		t.Fatal("conflicting maintenance mode accepted")
	}
	cfg["maintenance"] = map[string]any{"archive": true}
	if _, err := driver.Diff(context.Background(), interfaces.ResourceSpec{Config: cfg}, current); err == nil {
		t.Fatal("unknown previous archive readback accepted")
	}
	delete(cfg, "maintenance")
	// Existing configurations without explicit archive intent remain unmanaged.
	if archive, err := appArchiveIntent(cfg); err != nil || archive != nil {
		t.Fatal("omission managed archive unexpectedly")
	}
}
