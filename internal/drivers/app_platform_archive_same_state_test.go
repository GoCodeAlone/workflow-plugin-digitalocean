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

// Explicit archive/restore is a lifecycle command, not authorization to
// perform an ordinary update when the requested state already exists.
func TestAppArchiveSameStateExplicitUpdate(t *testing.T) {
	for _, tc := range []struct {
		name    string
		archive bool
		drift   string
	}{
		{"archived_exact", true, ""},
		{"restored_exact", false, ""},
		{"archived_unrelated_spec", true, "spec"},
		{"restored_unrelated_spec", false, "spec"},
		{"archived_unknown_provider_field", true, "unknown"},
		{"restored_unknown_provider_field", false, "unknown"},
		{"archived_active_mismatch", true, "active"},
		{"restored_active_mismatch", false, "active"},
		{"archived_foreign_first_observation", true, "foreign-first"},
		{"restored_foreign_first_observation", false, "foreign-first"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			config := archiveFixtureConfig()
			config["maintenance"] = map[string]any{"enabled": tc.archive, "archive": tc.archive}
			current, err := buildAppSpec("fixture", config, "nyc")
			if err != nil {
				t.Fatal(err)
			}
			active := current
			if tc.drift == "active" {
				changed := *current
				changed.Region = "sfo"
				active = &changed
			}
			app := &godo.App{
				ID:   archiveFixtureID,
				Spec: current,
				ActiveDeployment: &godo.Deployment{
					ID: "settled-active", Phase: godo.DeploymentPhase_Active, Spec: active,
				},
			}
			var mu sync.Mutex
			var writes, reads int
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				if r.Method != http.MethodGet {
					writes++
					http.Error(w, "unexpected fixture write", http.StatusBadRequest)
					return
				}
				reads++
				if r.URL.Path != "/v2/apps/"+archiveFixtureID {
					t.Error("unexpected fixture GET path")
					http.Error(w, "unexpected fixture route", http.StatusBadRequest)
					return
				}
				if tc.drift == "foreign-first" && reads == 1 {
					foreign := *app
					foreign.ID = "6ddfd218-d8af-4ea6-ad80-73e16c58a1bb"
					_ = json.NewEncoder(w).Encode(map[string]any{"app": &foreign})
					return
				}
				if tc.drift == "unknown" {
					raw, _ := json.Marshal(app)
					var body map[string]any
					_ = json.Unmarshal(raw, &body)
					body["spec"].(map[string]any)["future_unmanaged_field"] = true
					_ = json.NewEncoder(w).Encode(map[string]any{"app": body})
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
			if tc.drift == "spec" {
				config["instance_count"] = 2
			}
			ref := interfaces.ResourceRef{Name: "fixture", ProviderID: archiveFixtureID}
			spec := interfaces.ResourceSpec{Name: "fixture", Config: config}
			out, err := driver.Update(ctx, ref, spec)
			mu.Lock()
			gotWrites, gotReads := writes, reads
			mu.Unlock()
			if gotWrites != 0 || gotReads == 0 {
				t.Fatalf("same-state update did not use exact read-only observation: reads=%d writes=%d", gotReads, gotWrites)
			}
			if tc.drift != "" {
				if err == nil || out != nil {
					t.Fatal("same-state lifecycle accepted mismatched or unsupported evidence")
				}
				return
			}
			wantStatus := "running"
			if tc.archive {
				wantStatus = "archived"
			}
			if err != nil || out == nil || out.ProviderID != archiveFixtureID || out.Status != wantStatus ||
				out.Outputs["maintenance_archive_desired"] != tc.archive ||
				out.Outputs["maintenance_archive_active"] != tc.archive ||
				out.Outputs["maintenance_archive_settled"] != true ||
				out.Outputs["active_deployment_id"] != "settled-active" {
				t.Fatalf("exact same-state lifecycle was not a read-only no-op: archive=%v", tc.archive)
			}
		})
	}
}
