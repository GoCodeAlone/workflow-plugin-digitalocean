package drivers

import (
	"encoding/json"
	"net/url"
	"strings"

	"github.com/digitalocean/godo"
)

// ConfirmGuardedAppDesiredSpec checks only the exact acknowledged desired
// state. It is not final deployment success, which needs independent active,
// health and instance observation.
func ConfirmGuardedAppDesiredSpec(raw []byte, appID string, prepared []byte) error {
	env, err := guardedRawObject(raw)
	if err != nil || !guardedExactKeys(env, "app") {
		return errGuardedAppImage
	}
	app, err := guardedRawObject(env["app"])
	if err != nil || !guardedExactKeys(app, "id", "spec") || !guardedRawString(app["id"], appID) {
		return errGuardedAppImage
	}
	want, err := guardedAppHash(prepared)
	got, gotErr := guardedAppHash(app["spec"])
	if err != nil || gotErr != nil || want != got {
		return errGuardedAppImage
	}
	return nil
}

// Observation projects only nonsecret provider identity and census fields.
// No arbitrary raw spec, environment value, command, credential or logs are
// returned; the spec digests bind the independently read exact complete spec.
type GuardedAppComponentEvidence struct {
	Kind                    string                   `json:"kind"`
	Name                    string                   `json:"name"`
	InstanceCount           *int                     `json:"instance_count,omitempty"`
	Autoscaling             bool                     `json:"autoscaling"`
	Image                   *GuardedAppObservedImage `json:"image,omitempty"`
	TerminationGraceSeconds *int                     `json:"termination_grace_seconds,omitempty"`
}
type GuardedAppObservedImage struct {
	RegistryType string `json:"registry_type"`
	Registry     string `json:"registry"`
	Repository   string `json:"repository"`
	Digest       string `json:"digest,omitempty"`
	Tag          string `json:"tag,omitempty"`
}
type GuardedAppDeploymentEvidence struct {
	ID         string                        `json:"id"`
	Phase      string                        `json:"phase"`
	SpecSHA256 string                        `json:"spec_sha256,omitempty"`
	Components []GuardedAppComponentEvidence `json:"components,omitempty"`
}
type GuardedAppHealthComponent struct {
	Name    string `json:"name"`
	State   string `json:"state"`
	Desired *int   `json:"replicas_desired,omitempty"`
	Ready   *int   `json:"replicas_ready,omitempty"`
}
type GuardedAppInstanceEvidence struct {
	ComponentName string `json:"component_name"`
	ComponentType string `json:"component_type"`
	InstanceName  string `json:"instance_name"`
	InstanceAlias string `json:"instance_alias"`
}
type GuardedAppObservation struct {
	Version                    string                        `json:"version"`
	AppID                      string                        `json:"app_id"`
	Region                     string                        `json:"region"`
	DefaultIngress             string                        `json:"default_ingress"`
	DesiredSpecSHA256          string                        `json:"desired_spec_sha256"`
	DesiredComponents          []GuardedAppComponentEvidence `json:"desired_components"`
	Active                     GuardedAppDeploymentEvidence  `json:"active"`
	Pending                    *GuardedAppDeploymentEvidence `json:"pending,omitempty"`
	InProgress                 *GuardedAppDeploymentEvidence `json:"in_progress,omitempty"`
	Selected                   *GuardedAppDeploymentEvidence `json:"selected,omitempty"`
	HealthComponents           []GuardedAppHealthComponent   `json:"health_components"`
	FunctionsComponentsPresent bool                          `json:"functions_components_present"`
	Instances                  []GuardedAppInstanceEvidence  `json:"instances"`
}

func guardedEvidenceToken(s string) bool {
	if len(s) == 0 || len(s) > 253 {
		return false
	}
	for i, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || (i > 0 && (r == '-' || r == '_' || r == '.')) {
			continue
		}
		return false
	}
	return true
}

func guardedIngress(s string) bool {
	if !strings.Contains(s, "://") {
		s = "https://" + s
	}
	u, err := url.Parse(s)
	return err == nil && u.Scheme == "https" && u.User == nil && u.RawQuery == "" && u.Fragment == "" &&
		(u.Path == "" || u.Path == "/") && u.Port() == "" && guardedEvidenceToken(u.Hostname())
}

func guardedRepository(s string) bool {
	if len(s) == 0 || len(s) > 512 {
		return false
	}
	for _, part := range strings.Split(s, "/") {
		if !guardedEvidenceToken(part) {
			return false
		}
	}
	return true
}

