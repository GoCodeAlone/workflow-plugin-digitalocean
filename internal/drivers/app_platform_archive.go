package drivers

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/GoCodeAlone/workflow/interfaces"
	"github.com/digitalocean/godo"
)

// This is an explicit lifecycle transition, not ordinary maintenance-mode
// drift. Omission does not authorize archive or restore.
func appArchiveIntent(cfg map[string]any) (*bool, error) {
	raw, ok := cfg["maintenance"].(map[string]any)
	if !ok {
		return nil, nil
	}
	value, present := raw["archive"]
	if !present {
		return nil, nil
	}
	archive, ok := value.(bool)
	if !ok {
		return nil, errors.New("app archive must be an explicit Boolean")
	}
	if value, present := raw["enabled"]; present {
		enabled, ok := value.(bool)
		if !ok || enabled != archive {
			return nil, errors.New("archive transition requires maintenance enabled to match archive")
		}
	}
	return &archive, nil
}

func specArchived(spec *godo.AppSpec) bool {
	return spec != nil && spec.Maintenance != nil && spec.Maintenance.Archive
}

func specMaintenanceEnabled(spec *godo.AppSpec) bool {
	return spec != nil && spec.Maintenance != nil && spec.Maintenance.Enabled
}

func activeArchiveState(app *godo.App) (bool, bool) {
	if app == nil || app.ActiveDeployment == nil || app.ActiveDeployment.ID == "" ||
		app.ActiveDeployment.Phase != godo.DeploymentPhase_Active || app.ActiveDeployment.Spec == nil {
		return false, false
	}
	return specArchived(app.ActiveDeployment.Spec), true
}

func archiveTransitionReady(app *godo.App) bool {
	active, known := activeArchiveState(app)
	return app != nil && app.Spec != nil && known &&
		active == specArchived(app.Spec) &&
		specMaintenanceEnabled(app.Spec) == specMaintenanceEnabled(app.ActiveDeployment.Spec) &&
		appOfflinePage(app.Spec) == appOfflinePage(app.ActiveDeployment.Spec) &&
		sameNonMaintenanceSpec(app.Spec, app.ActiveDeployment.Spec) &&
		app.PendingDeployment == nil && app.InProgressDeployment == nil
}

// The SDK omits false in AppMaintenanceSpec. Keep its typed AppSpec and
// standard authenticated update transport, but encode lifecycle booleans
// explicitly. Do not promote the raw response spec into a write.
type archiveMaintenanceWire struct {
	Enabled        bool   `json:"enabled"`
	Archive        bool   `json:"archive"`
	OfflinePageURL string `json:"offline_page_url,omitempty"`
}

type archiveAppSpecWire struct {
	*godo.AppSpec
	Maintenance archiveMaintenanceWire `json:"maintenance"`
}

type archiveAppUpdateWire struct {
	Spec                    archiveAppSpecWire `json:"spec"`
	UpdateAllSourceVersions bool               `json:"update_all_source_versions"`
}

// Canonical typed projection with explicit maintenance booleans. The expected
// digest is held only in the owned transition state; it is never logged or
// persisted to public output. Nil and all-false SDK maintenance normalize to
// the same explicit wire, but unrelated fields are not normalized away.
func archiveWireDigest(wire archiveAppSpecWire) string {
	if wire.AppSpec == nil {
		return ""
	}
	body, err := json.Marshal(wire)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

func observedArchiveDigest(spec *godo.AppSpec) string {
	return archiveWireDigest(archiveAppSpecWire{
		AppSpec: spec,
		Maintenance: archiveMaintenanceWire{
			Enabled: specMaintenanceEnabled(spec), Archive: specArchived(spec),
			OfflinePageURL: appOfflinePage(spec),
		},
	})
}

// Re-read using the same SDK and reject fields the pinned typed SDK cannot
// faithfully represent. Only the owner-supplied typed spec is ever written.
func readTypedArchiveApp(ctx context.Context, c *godo.Client, appID string) (*godo.App, error) {
	if !isUUIDLike(appID) {
		return nil, errors.New("archive operation requires exact App Platform ID")
	}
	req, err := c.NewRequest(ctx, http.MethodGet, "/v2/apps/"+appID, nil)
	if err != nil {
		return nil, errors.New("archive application read request unavailable")
	}
	var result struct {
		App json.RawMessage `json:"app"`
	}
	if _, err := c.Do(ctx, req, &result); err != nil {
		return nil, errors.New("archive application read unavailable")
	}
	return decodeTypedArchiveApp(result.App, appID)
}

func decodeTypedArchiveApp(raw json.RawMessage, appID string) (*godo.App, error) {
	var app godo.App
	var body struct {
		Spec             json.RawMessage `json:"spec"`
		ActiveDeployment *struct {
			Spec json.RawMessage `json:"spec"`
		} `json:"active_deployment"`
	}
	if json.Unmarshal(raw, &app) != nil || json.Unmarshal(raw, &body) != nil ||
		app.ID != appID || app.Spec == nil || len(body.Spec) == 0 {
		return nil, errors.New("archive application identity or spec unavailable")
	}
	if !knownArchiveSpec(body.Spec) || (body.ActiveDeployment != nil && !knownArchiveSpec(body.ActiveDeployment.Spec)) {
		return nil, errors.New("archive application contains unsupported spec fields")
	}
	return &app, nil
}

func knownArchiveSpec(raw json.RawMessage) bool {
	if len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return false
	}
	var typed godo.AppSpec
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	return decoder.Decode(&typed) == nil
}

