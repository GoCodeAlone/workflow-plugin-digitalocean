package drivers

import (
	"encoding/json"
	"reflect"
	"regexp"
	"time"
)

// GuardedAppDeploymentLineage is independently read provider identity evidence.
// Missing optional fields are not invented and do not establish a transition.
type GuardedAppDeploymentLineage struct {
	ID                   string     `json:"id"`
	PreviousDeploymentID string     `json:"previous_deployment_id,omitempty"`
	PhaseLastUpdatedAt   *time.Time `json:"phase_last_updated_at,omitempty"`
}

// GuardedAppLineageObservation is an explicit opt-in projection. The
// ordinary observation v1 wire shape and its complete census stay unchanged.
type GuardedAppLineageObservation struct {
	Version         string                       `json:"version"`
	Observation     GuardedAppObservation        `json:"observation"`
	ActiveLineage   GuardedAppDeploymentLineage  `json:"active_lineage"`
	SelectedLineage *GuardedAppDeploymentLineage `json:"selected_lineage,omitempty"`
}

var guardedLineageTimestamp = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]{1,9})?(Z|[+-]([01][0-9]|2[0-3]):[0-5][0-9])$`)

func guardedDeploymentLineage(raw json.RawMessage, id string) (GuardedAppDeploymentLineage, error) {
	obj, err := guardedRawObject(raw)
	if err != nil || !guardedExactKeys(obj, "id", "previous_deployment_id", "phase_last_updated_at") ||
		!guardedAppUUID.MatchString(id) || !guardedRawString(obj["id"], id) {
		return GuardedAppDeploymentLineage{}, errGuardedAppImage
	}
	result := GuardedAppDeploymentLineage{ID: id}
	if raw, present := obj["previous_deployment_id"]; present {
		if json.Unmarshal(raw, &result.PreviousDeploymentID) != nil ||
			!guardedAppUUID.MatchString(result.PreviousDeploymentID) || result.PreviousDeploymentID == id {
			return GuardedAppDeploymentLineage{}, errGuardedAppImage
		}
	}
	if raw, present := obj["phase_last_updated_at"]; present {
		var value string
		if json.Unmarshal(raw, &value) != nil || !guardedLineageTimestamp.MatchString(value) {
			return GuardedAppDeploymentLineage{}, errGuardedAppImage
		}
		stamp, err := time.Parse(time.RFC3339Nano, value)
		if err != nil || stamp.IsZero() {
			return GuardedAppDeploymentLineage{}, errGuardedAppImage
		}
		stamp = stamp.UTC()
		result.PhaseLastUpdatedAt = &stamp
	}
	return result, nil
}

func guardedReadDeploymentLineage(raw []byte, id string) (GuardedAppDeploymentLineage, error) {
	env, err := guardedRawObject(raw)
	if err != nil || !guardedExactKeys(env, "deployment") {
		return GuardedAppDeploymentLineage{}, errGuardedAppImage
	}
	return guardedDeploymentLineage(env["deployment"], id)
}

// ProjectGuardedAppLineageObservation first requires the complete ordinary
// observation, then projects only typed lineage fields from separately read
// active and selected deployment objects. Pointer metadata, if present,
// cannot contradict that separately read evidence or establish missing data.
func ProjectGuardedAppLineageObservation(appRaw, activeRaw, selectedRaw, healthRaw, instancesRaw []byte, appID, selectedID string) (GuardedAppLineageObservation, error) {
	observation, err := ProjectGuardedAppObservation(appRaw, activeRaw, selectedRaw, healthRaw, instancesRaw, appID, selectedID)
	if err != nil {
		return GuardedAppLineageObservation{}, err
	}
	active, err := guardedReadDeploymentLineage(activeRaw, observation.Active.ID)
	if err != nil {
		return GuardedAppLineageObservation{}, GuardedProjectionActiveDeployment
	}
	env, _ := guardedRawObject(appRaw)
	app, _ := guardedRawObject(env["app"])
	pointer, err := guardedDeploymentLineage(app["active_deployment"], observation.Active.ID)
	if err != nil || (pointer.PreviousDeploymentID != "" && pointer.PreviousDeploymentID != active.PreviousDeploymentID) ||
		(pointer.PhaseLastUpdatedAt != nil && (active.PhaseLastUpdatedAt == nil || !pointer.PhaseLastUpdatedAt.Equal(*active.PhaseLastUpdatedAt))) {
		return GuardedAppLineageObservation{}, GuardedProjectionActiveDeployment
	}
	result := GuardedAppLineageObservation{
		Version: "digitalocean.guarded-app-observation-lineage.v1", Observation: observation,
		ActiveLineage: active,
	}
	if observation.Selected != nil {
		selected, err := guardedReadDeploymentLineage(selectedRaw, observation.Selected.ID)
		if err != nil || (selected.ID == active.ID && (!reflect.DeepEqual(selected, active) || !reflect.DeepEqual(*observation.Selected, observation.Active))) {
			return GuardedAppLineageObservation{}, GuardedProjectionOtherDeployments
		}
		result.SelectedLineage = &selected
	}
	return result, nil
}

// GuardedAppImageReconciliation proves the current provider postimage equals
// the existing pure transform of an independently read historical preimage.
// It is not an original mutation receipt, permission to mutate or proof of
// workload health/retirement; callers perform their own complete census.
type GuardedAppImageReconciliation struct {
	Version                string    `json:"version"`
	AppID                  string    `json:"app_id"`
	PreviousDeploymentID   string    `json:"previous_deployment_id"`
	ActiveDeploymentID     string    `json:"active_deployment_id"`
	IntentSHA256           string    `json:"intent_sha256"`
	PreimageSHA256         string    `json:"preimage_sha256"`
	PostimageSHA256        string    `json:"postimage_sha256"`
	ActivePhaseUpdatedAt   time.Time `json:"active_phase_updated_at"`
	PreviousPhaseUpdatedAt time.Time `json:"previous_phase_updated_at"`
	// The CLI compares the complete internal paired census, not just the
	// public proof fields. This sanitized projection is not serialized.
	lineage GuardedAppLineageObservation
}

// ProjectGuardedAppImageReconciliation uses the same complete guarded census
// and lineage proof, without contacting a mutation backend. The exact
// historical deployment bytes, not a reconstructed spec, supply the old
// immutable preimage for the same guarded image/env-pin transformer.
func ProjectGuardedAppImageReconciliation(appRaw, activeRaw, previousRaw, healthRaw, instancesRaw []byte, intent GuardedAppImageIntent) (GuardedAppImageReconciliation, error) {
	refuse := func() (GuardedAppImageReconciliation, error) {
		return GuardedAppImageReconciliation{}, GuardedProjectionReconciliation
	}
	if !intent.valid() {
		return refuse()
	}
	lineage, err := ProjectGuardedAppLineageObservation(appRaw, activeRaw, previousRaw, healthRaw, instancesRaw, intent.AppID, intent.ActiveDeploymentID)
	if err != nil {
		return GuardedAppImageReconciliation{}, err
	}
	census := lineage.Observation
	if census.Pending != nil || census.InProgress != nil || census.Selected == nil || lineage.SelectedLineage == nil ||
		census.Active.ID == intent.ActiveDeploymentID || census.Selected.ID != intent.ActiveDeploymentID ||
		census.Selected.Phase != "SUPERSEDED" || census.Selected.SpecSHA256 != intent.ExpectedSpecSHA256 ||
		lineage.ActiveLineage.PreviousDeploymentID != intent.ActiveDeploymentID ||
		lineage.ActiveLineage.PhaseLastUpdatedAt == nil || lineage.SelectedLineage.PhaseLastUpdatedAt == nil ||
		census.Active.SpecSHA256 != census.DesiredSpecSHA256 {
		return refuse()
	}
	env, err := guardedRawObject(previousRaw)
	if err != nil || !guardedExactKeys(env, "deployment") {
		return refuse()
	}
	previous, err := guardedRawObject(env["deployment"])
	if err != nil || !guardedExactKeys(previous, "id", "phase", "spec") ||
		!guardedRawString(previous["id"], intent.ActiveDeploymentID) || !guardedRawString(previous["phase"], "SUPERSEDED") {
		return refuse()
	}
	pre, err := guardedAppHash(previous["spec"])
	if err != nil || pre != intent.ExpectedSpecSHA256 {
		return refuse()
	}
	plan, _, err := transformGuardedAppImagePreimage(previous["spec"], previous["spec"], intent, pre)
	if err != nil || plan.PostimageSHA256 != census.Active.SpecSHA256 {
		return refuse()
	}
	return GuardedAppImageReconciliation{
		Version: "digitalocean.guarded-app-image-reconciliation.v1", AppID: intent.AppID,
		PreviousDeploymentID: intent.ActiveDeploymentID, ActiveDeploymentID: census.Active.ID,
		IntentSHA256: plan.IntentSHA256, PreimageSHA256: plan.PreimageSHA256, PostimageSHA256: plan.PostimageSHA256,
		ActivePhaseUpdatedAt: *lineage.ActiveLineage.PhaseLastUpdatedAt, PreviousPhaseUpdatedAt: *lineage.SelectedLineage.PhaseLastUpdatedAt,
		lineage: lineage,
	}, nil
}