func guardedComponentEvidence(raw json.RawMessage) ([]GuardedAppComponentEvidence, error) {
	obj, err := guardedRawObject(raw)
	if err != nil || !guardedExactKeys(obj, "services", "workers", "jobs", "static_sites", "functions", "databases") {
		return nil, errGuardedAppImage
	}
	var result = []GuardedAppComponentEvidence{}
	seen := map[string]bool{}
	for _, kind := range []string{"services", "workers", "jobs", "static_sites", "functions", "databases"} {
		data, present := obj[kind]
		if !present {
			continue
		}
		var rows []rawAppObject
		if json.Unmarshal(data, &rows) != nil || rows == nil {
			return nil, errGuardedAppImage
		}
		for _, row := range rows {
			if !guardedExactKeys(row, "name", "instance_count", "autoscaling", "image", "termination") {
				return nil, errGuardedAppImage
			}
			var item GuardedAppComponentEvidence
			item.Kind = kind
			if json.Unmarshal(row["name"], &item.Name) != nil || !guardedEvidenceToken(item.Name) || seen[item.Name] {
				return nil, errGuardedAppImage
			}
			seen[item.Name] = true
			if count, present := row["instance_count"]; present {
				if json.Unmarshal(count, &item.InstanceCount) != nil || item.InstanceCount == nil || *item.InstanceCount < 0 || *item.InstanceCount > 10000 {
					return nil, errGuardedAppImage
				}
			}
			item.Autoscaling = appImageValuePresent(row["autoscaling"])
			if img, present := row["image"]; present && appImageValuePresent(img) {
				image, err := guardedRawObject(img)
				if err != nil || !guardedExactKeys(image, "registry_type", "registry", "repository", "digest", "tag") {
					return nil, errGuardedAppImage
				}
				var selector GuardedAppObservedImage
				if json.Unmarshal(img, &selector) != nil || !guardedEvidenceToken(selector.RegistryType) || !guardedRepository(selector.Repository) ||
					(selector.Registry != "" && !guardedRepository(selector.Registry)) || (selector.Tag != "" && !guardedEvidenceToken(selector.Tag)) ||
					(selector.Digest != "" && !validImageDigest(selector.Digest)) || (selector.Digest != "" && selector.Tag != "") {
					return nil, errGuardedAppImage
				}
				item.Image = &selector
			}
			if term, present := row["termination"]; present && appImageValuePresent(term) {
				o, err := guardedRawObject(term)
				if err != nil || !guardedExactKeys(o, "grace_period_seconds") {
					return nil, errGuardedAppImage
				}
				if sec, ok := o["grace_period_seconds"]; ok {
					if json.Unmarshal(sec, &item.TerminationGraceSeconds) != nil || item.TerminationGraceSeconds == nil || *item.TerminationGraceSeconds <= 0 || *item.TerminationGraceSeconds > 600 {
						return nil, errGuardedAppImage
					}
				}
			}
			result = append(result, item)
		}
	}
	return result, nil
}

func guardedDeploymentEvidence(raw json.RawMessage, requireSpec bool) (GuardedAppDeploymentEvidence, error) {
	obj, err := guardedRawObject(raw)
	if err != nil || !guardedExactKeys(obj, "id", "phase", "spec") {
		return GuardedAppDeploymentEvidence{}, errGuardedAppImage
	}
	var out GuardedAppDeploymentEvidence
	if json.Unmarshal(obj["id"], &out.ID) != nil || !guardedAppUUID.MatchString(out.ID) ||
		json.Unmarshal(obj["phase"], &out.Phase) != nil || !guardedEvidenceToken(out.Phase) {
		return GuardedAppDeploymentEvidence{}, errGuardedAppImage
	}
	if spec, present := obj["spec"]; present && appImageValuePresent(spec) {
		out.SpecSHA256, err = guardedAppHash(spec)
		if err != nil {
			return GuardedAppDeploymentEvidence{}, errGuardedAppImage
		}
		out.Components, err = guardedComponentEvidence(spec)
		if err != nil {
			return GuardedAppDeploymentEvidence{}, errGuardedAppImage
		}
	} else if requireSpec {
		return GuardedAppDeploymentEvidence{}, errGuardedAppImage
	}
	return out, nil
}

