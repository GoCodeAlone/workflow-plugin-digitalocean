package drivers

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strconv"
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
	// Optional immutable, nonsecret GENERAL runtime hash pin. The owning
	// guarded operation validates the complete expected pre/post spec hashes.
	EnvPin *AppImageEnvPin
	// Only the complete guarded existing-app preimage may preserve a
	// provider-returned explicit DOCR registry namespace.
	retainedNamedDOCR bool
}

type rawAppObject map[string]json.RawMessage

var errAppImageSpec = errors.New("existing app is not eligible for image-only update")

type appImageLocation struct {
	kind  string
	index int
	field string
}

type appImageSpan struct{ start, end int }
type appImageMember struct{ key, value appImageSpan }

// Offsets always refer to the original response. Only direct members of
// app.spec.services[i].image and app.spec.workers[i].image can be edited.
type appImagePositions struct {
	body      []byte
	spec      appImageSpan
	selectors map[appImageLocation]appImageMember
	envValues map[appImageEnvLocation]appImageSpan
}

// prepareAppImageSpec consumes a raw App Platform GET response. It returns only
// a copy of the desired GET spec with only image selector edits. It does not
// reconcile other desired/active fields, establish writable spec eligibility,
// or authorize a write. A future caller needs a fresh reconciled spec and writer
// serialization. The returned body can contain opaque values, so do not log it.
func prepareAppImageSpec(body []byte, req appImageUpdate) ([]byte, error) {
	return prepareAppImageSpecWithCategory(body, req, nil)
}