// A lifecycle update does not authorize image, service, job, worker, domain,
// environment, or other spec changes. Conservative typed equality (with
// normal SDK omission semantics) rejects normalization drift instead of
// replaying provider-managed or redacted fields.
func sameNonMaintenanceSpec(current, desired *godo.AppSpec) bool {
	if current == nil || desired == nil {
		return false
	}
	old, next := *current, *desired
	old.Maintenance, next.Maintenance = nil, nil
	a, errA := json.Marshal(&old)
	b, errB := json.Marshal(&next)
	return errA == nil && errB == nil && bytes.Equal(a, b)
}

func appOfflinePage(spec *godo.AppSpec) string {
	if spec != nil && spec.Maintenance != nil {
		return spec.Maintenance.OfflinePageURL
	}
	return ""
}

func (d *AppPlatformDriver) updateArchiveLifecycle(ctx context.Context, ref interfaces.ResourceRef, desired *godo.AppSpec, before *godo.App, archive bool) (*interfaces.ResourceOutput, error) {
	if d.archiveClient == nil || !isUUIDLike(ref.ProviderID) || before == nil ||
		before.ID != ref.ProviderID || !archiveTransitionReady(before) {
		return nil, errors.New("archive requires the exact settled application and typed SDK")
	}
	current, err := readTypedArchiveApp(ctx, d.archiveClient, ref.ProviderID)
	if err != nil {
		return nil, err
	}
	if !archiveTransitionReady(current) || current.ActiveDeployment.ID != before.ActiveDeployment.ID ||
		specArchived(current.Spec) != specArchived(before.Spec) ||
		specArchived(current.Spec) == archive || current.Spec.Name != desired.Name ||
		!sameNonMaintenanceSpec(current.Spec, desired) ||
		appOfflinePage(current.Spec) != appOfflinePage(desired) {
		return nil, errors.New("archive transition conflicts with current application or unrelated spec changes")
	}
	payload := archiveAppUpdateWire{
		Spec: archiveAppSpecWire{
			AppSpec: desired,
			Maintenance: archiveMaintenanceWire{
				Enabled:        archive,
				Archive:        archive,
				OfflinePageURL: appOfflinePage(desired),
			},
		},
	}
	expectedDigest := archiveWireDigest(payload.Spec)
	if expectedDigest == "" {
		return nil, errors.New("archive desired spec unavailable")
	}
	req, err := d.archiveClient.NewRequest(ctx, http.MethodPut, "/v2/apps/"+ref.ProviderID, &payload)
	if err != nil {
		return nil, errors.New("archive update request unavailable")
	}
	// Remember the immutable authorized digest before the single PUT. A lost
	// or altered acknowledgement must not permit a second write or a weaker
	// health check in this driver instance. This is not a provider-side CAS.
	wait := appDeploymentWaitState{
		previousActiveDeploymentID: current.ActiveDeployment.ID,
		archiveTarget:              &archive,
		archiveExpectedSpecDigest:  expectedDigest,
	}
	d.setUpdateDeploymentState(ref.ProviderID, wait)
	var result struct {
		App json.RawMessage `json:"app"`
	}
	if _, err := d.archiveClient.Do(ctx, req, &result); err != nil {
		return nil, errors.New("archive update outcome unconfirmed")
	}
	app, err := decodeTypedArchiveApp(result.App, ref.ProviderID)
	if err != nil || observedArchiveDigest(app.Spec) != expectedDigest {
		return nil, errors.New("archive update acknowledgement unconfirmed")
	}
	target := selectUpdateDeployment(app, current.ActiveDeployment.ID)
	wait.targetDeploymentID = deploymentID(target)
	d.setUpdateDeploymentState(ref.ProviderID, wait)
	return appOutput(app), nil
}

func archiveHealthError(app *godo.App, expected bool, target *godo.Deployment, expectedDigest string) error {
	if !archiveTransitionReady(app) || specArchived(app.Spec) != expected ||
		specMaintenanceEnabled(app.Spec) != expected ||
		(target != nil && app.ActiveDeployment.ID != target.ID) {
		return errors.New("waiting for matching active App Platform archive state")
	}
	if expectedDigest != "" && (observedArchiveDigest(app.Spec) != expectedDigest ||
		observedArchiveDigest(app.ActiveDeployment.Spec) != expectedDigest) {
		return errors.New("archive readback differs from the authorized typed specification")
	}
	return nil
}
