package drivers

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"strings"
	"unicode/utf8"
)

type appImageSelector struct {
	RegistryType string `json:"registry_type"`
	Registry     string `json:"registry"`
	Repository   string `json:"repository"`
	Tag          string `json:"tag"`
	Digest       string `json:"digest"`
}

type appImageTarget struct {
	Kind, Name string // Kind is "services" or "workers".
	Expected   appImageSelector
	Digest     string
}

type appImageUpdate struct {
	AppID, ActiveID string
	Targets         []appImageTarget
}

type rawAppObject map[string]json.RawMessage

var (
	appImageDigest  = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	errAppImageSpec = errors.New("existing app is not eligible for image-only update")
)

// prepareAppImageSpec consumes a raw App Platform GET response. It returns only
// a copy of the desired GET spec with only image selector edits. It does not
// reconcile other desired/active fields, establish writable spec eligibility,
// or authorize a write. A future caller needs a fresh reconciled spec and writer
// serialization. The returned body can contain opaque values, so do not log it.
func prepareAppImageSpec(body []byte, req appImageUpdate) ([]byte, error) {
	if len(body) > 2<<20 || !utf8.Valid(body) || strings.TrimSpace(req.AppID) == "" || strings.TrimSpace(req.ActiveID) == "" || len(req.Targets) == 0 {
		return nil, errAppImageSpec
	}
	if err := validateAppImageJSON(body); err != nil {
		return nil, err
	}
	var result struct {
		App struct {
			ID       string          `json:"id"`
			Spec     rawAppObject    `json:"spec"`
			Pending  json.RawMessage `json:"pending_deployment"`
			Progress json.RawMessage `json:"in_progress_deployment"`
			Active   struct {
				ID, Phase string
				Spec      rawAppObject
			} `json:"active_deployment"`
		} `json:"app"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, errAppImageSpec
	}
	app := result.App
	if app.ID != req.AppID || app.Active.ID != req.ActiveID || app.Active.Phase != "ACTIVE" ||
		app.Spec == nil || app.Active.Spec == nil || appImageValuePresent(app.Pending) || appImageValuePresent(app.Progress) {
		return nil, errAppImageSpec
	}

	desired, err := appImageComponents(app.Spec)
	if err != nil {
		return nil, err
	}
	active, err := appImageComponents(app.Active.Spec)
	if err != nil {
		return nil, err
	}
	type componentKey struct{ kind, name string }
	seen := make(map[componentKey]bool)
	changed := make(map[string]bool)
	for _, target := range req.Targets {
		key := componentKey{target.Kind, target.Name}
		if (target.Kind != "services" && target.Kind != "workers") || target.Name == "" ||
			seen[key] || !appImageDigest.MatchString(target.Digest) || !validExpectedImage(target.Expected) {
			return nil, errAppImageSpec
		}
		seen[key] = true
		current, currentImage, err := findAppComponentImage(desired[target.Kind], target.Name)
		if err != nil {
			return nil, err
		}
		_, activeImage, err := findAppComponentImage(active[target.Kind], target.Name)
		if err != nil || !sameAppImage(currentImage, target.Expected) || !sameAppImage(activeImage, target.Expected) {
			return nil, errAppImageSpec
		}
		delete(currentImage, "tag")
		currentImage["digest"], _ = json.Marshal(target.Digest) // a validated string
		current["image"], err = json.Marshal(currentImage)
		if err != nil {
			return nil, errAppImageSpec
		}
		changed[target.Kind] = true
	}
	for kind := range changed {
		app.Spec[kind], err = json.Marshal(desired[kind])
		if err != nil {
			return nil, errAppImageSpec
		}
	}
	return json.Marshal(app.Spec)
}

func appImageValuePresent(raw json.RawMessage) bool {
	raw = bytes.TrimSpace(raw)
	return len(raw) > 0 && !bytes.Equal(raw, []byte("null"))
}

func validExpectedImage(image appImageSelector) bool {
	return image.RegistryType != "" && image.Repository != "" &&
		((image.Tag != "" && image.Digest == "") || (image.Tag == "" && appImageDigest.MatchString(image.Digest)))
}

// Reject globally ambiguous names, including unrelated component kinds. This
// lets the caller address a service/worker by its declared kind and unique name.
func appImageComponents(spec rawAppObject) (map[string][]rawAppObject, error) {
	if !eligibleAppImageEnvs(spec["envs"]) {
		return nil, errAppImageSpec
	}
	byKind := make(map[string][]rawAppObject)
	names := make(map[string]bool)
	for _, kind := range []string{"services", "workers", "jobs", "static_sites", "functions", "databases"} {
		data, ok := spec[kind]
		if !ok {
			continue
		}
		var components []rawAppObject
		if json.Unmarshal(data, &components) != nil {
			return nil, errAppImageSpec
		}
		for _, component := range components {
			var name string
			if json.Unmarshal(component["name"], &name) != nil || strings.TrimSpace(name) == "" || names[name] || !eligibleAppImageEnvs(component["envs"]) {
				return nil, errAppImageSpec
			}
			names[name] = true
		}
		byKind[kind] = components
	}
	return byKind, nil
}

// Encrypted/opaque values are preserved as received, not interpreted or
// logged. A missing secret value is not a spec eligible for preparation;
// provider acceptance of opaque value round-trips remains unqualified.
func eligibleAppImageEnvs(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return true
	}
	var envs []struct {
		Type  string
		Value *string
	}
	if json.Unmarshal(raw, &envs) != nil {
		return false
	}
	for _, env := range envs {
		if strings.EqualFold(env.Type, "SECRET") && (env.Value == nil || strings.TrimSpace(*env.Value) == "") {
			return false
		}
	}
	return true
}

func findAppComponentImage(components []rawAppObject, name string) (rawAppObject, rawAppObject, error) {
	for _, component := range components {
		var componentName string
		_ = json.Unmarshal(component["name"], &componentName) // names already validated
		if componentName != name {
			continue
		}
		for _, source := range []string{"git", "github", "gitlab", "bitbucket", "dockerfile_path"} {
			if appImageValuePresent(component[source]) {
				return nil, nil, errAppImageSpec
			}
		}
		var image rawAppObject
		if json.Unmarshal(component["image"], &image) != nil || image == nil {
			return nil, nil, errAppImageSpec
		}
		if appImageValuePresent(image["deploy_on_push"]) {
			var push struct{ Enabled bool }
			if json.Unmarshal(image["deploy_on_push"], &push) != nil || push.Enabled {
				return nil, nil, errAppImageSpec
			}
		}
		return component, image, nil
	}
	return nil, nil, errAppImageSpec
}

func sameAppImage(raw rawAppObject, want appImageSelector) bool {
	var got appImageSelector
	body, err := json.Marshal(raw)
	return err == nil && json.Unmarshal(body, &got) == nil && validExpectedImage(got) && got == want
}

// encoding/json's typed decoding accepts repeated/case-aliased keys. Refuse
// them before interpreting identity, and refuse redaction markers whose
// write-roundtrip semantics have not been qualified. Error text is fixed.
func validateAppImageJSON(body []byte) error {
	d := json.NewDecoder(bytes.NewReader(body))
	d.UseNumber()
	if err := walkAppImageJSON(d, 0, "response"); err != nil {
		return errAppImageSpec
	}
	if _, err := d.Token(); err != io.EOF {
		return errAppImageSpec
	}
	return nil
}

// Scopes cover only fields interpreted by preparation. Other JSON, including
// unknown objects with similarly named keys, remains opaque to the transformer.
var appImageGuardFields = map[string]map[string]string{
	"response":  {"app": "app"},
	"app":       {"id": "", "spec": "spec", "pending_deployment": "", "in_progress_deployment": "", "active_deployment": "active"},
	"active":    {"id": "", "phase": "", "spec": "spec"},
	"spec":      {"envs": "env", "services": "component", "workers": "component", "jobs": "component", "static_sites": "component", "functions": "component", "databases": "component"},
	"component": {"name": "", "envs": "env", "git": "", "github": "", "gitlab": "", "bitbucket": "", "dockerfile_path": "", "image": "image"},
	"image":     {"registry_type": "", "registry": "", "repository": "", "tag": "", "digest": "", "deploy_on_push": "push"},
	"push":      {"enabled": ""},
	"env":       {"type": "", "value": ""},
}

func walkAppImageJSON(d *json.Decoder, depth int, scope string) error {
	if depth > 64 {
		return errAppImageSpec
	}
	token, err := d.Token()
	if err != nil {
		return err
	}
	if value, ok := token.(string); ok {
		value = strings.ToLower(strings.TrimSpace(value))
		if len(value) >= 3 && strings.Trim(value, "*") == "" {
			return errAppImageSpec
		}
		switch value {
		case "redacted", "[redacted]", "<redacted>", "masked", "[masked]", "<masked>":
			return errAppImageSpec
		}
	}
	switch token {
	case json.Delim('{'):
		seen := make(map[string]bool)
		for d.More() {
			keyToken, err := d.Token()
			key, ok := keyToken.(string)
			if err != nil || !ok || seen[strings.ToLower(key)] {
				return errAppImageSpec
			}
			seen[strings.ToLower(key)] = true
			fields := appImageGuardFields[scope]
			child := fields[key]
			if _, exact := fields[key]; !exact {
				for canonical := range fields {
					if strings.EqualFold(canonical, key) {
						return errAppImageSpec
					}
				}
			}
			if err := walkAppImageJSON(d, depth+1, child); err != nil {
				return err
			}
		}
	case json.Delim('['):
		for d.More() {
			if err := walkAppImageJSON(d, depth+1, scope); err != nil {
				return err
			}
		}
	default:
		return nil
	}
	_, err = d.Token()
	return err
}