func GuardedAppActiveDeploymentID(appRaw []byte, appID string) (string, error) {
	env, err := guardedRawObject(appRaw)
	if err != nil || !guardedExactKeys(env, "app") {
		return "", GuardedProjectionAppIdentity
	}
	app, err := guardedRawObject(env["app"])
	if err != nil || !guardedExactKeys(app, "id", "active_deployment") ||
		!guardedAppUUID.MatchString(appID) || !guardedRawString(app["id"], appID) {
		return "", GuardedProjectionAppIdentity
	}
	if !appImageValuePresent(app["active_deployment"]) {
		return "", guardedUnavailableActivePointer(app, appID)
	}
	active, err := guardedDeploymentEvidence(app["active_deployment"], false)
	if err != nil {
		return "", GuardedProjectionAppIdentity
	}
	switch godo.DeploymentPhase(active.Phase) {
	case godo.DeploymentPhase_Active:
		return active.ID, nil
	case godo.DeploymentPhase_PendingBuild, godo.DeploymentPhase_Building,
		godo.DeploymentPhase_PendingDeploy, godo.DeploymentPhase_Deploying,
		godo.DeploymentPhase_Superseded:
		// A superseded previous active pointer can be stale during handoff.
		// An unavailable pointer is not proof of progress or a completed update.
		if _, err := guardedDeploymentLineage(app["active_deployment"], active.ID); err != nil {
			return "", GuardedProjectionAppIdentity
		}
		return "", guardedUnavailableActivePointer(app, appID)
	default:
		// Terminal failure, unknown or invalid phase: never mark retryable.
		return "", GuardedProjectionAppIdentity
	}
}

// Validate the complete available app identity/spec and other deployment
// pointers before distinguishing the absence of an active pointer. No
// partial observation is returned and the plugin never retries a mutation.
func guardedUnavailableActivePointer(app rawAppObject, appID string) error {
	result, err := guardedAppObservationHeader(app, appID)
	if err != nil {
		return err
	}
	if err := guardedAppOtherDeploymentPointers(app, &result); err != nil {
		return err
	}
	// Unlike the legacy complete census, the retry classification requires
	// all available pending/in-progress pointers to denote known in-flight
	// deployments, with no malformed or conflicting optional lineage.
	type observedPointer struct {
		deployment GuardedAppDeploymentEvidence
		lineage    GuardedAppDeploymentLineage
	}
	var seen []observedPointer
	if appImageValuePresent(app["active_deployment"]) {
		active, err := guardedDeploymentEvidence(app["active_deployment"], false)
		if err != nil {
			return GuardedProjectionAppIdentity
		}
		lineage, err := guardedDeploymentLineage(app["active_deployment"], active.ID)
		if err != nil {
			return GuardedProjectionAppIdentity
		}
		seen = append(seen, observedPointer{active, lineage})
	}
	for _, slot := range []struct {
		key        string
		deployment *GuardedAppDeploymentEvidence
	}{{"pending_deployment", result.Pending}, {"in_progress_deployment", result.InProgress}} {
		if slot.deployment == nil {
			continue
		}
		switch godo.DeploymentPhase(slot.deployment.Phase) {
		case godo.DeploymentPhase_PendingBuild, godo.DeploymentPhase_Building,
			godo.DeploymentPhase_PendingDeploy, godo.DeploymentPhase_Deploying:
		default:
			return GuardedProjectionOtherDeployments
		}
		lineage, err := guardedDeploymentLineage(app[slot.key], slot.deployment.ID)
		if err != nil {
			return GuardedProjectionOtherDeployments
		}
		for _, previous := range seen {
			if previous.deployment.ID == slot.deployment.ID &&
				(previous.deployment.Phase != slot.deployment.Phase ||
					(previous.deployment.SpecSHA256 != "" && slot.deployment.SpecSHA256 != "" && previous.deployment.SpecSHA256 != slot.deployment.SpecSHA256) ||
					(previous.lineage.PreviousDeploymentID != "" && lineage.PreviousDeploymentID != "" && previous.lineage.PreviousDeploymentID != lineage.PreviousDeploymentID) ||
					(previous.lineage.PhaseLastUpdatedAt != nil && lineage.PhaseLastUpdatedAt != nil && !previous.lineage.PhaseLastUpdatedAt.Equal(*lineage.PhaseLastUpdatedAt))) {
				return GuardedProjectionOtherDeployments
			}
		}
		seen = append(seen, observedPointer{*slot.deployment, lineage})
	}
	return GuardedProjectionActivePointerUnavailable
}