// The guarded plan may report only the closed phase of the existing refusal.
// Ordinary driver callers preserve their exact historical error contract.
func prepareAppImageSpecWithCategory(body []byte, req appImageUpdate, refusalCategory *string) ([]byte, error) {
	setCategory := func(category string) {
		if refusalCategory != nil {
			*refusalCategory = category
		}
	}
	setCategory("raw_app_shape")
	if len(body) > 2<<20 || !utf8.Valid(body) || strings.TrimSpace(req.AppID) == "" || strings.TrimSpace(req.ActiveID) == "" || len(req.Targets) == 0 {
		return nil, errAppImageSpec
	}
	pos, err := validateAppImageJSON(body)
	if err != nil {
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

	setCategory("component_shape")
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
	type edit struct {
		span appImageSpan
		text string
	}
	var edits []edit
	setCategory("image_selector")
	for _, target := range req.Targets {
		key := componentKey{target.Kind, target.Name}
		if (target.Kind != "services" && target.Kind != "workers") || target.Name == "" ||
			seen[key] || !validExpectedImage(target.Expected, target.Digest, req.retainedNamedDOCR) {
			return nil, errAppImageSpec
		}
		seen[key] = true
		index, currentImage, err := findAppComponentImage(desired[target.Kind], target.Name)
		if err != nil {
			return nil, err
		}
		_, activeImage, err := findAppComponentImage(active[target.Kind], target.Name)
		if err != nil || !sameAppImage(currentImage, target.Expected) || !sameAppImage(activeImage, target.Expected) {
			return nil, errAppImageSpec
		}
		field := "digest"
		if target.Expected.Tag != "" {
			field = "tag"
		}
		member, ok := pos.selectors[appImageLocation{target.Kind, index, field}]
		if !ok {
			return nil, errAppImageSpec
		}
		if field == "tag" {
			edits = append(edits, edit{member.key, `"digest"`})
		}
		// #206 validates the replacement as lowercase SHA-256, so quoting is exact.
		edits = append(edits, edit{member.value, `"` + target.Digest + `"`})
	}
	setCategory("env_pin")
	if req.EnvPin != nil {
		location, scope, category := qualifiedAppImageEnvPin(app.Spec, desired, req.Targets, *req.EnvPin)
		if category != "" {
			setCategory(category)
			return nil, errAppImageSpec
		}
		activeLocation, activeScope, category := qualifiedAppImageEnvPin(app.Active.Spec, active, req.Targets, *req.EnvPin)
		if category != "" {
			setCategory(category)
			return nil, errAppImageSpec
		}
		if location.kind != activeLocation.kind || scope != activeScope {
			setCategory("env_pin_location")
			return nil, errAppImageSpec
		}
		span, ok := pos.envValues[location]
		if !ok {
			setCategory("env_pin_span")
			return nil, errAppImageSpec
		}
		edits = append(edits, edit{span, strconv.Quote(req.EnvPin.NextSHA256)})
	}
	setCategory("edit_shape")
	slices.SortFunc(edits, func(a, b edit) int { return a.span.start - b.span.start })
	var out bytes.Buffer
	cursor := pos.spec.start
	for _, e := range edits {
		if e.span.start < cursor || e.span.end > pos.spec.end || e.span.start >= e.span.end {
			return nil, errAppImageSpec
		}
		out.Write(body[cursor:e.span.start])
		out.WriteString(e.text)
		cursor = e.span.end
	}
	out.Write(body[cursor:pos.spec.end])
	return out.Bytes(), nil
}

func appImageValuePresent(raw json.RawMessage) bool {
	raw = bytes.TrimSpace(raw)
	return len(raw) > 0 && !bytes.Equal(raw, []byte("null"))
}

func validExpectedImage(image appImageSelector, replacement string, retainedNamedDOCR bool) bool {
	// As in imageSpecFromMap, a digest must never be embedded in a tag.
	if image.RegistryType == "" || strings.Contains(image.Tag, "@") || !validImageDigest(replacement) ||
		!((strings.TrimSpace(image.Tag) != "" && image.Digest == "") || (image.Tag == "" && validImageDigest(image.Digest))) {
		return false
	}
	// Validate the immutable destination with the declarative driver's
	// registry and repository rules, including when replacing a legacy tag.
	registry := image.Registry
	if retainedNamedDOCR && image.RegistryType == "DOCR" && registry != "" {
		// The declarative create contract requires an implicit account
		// registry. A guarded update instead preserves the exact existing,
		// separately verified provider-returned named namespace. Validate
		// its syntax but never change or synthesize the raw selector.
		if image.Digest == "" || !digestImageSegmentPattern.MatchString(registry) {
			return false
		}
		registry = ""
	}
	_, err := imageSpecFromMap(map[string]any{
		"registry_type": image.RegistryType, "registry": registry,
		"repository": image.Repository, "digest": replacement,
	})
	return err == nil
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

func findAppComponentImage(components []rawAppObject, name string) (int, rawAppObject, error) {
	for i, component := range components {
		var componentName string
		_ = json.Unmarshal(component["name"], &componentName) // names already validated
		if componentName != name {
			continue
		}
		for _, source := range []string{"git", "github", "gitlab", "bitbucket", "dockerfile_path"} {
			if appImageValuePresent(component[source]) {
				return 0, nil, errAppImageSpec
			}
		}
		var image rawAppObject
		if json.Unmarshal(component["image"], &image) != nil || image == nil {
			return 0, nil, errAppImageSpec
		}
		if raw := image["deploy_on_push"]; appImageValuePresent(raw) {
			// A present object must explicitly disable automatic deployment.
			// A Go bool would also decode missing and null as false.
			var push rawAppObject
			if json.Unmarshal(raw, &push) != nil || !bytes.Equal(push["enabled"], []byte("false")) {
				return 0, nil, errAppImageSpec
			}
		}
		return i, image, nil
	}
	return 0, nil, errAppImageSpec
}

func sameAppImage(raw rawAppObject, want appImageSelector) bool {
	// An unused selector or implicit DOCR namespace must be absent. In
	// particular JSON null must never decode to an acceptable zero string.
	for field, expected := range map[string]string{
		"registry_type": want.RegistryType, "registry": want.Registry,
		"repository": want.Repository, "tag": want.Tag, "digest": want.Digest,
	} {
		value, present := raw[field]
		if expected == "" {
			if present {
				return false
			}
			continue
		}
		var got string
		if !present || json.Unmarshal(value, &got) != nil || got != expected {
			return false
		}
	}
	return true
}

// encoding/json's typed decoding accepts repeated/case-aliased keys. Refuse
// them before interpreting identity, and refuse redaction markers whose
// write-roundtrip semantics have not been qualified. Error text is fixed.
func validateAppImageJSON(body []byte) (*appImagePositions, error) {
	d := json.NewDecoder(bytes.NewReader(body))
	d.UseNumber()
	pos := &appImagePositions{body: body, selectors: make(map[appImageLocation]appImageMember), envValues: make(map[appImageEnvLocation]appImageSpan)}
	if err := pos.walk(d, nil, "response"); err != nil {
		return nil, errAppImageSpec
	}
	if _, err := d.Token(); err != io.EOF || pos.spec.end == 0 {
		return nil, errAppImageSpec
	}
	return pos, nil
}

// Scopes cover only fields interpreted by preparation. Other JSON, including
// unknown objects with similarly named keys, remains opaque to the transformer.
var appImageGuardFields = map[string]map[string]string{
	"response":  {"app": "app"},
	"app":       {"id": "identity", "spec": "spec", "pending_deployment": "", "in_progress_deployment": "", "active_deployment": "active"},
	"active":    {"id": "identity", "phase": "identity", "spec": "spec"},
	"spec":      {"envs": "env", "services": "component", "workers": "component", "jobs": "component", "static_sites": "component", "functions": "component", "databases": "component"},
	"component": {"name": "identity", "envs": "env", "git": "", "github": "", "gitlab": "", "bitbucket": "", "dockerfile_path": "", "image": "image"},
	"image":     {"registry_type": "identity", "registry": "identity", "repository": "identity", "tag": "identity", "digest": "identity", "deploy_on_push": "push"},
	"push":      {"enabled": ""},
	"env":       {"key": "identity", "scope": "identity", "type": "", "value": ""},
}

// encoding/json replaces isolated UTF-16 surrogates with U+FFFD. Verify the
// source escapes of identity strings so distinct values cannot compare equal.
// The decoder has already validated JSON escape syntax. A doubled backslash
// escapes the slash itself and cannot introduce a surrogate.
func validAppIdentityEscapes(raw []byte) bool {
	needLow := false
	for i := 0; i < len(raw); i++ {
		if raw[i] != '\\' || i+1 >= len(raw) || raw[i+1] != 'u' {
			if needLow {
				return false
			}
			if raw[i] == '\\' {
				i++
			}
			continue
		}
		if i+6 > len(raw) {
			return false
		}
		unit, err := strconv.ParseUint(string(raw[i+2:i+6]), 16, 16)
		if err != nil || needLow != (unit >= 0xdc00 && unit <= 0xdfff) {
			return false
		}
		needLow = unit >= 0xd800 && unit <= 0xdbff
		i += 5
	}
	return !needLow
}

func (pos *appImagePositions) walk(d *json.Decoder, path []any, scope string) error {
	if len(path) > 64 {
		return errAppImageSpec
	}
	before := d.InputOffset()
	token, err := d.Token()
	if err != nil {
		return err
	}
	if value, ok := token.(string); ok {
		if scope == "identity" && strings.ContainsRune(value, utf8.RuneError) && !validAppIdentityEscapes(pos.body[before:d.InputOffset()]) {
			return errAppImageSpec
		}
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
			beforeKey := int(d.InputOffset())
			keyToken, err := d.Token()
			keyEnd := int(d.InputOffset())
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
			if err := pos.walk(d, append(path, key), child); err != nil {
				return err
			}
			valueEnd := int(d.InputOffset())
			if scope == "app" && key == "spec" {
				pos.spec = pos.valueSpan(keyEnd, valueEnd)
			}
			if key == "value" && scope == "env" && len(path) == 4 && path[0] == "app" && path[1] == "spec" && path[2] == "envs" {
				if row, ok := path[3].(int); ok {
					pos.envValues[appImageEnvLocation{"", -1, row}] = pos.valueSpan(keyEnd, valueEnd)
				}
			}
			if key == "value" && scope == "env" && len(path) == 6 && path[0] == "app" && path[1] == "spec" &&
				(path[2] == "services" || path[2] == "workers") && path[4] == "envs" {
				component, ok := path[3].(int)
				row, rowOK := path[5].(int)
				if ok && rowOK {
					pos.envValues[appImageEnvLocation{path[2].(string), component, row}] = pos.valueSpan(keyEnd, valueEnd)
				}
			}
			if len(path) == 5 && path[0] == "app" && path[1] == "spec" &&
				(path[2] == "services" || path[2] == "workers") && path[4] == "image" && (key == "tag" || key == "digest") {
				index, ok := path[3].(int)
				quote := bytes.IndexByte(pos.body[beforeKey:keyEnd], '"')
				if !ok || quote < 0 {
					return errAppImageSpec
				}
				pos.selectors[appImageLocation{path[2].(string), index, key}] = appImageMember{
					key: appImageSpan{beforeKey + quote, keyEnd}, value: pos.valueSpan(keyEnd, valueEnd),
				}
			}
		}
	case json.Delim('['):
		for i := 0; d.More(); i++ {
			if err := pos.walk(d, append(path, i), scope); err != nil {
				return err
			}
		}
	default:
		return nil
	}
	_, err = d.Token()
	return err
}

func (pos *appImagePositions) valueSpan(keyEnd, end int) appImageSpan {
	// Decoder already consumed a valid member. Keep the separator and its
	// exact whitespace outside the edit, including across line breaks.
	raw := bytes.TrimLeft(pos.body[keyEnd:end], " \t\r\n:")
	return appImageSpan{end - len(raw), end}
}

// AppImageEnvPin names one existing nonsecret runtime digest. No environment
// identity, arbitrary value, new variable, or secret material is accepted.
type AppImageEnvPin struct {
	ComponentKind  string `json:"component_kind"`
	ComponentName  string `json:"component_name"`
	Key            string `json:"key"`
	ExpectedSHA256 string `json:"expected_sha256"`
	NextSHA256     string `json:"next_sha256"`
}

type appImageEnvLocation struct {
	kind           string
	component, row int
}

func validRawSHA(s string) bool {
	return validImageDigest("sha256:"+s) && s != strings.Repeat("0", 64)
}

// qualifiedAppImageEnvPin returns only closed refusal categories. The actual
// provider value and raw metadata never become diagnostic output.
func qualifiedAppImageEnvPin(spec rawAppObject, components map[string][]rawAppObject, targets []appImageTarget, pin AppImageEnvPin) (appImageEnvLocation, string, string) {
	refuse := func(category string) (appImageEnvLocation, string, string) {
		return appImageEnvLocation{}, "", category
	}
	if pin.Key == "" || len(pin.Key) > 128 || !validRawSHA(pin.ExpectedSHA256) || !validRawSHA(pin.NextSHA256) || pin.ExpectedSHA256 == pin.NextSHA256 {
		return refuse("env_pin_intent")
	}
	for i, r := range pin.Key {
		if !((r >= 'A' && r <= 'Z') || r == '_' || (i > 0 && r >= '0' && r <= '9')) {
			return refuse("env_pin_intent")
		}
	}
	matching := 0
	for _, target := range targets {
		if target.Kind == pin.ComponentKind && target.Name == pin.ComponentName {
			matching++
		}
	}
	if matching != 1 {
		return refuse("env_pin_intent")
	}
	componentIndex := -1
	for i, component := range components[pin.ComponentKind] {
		var name string
		if json.Unmarshal(component["name"], &name) != nil {
			return refuse("env_pin_shape")
		}
		if name == pin.ComponentName {
			componentIndex = i
		}
	}
	if componentIndex < 0 {
		return refuse("env_pin_location")
	}
	var match *appImageEnvLocation
	var effectiveScope string
	for _, set := range []struct {
		kind      string
		component int
		raw       json.RawMessage
	}{
		{"", -1, spec["envs"]},
		{pin.ComponentKind, componentIndex, components[pin.ComponentKind][componentIndex]["envs"]},
	} {
		if len(set.raw) == 0 {
			continue
		}
		var rows []rawAppObject
		if json.Unmarshal(set.raw, &rows) != nil || rows == nil {
			return refuse("env_pin_shape")
		}
		for i, row := range rows {
			var key string
			if json.Unmarshal(row["key"], &key) != nil || key == "" {
				return refuse("env_pin_shape")
			}
			if !strings.EqualFold(key, pin.Key) {
				continue
			}
			if key != pin.Key || match != nil {
				return refuse("env_pin_duplicate")
			}
			// The App Platform API defaults omitted type to GENERAL and
			// omitted scope to RUN_AND_BUILD_TIME. Explicit null, empty or
			// invalid values are not omission. Keep the raw fields untouched.
			typ, scope := "GENERAL", "RUN_AND_BUILD_TIME"
			if raw, present := row["type"]; present {
				typ = ""
				if json.Unmarshal(raw, &typ) != nil || typ != "GENERAL" {
					return refuse("env_pin_type")
				}
			}
			if raw, present := row["scope"]; present {
				scope = ""
				if json.Unmarshal(raw, &scope) != nil || (scope != "RUN_TIME" && scope != "RUN_AND_BUILD_TIME") {
					return refuse("env_pin_scope")
				}
			}
			var value string
			if json.Unmarshal(row["value"], &value) != nil || value != pin.ExpectedSHA256 {
				return refuse("env_pin_value")
			}
			match = &appImageEnvLocation{set.kind, set.component, i}
			effectiveScope = scope
		}
	}
	if match == nil {
		return refuse("env_pin_missing")
	}
	if match.kind == "" {
		// App-level environment is shared by executable components. An
		// image-promotion request must own every potentially affected
		// component, and none may shadow the shared pin. Jobs, static
		// sites and functions cannot be image targets in this contract.
		for _, kind := range []string{"services", "workers", "jobs", "static_sites", "functions"} {
			for index, component := range components[kind] {
				var name string
				if json.Unmarshal(component["name"], &name) != nil {
					return refuse("env_pin_shape")
				}
				count := 0
				for _, target := range targets {
					if target.Kind == kind && target.Name == name {
						count++
					}
				}
				if count != 1 {
					return refuse("env_pin_shared_scope")
				}
				if kind == pin.ComponentKind && index == componentIndex {
					continue // Already checked app+component shadowing above.
				}
				raw := component["envs"]
				if len(raw) == 0 {
					continue
				}
				var rows []rawAppObject
				if json.Unmarshal(raw, &rows) != nil || rows == nil {
					return refuse("env_pin_shape")
				}
				for _, row := range rows {
					var key string
					if json.Unmarshal(row["key"], &key) != nil || key == "" {
						return refuse("env_pin_shape")
					}
					if strings.EqualFold(key, pin.Key) {
						return refuse("env_pin_duplicate")
					}
				}
			}
		}
	}
	return *match, effectiveScope, ""
}
