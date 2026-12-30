package drivers_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/GoCodeAlone/workflow-plugin-digitalocean/internal/drivers"
	"github.com/GoCodeAlone/workflow/interfaces"
	"github.com/digitalocean/godo"
)

// The archive flag is an explicit app-wide lifecycle intent. It is not
// ordinary maintenance mode and must not turn an omitted flag into restore.
func TestAppPlatformArchiveReadContract(t *testing.T) {
	for _, tc := range []struct {
		name     string
		archive  bool
		maint    *godo.AppMaintenanceSpec
	}{
		{name: "running"},
		{name: "maintenance-not-archived", maint: &godo.AppMaintenanceSpec{Enabled: true}},
		{name: "archived", archive: true, maint: &godo.AppMaintenanceSpec{Enabled: true, Archive: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := testApp()
			app.Spec.Maintenance = tc.maint
			app.ActiveDeployment.ID = "dep-existing"
			client := &mockAppClient{app: app}
			driver := drivers.NewAppPlatformDriverWithClient(client, "nyc")
			ref := interfaces.ResourceRef{Name: app.Spec.Name, Type: "infra.container_service", ProviderID: app.ID}
			out, err := driver.Read(context.Background(), ref)
			if err != nil || out == nil || out.ProviderID != app.ID {
				t.Fatal("matched owned app read failed")
			}
			got, explicit := out.Outputs["maintenance_archive"].(bool)
			if !explicit || got != tc.archive {
				t.Fatal("read did not expose exact observed archive flag")
			}
			if client.lastUpdateReq != nil || client.lastCreateReq != nil || client.createDeploymentCalled {
				t.Fatal("read attempted a mutation")
			}
		})
	}
}

func TestAppPlatformArchiveDiffContract(t *testing.T) {
	for _, tc := range []struct {
		name       string
		current    bool
		desired    map[string]any
		wantChange bool
		wantErr    bool
	}{
		{name: "archive", desired: map[string]any{"archive": true}, wantChange: true},
		{name: "restore", current: true, desired: map[string]any{"archive": false}, wantChange: true},
		{name: "already-archived", current: true, desired: map[string]any{"archive": true}},
		{name: "already-restored", desired: map[string]any{"archive": false}},
		{name: "omitted-unmanaged", current: true},
		{name: "ordinary-maintenance-unmanaged", current: true, desired: map[string]any{"enabled": true}},
		{name: "invalid-archive-type", desired: map[string]any{"archive": "false"}, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := testApp()
			client := &mockAppClient{app: app}
			driver := drivers.NewAppPlatformDriverWithClient(client, "nyc")
			cfg := map[string]any{}
			if tc.desired != nil {
				cfg["maintenance"] = tc.desired
			}
			current := &interfaces.ResourceOutput{
				Name: app.Spec.Name, Type: "infra.container_service", ProviderID: app.ID,
				Outputs: map[string]any{"expose": "public", "maintenance_archive": tc.current},
			}
			diff, err := driver.Diff(context.Background(), interfaces.ResourceSpec{Name: app.Spec.Name, Type: "infra.container_service", Config: cfg}, current)
			if tc.wantErr {
				if err == nil {
					t.Fatal("non-boolean explicit archive intent was accepted")
				}
				return
			}
			if err != nil || diff == nil {
				t.Fatalf("matched archive diff failed: %v", err)
			}
			if diff.NeedsReplace || diff.NeedsUpdate != tc.wantChange {
				t.Fatal("archive intent was not one reversible in-place change")
			}
			if tc.wantChange {
				if len(diff.Changes) != 1 || diff.Changes[0].Path != "maintenance.archive" ||
					diff.Changes[0].Old != tc.current || diff.Changes[0].New != !tc.current || diff.Changes[0].ForceNew {
					t.Fatal("archive diff did not report exact old and new booleans")
				}
			} else if len(diff.Changes) != 0 {
				t.Fatal("omitted or matched archive intent changed the plan")
			}
			if client.lastUpdateReq != nil || client.lastCreateReq != nil || client.createDeploymentCalled {
				t.Fatal("diff attempted a mutation")
			}
		})
	}
}

func TestAppPlatformArchiveLegacyUpdateRequiresState(t *testing.T) {
	for _, archive := range []bool{true, false} {
		name := "restore"
		if archive {
			name = "archive"
		}
		t.Run(name, func(t *testing.T) {
			app := testApp()
			app.ActiveDeployment.ID = "dep-existing"
			app.Spec.Maintenance = &godo.AppMaintenanceSpec{Enabled: !archive, Archive: !archive}
			client := &mockAppClient{app: app}
			driver := drivers.NewAppPlatformDriverWithClient(client, "nyc")
			ref := interfaces.ResourceRef{Name: app.Spec.Name, Type: "infra.container_service", ProviderID: app.ID}
			spec := interfaces.ResourceSpec{Name: app.Spec.Name, Type: ref.Type, Config: map[string]any{
				"image": "registry.digitalocean.com/myrepo/myapp:v1",
				"instance_count": 2,
				"maintenance": map[string]any{"archive": archive},
			}}
			out, err := driver.Update(context.Background(), ref, spec)
			if err == nil || out != nil || client.lastUpdateReq != nil || client.lastCreateReq != nil || client.createDeploymentCalled {
				t.Fatal("explicit archive transition without authoritative prior state reached mutation or returned success")
			}
		})
	}
}

// This is a matched control for the actual pinned client wire contract,
// not a test of a future updater. The explicit false restore value must
// use another already-supported encoding path, not the typed bool.
func TestAppPlatformArchivePinnedWireControl(t *testing.T) {
	for _, archive := range []bool{true, false} {
		name := "restore-false-omitted"
		if archive {
			name = "archive-true-encoded"
		}
		t.Run(name, func(t *testing.T) {
			raw, err := json.Marshal(&godo.AppUpdateRequest{Spec: &godo.AppSpec{
				Name: "my-app", Maintenance: &godo.AppMaintenanceSpec{Archive: archive},
			}})
			if err != nil {
				t.Fatal("pinned request encode failed")
			}
			var body struct {
				Spec struct {
					Maintenance map[string]json.RawMessage `json:"maintenance"`
				} `json:"spec"`
			}
			if json.Unmarshal(raw, &body) != nil || body.Spec.Maintenance == nil {
				t.Fatal("matched maintenance request missing")
			}
			value, present := body.Spec.Maintenance["archive"]
			if archive && (!present || string(value) != "true") {
				t.Fatal("pinned client failed to encode archive true")
			}
			if !archive && present {
				t.Fatal("pinned restore behavior changed; re-evaluate explicit-false encoder")
			}
		})
	}
}