// GuardedAppProjectionError carries only a closed, nonsecret evidence stage.
// It preserves the previous generic error identity and never exposes provider data.
type GuardedAppProjectionError string

const (
	GuardedProjectionAppIdentity              GuardedAppProjectionError = "app_identity"
	GuardedProjectionActivePointerUnavailable GuardedAppProjectionError = "active_pointer_unavailable"
	GuardedProjectionDesiredSpec              GuardedAppProjectionError = "desired_spec"
	GuardedProjectionActiveDeployment         GuardedAppProjectionError = "active_deployment"
	GuardedProjectionOtherDeployments         GuardedAppProjectionError = "other_deployments"
	GuardedProjectionHealth                   GuardedAppProjectionError = "health_shape"
	GuardedProjectionInstances                GuardedAppProjectionError = "instances_shape"
	GuardedProjectionReconciliation           GuardedAppProjectionError = "reconciliation_unproved"
)

func (e GuardedAppProjectionError) Error() string { return errGuardedAppImage.Error() }
func (e GuardedAppProjectionError) Unwrap() error { return errGuardedAppImage }

func guardedAppObservationHeader(app rawAppObject, appID string) (GuardedAppObservation, error) {
	if !guardedExactKeys(app, "region", "default_ingress", "spec", "pending_deployment", "in_progress_deployment") {
		return GuardedAppObservation{}, GuardedProjectionAppIdentity
	}
	region, err := guardedRawObject(app["region"])
	if err != nil || !guardedExactKeys(region, "slug") {
		return GuardedAppObservation{}, GuardedProjectionAppIdentity
	}
	result := GuardedAppObservation{Version: "digitalocean.guarded-app-observation.v1", AppID: appID}
	if json.Unmarshal(region["slug"], &result.Region) != nil || !guardedEvidenceToken(result.Region) ||
		json.Unmarshal(app["default_ingress"], &result.DefaultIngress) != nil || result.DefaultIngress == "" || len(result.DefaultIngress) > 512 || !guardedIngress(result.DefaultIngress) {
		return GuardedAppObservation{}, GuardedProjectionAppIdentity
	}
	result.DesiredSpecSHA256, err = guardedAppHash(app["spec"])
	if err != nil {
		return GuardedAppObservation{}, GuardedProjectionDesiredSpec
	}
	result.DesiredComponents, err = guardedComponentEvidence(app["spec"])
	if err != nil {
		return GuardedAppObservation{}, GuardedProjectionDesiredSpec
	}
	return result, nil
}

func guardedAppOtherDeploymentPointers(app rawAppObject, result *GuardedAppObservation) error {
	for _, slot := range []struct {
		key string
		out **GuardedAppDeploymentEvidence
	}{{"pending_deployment", &result.Pending}, {"in_progress_deployment", &result.InProgress}} {
		if appImageValuePresent(app[slot.key]) {
			d, err := guardedDeploymentEvidence(app[slot.key], false)
			if err != nil {
				return GuardedProjectionOtherDeployments
			}
			*slot.out = &d
		}
	}
	return nil
}

// ProjectGuardedAppObservation requires separately read active (and optional
// historical) deployment objects, plus explicit health and instance arrays.
// It does not infer healthy/complete or current desired==active from a partial
// census; callers compare exact owner expectations and repeat the read.
func ProjectGuardedAppObservation(appRaw, activeRaw, selectedRaw, healthRaw, instancesRaw []byte, appID, selectedID string) (GuardedAppObservation, error) {
	stage := GuardedProjectionAppIdentity
	refuse := func() (GuardedAppObservation, error) { return GuardedAppObservation{}, stage }
	activeID, err := GuardedAppActiveDeploymentID(appRaw, appID)
	if err != nil {
		return GuardedAppObservation{}, err
	}
	env, _ := guardedRawObject(appRaw)
	app, _ := guardedRawObject(env["app"])
	result, err := guardedAppObservationHeader(app, appID)
	if err != nil {
		return GuardedAppObservation{}, err
	}
	readDeployment := func(raw []byte, id string) (GuardedAppDeploymentEvidence, error) {
		e, err := guardedRawObject(raw)
		if err != nil || !guardedExactKeys(e, "deployment") {
			return GuardedAppDeploymentEvidence{}, errGuardedAppImage
		}
		got, err := guardedDeploymentEvidence(e["deployment"], true)
		if err != nil || got.ID != id {
			return GuardedAppDeploymentEvidence{}, errGuardedAppImage
		}
		return got, nil
	}
	stage = GuardedProjectionActiveDeployment
	result.Active, err = readDeployment(activeRaw, activeID)
	if err != nil || result.Active.Phase != "ACTIVE" {
		return refuse()
	}
	pointer, err := guardedDeploymentEvidence(app["active_deployment"], false)
	if err != nil || (pointer.SpecSHA256 != "" && pointer.SpecSHA256 != result.Active.SpecSHA256) {
		return refuse()
	}
	stage = GuardedProjectionOtherDeployments
	if err := guardedAppOtherDeploymentPointers(app, &result); err != nil {
		return refuse()
	}
	if selectedID != "" {
		selected, err := readDeployment(selectedRaw, selectedID)
		if err != nil {
			return refuse()
		}
		result.Selected = &selected
	} else if len(selectedRaw) != 0 {
		return refuse()
	}
	stage = GuardedProjectionHealth
	healthEnv, err := guardedRawObject(healthRaw)
	if err != nil || !guardedExactKeys(healthEnv, "app_health") {
		return refuse()
	}
	health, err := guardedRawObject(healthEnv["app_health"])
	if err != nil || !guardedExactKeys(health, "components", "functions_components") {
		return refuse()
	}
	var healthRows []rawAppObject
	if json.Unmarshal(health["components"], &healthRows) != nil || healthRows == nil || len(healthRows) > 1024 {
		return refuse()
	}
	result.HealthComponents = []GuardedAppHealthComponent{}
	seenHealth := map[string]bool{}
	for _, row := range healthRows {
		if !guardedExactKeys(row, "name", "state", "replicas_desired", "replicas_ready") {
			return refuse()
		}
		var h GuardedAppHealthComponent
		if json.Unmarshal(row["name"], &h.Name) != nil || !guardedEvidenceToken(h.Name) || seenHealth[h.Name] ||
			json.Unmarshal(row["state"], &h.State) != nil || !guardedEvidenceToken(h.State) {
			return refuse()
		}
		seenHealth[h.Name] = true
		for _, count := range []struct {
			key string
			out **int
		}{{"replicas_desired", &h.Desired}, {"replicas_ready", &h.Ready}} {
			if raw, present := row[count.key]; present {
				if json.Unmarshal(raw, count.out) != nil || *count.out == nil || **count.out < 0 || **count.out > 10000 {
					return refuse()
				}
			}
		}
		result.HealthComponents = append(result.HealthComponents, h)
	}
	if raw, present := health["functions_components"]; present && appImageValuePresent(raw) {
		var functions []json.RawMessage
		if json.Unmarshal(raw, &functions) != nil || functions == nil {
			return refuse()
		}
		result.FunctionsComponentsPresent = len(functions) > 0
	}
	stage = GuardedProjectionInstances
	instances, err := guardedRawObject(instancesRaw)
	if err != nil || len(instances) != 1 || !guardedExactKeys(instances, "instances") {
		return refuse()
	}
	var rows []rawAppObject
	if json.Unmarshal(instances["instances"], &rows) != nil || rows == nil || len(rows) > 10000 {
		return refuse()
	}
	result.Instances = []GuardedAppInstanceEvidence{}
	names, aliases := map[string]bool{}, map[[3]string]bool{}
	for _, row := range rows {
		if len(row) != 4 || !guardedExactKeys(row, "component_name", "component_type", "instance_name", "instance_alias") {
			return refuse()
		}
		var instance GuardedAppInstanceEvidence
		for _, field := range []struct {
			key string
			out *string
		}{{"component_name", &instance.ComponentName}, {"component_type", &instance.ComponentType}, {"instance_name", &instance.InstanceName}, {"instance_alias", &instance.InstanceAlias}} {
			if json.Unmarshal(row[field.key], field.out) != nil || !guardedEvidenceToken(*field.out) {
				return refuse()
			}
		}
		alias := [3]string{instance.ComponentType, instance.ComponentName, instance.InstanceAlias}
		if names[instance.InstanceName] || aliases[alias] {
			return refuse()
		}
		names[instance.InstanceName], aliases[alias] = true, true
		result.Instances = append(result.Instances, instance)
	}
	return result, nil
}
