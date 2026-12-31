package drivers

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"regexp"
	"slices"
	"strings"
)

var errGuardedAppImage = errors.New("guarded app image: unavailable or invalid evidence")

// GuardedAppPlanFailure carries closed, nonsecret refusal evidence. Its
// generic Error text never contains provider values or underlying errors.
// The owning CLI may classify the wrapped read failure; apply keeps its
// historical unknown/mutation contract.
type GuardedAppPlanFailure struct {
	Stage, Category string
	cause           error
}

func (e GuardedAppPlanFailure) Error() string { return errGuardedAppImage.Error() }
func (e GuardedAppPlanFailure) Unwrap() error { return e.cause }

var guardedAppUUID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
var guardedOpaqueValue = regexp.MustCompile(`^EV\[[0-9]+:[A-Za-z0-9+/=]+:[A-Za-z0-9+/=]+\]$`)

// GuardedAppImageIntent is provider-specific typed configuration, not an
// arbitrary spec or API request. All identifiers arrive from reviewed owner
// data; only selected existing immutable image selectors and one pre-existing
// nonsecret digest pin may change.
type GuardedAppImageIntent struct {
	AppID              string                  `json:"app_id"`
	ActiveDeploymentID string                  `json:"active_deployment_id"`
	ExpectedSpecSHA256 string                  `json:"expected_spec_sha256"`
	Targets            []GuardedAppImageTarget `json:"targets"`
	EnvPin             *AppImageEnvPin         `json:"env_pin,omitempty"`
}

type GuardedAppImageTarget struct {
	Kind           string `json:"kind"`
	Name           string `json:"name"`
	RegistryType   string `json:"registry_type"`
	Registry       string `json:"registry"`
	Repository     string `json:"repository"`
	ExpectedDigest string `json:"expected_digest"`
	NextDigest     string `json:"next_digest"`
}

type GuardedAppImagePlan struct {
	Version            string `json:"version"`
	AppID              string `json:"app_id"`
	ActiveDeploymentID string `json:"active_deployment_id"`
	IntentSHA256       string `json:"intent_sha256"`
	PreimageSHA256     string `json:"preimage_sha256"`
	PostimageSHA256    string `json:"postimage_sha256"`
}

const GuardedAppImagePlanVersion = "digitalocean.guarded-app-image-plan.v1"

// GuardedAppImageBackend is internal provider transport. The application
// update is one existing app only; callers cannot supply a URL, path, arbitrary
// request method, or raw spec. Raw response data never leaves this package as
// result or diagnostics. The owner must serialize competing writers; the DO
// API does not provide a spec compare-and-swap primitive.
type GuardedAppImageBackend interface {
	ReadApp(context.Context, string) ([]byte, error)
	ReadDeployment(context.Context, string, string) ([]byte, error)
	UpdateAppSpec(context.Context, string, []byte) error
}

func (i GuardedAppImageIntent) valid() bool {
	if !guardedAppUUID.MatchString(i.AppID) || !guardedAppUUID.MatchString(i.ActiveDeploymentID) ||
		!validRawSHA(i.ExpectedSpecSHA256) || len(i.Targets) == 0 || len(i.Targets) > 32 {
		return false
	}
	for _, t := range i.Targets {
		if (t.Kind != "services" && t.Kind != "workers") || t.Name == "" || strings.TrimSpace(t.Name) != t.Name ||
			len(t.Name) > 128 || !validImageDigest(t.ExpectedDigest) || !validImageDigest(t.NextDigest) || t.ExpectedDigest == t.NextDigest {
			return false
		}
	}
	return true
}

// The canonical hash domain is sorted UTF-8 JSON + LF, identical to the
// existing reviewed owner spec digest for the admitted integer-only subset.
// Unknown nonintegral/overflowing numbers are refused, never silently coerced.
// The raw bytes are still preserved by the existing image transformer.
func guardedAppCanonical(v any) ([]byte, error) {
	var out bytes.Buffer
	e := jsontext.NewEncoder(&out, jsontext.EscapeForHTML(false), jsontext.EscapeForJS(false))
	var write func(any) error
	write = func(value any) error {
		switch v := value.(type) {
		case nil:
			return e.WriteToken(jsontext.Null)
		case bool:
			return e.WriteToken(jsontext.Bool(v))
		case string:
			return e.WriteToken(jsontext.String(v))
		case json.Number:
			n, err := v.Int64()
			if err != nil {
				return errGuardedAppImage
			}
			return e.WriteToken(jsontext.Int(n))
		case []any:
			if e.WriteToken(jsontext.BeginArray) != nil {
				return errGuardedAppImage
			}
			for _, item := range v {
				if write(item) != nil {
					return errGuardedAppImage
				}
			}
			return e.WriteToken(jsontext.EndArray)
		case map[string]any:
			if e.WriteToken(jsontext.BeginObject) != nil {
				return errGuardedAppImage
			}
			keys := make([]string, 0, len(v))
			for k := range v {
				keys = append(keys, k)
			}
			slices.Sort(keys)
			for _, k := range keys {
				if e.WriteToken(jsontext.String(k)) != nil || write(v[k]) != nil {
					return errGuardedAppImage
				}
			}
			return e.WriteToken(jsontext.EndObject)
		default:
			return errGuardedAppImage
		}
	}
	if write(v) != nil || out.Len() == 0 || out.Len() > ProviderWireBodyLimit {
		return nil, errGuardedAppImage
	}
	return out.Bytes(), nil
}

func guardedAppObject(raw []byte) (map[string]any, error) {
	if len(raw) > ProviderWireBodyLimit || !ValidStrictJSONObject(raw) || !validAppIdentityEscapes(raw) {
		return nil, errGuardedAppImage
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var obj map[string]any
	if d.Decode(&obj) != nil || obj == nil {
		return nil, errGuardedAppImage
	}
	return obj, nil
}

func guardedAppHash(raw []byte) (string, error) {
	obj, err := guardedAppObject(raw)
	if err != nil {
		return "", err
	}
	canonical, err := guardedAppCanonical(obj)
	if err != nil {
		return "", err
	}
	h := sha256.Sum256(canonical)
	return hex.EncodeToString(h[:]), nil
}

// Do not PUT masked, plaintext, omitted or otherwise unqualified secret
// envelopes. The opaque provider value is preserved but never returned.
func guardedAppSecretEnvelopes(v any) bool {
	switch v := v.(type) {
	case []any:
		for _, item := range v {
			if !guardedAppSecretEnvelopes(item) {
				return false
			}
		}
	case map[string]any:
		if typ, ok := v["type"].(string); ok && strings.EqualFold(typ, "SECRET") {
			secret, ok := v["value"].(string)
			if !ok || typ != "SECRET" || !guardedOpaqueValue.MatchString(secret) {
				return false
			}
		}
		for k, item := range v {
			if strings.EqualFold(k, "registry_credentials") && item != nil && item != "" {
				secret, ok := item.(string)
				if !ok || k != "registry_credentials" || !guardedOpaqueValue.MatchString(secret) {
					return false
				}
			}
			if !guardedAppSecretEnvelopes(item) {
				return false
			}
		}
	}
	return true
}

func guardedRawObject(raw []byte) (rawAppObject, error) {
	if _, err := guardedAppObject(raw); err != nil {
		return nil, err
	}
	var obj rawAppObject
	if json.Unmarshal(raw, &obj) != nil || obj == nil {
		return nil, errGuardedAppImage
	}
	return obj, nil
}

func guardedRawString(raw json.RawMessage, want string) bool {
	var value string
	return json.Unmarshal(raw, &value) == nil && value == want
}

func guardedExactKeys(obj rawAppObject, keys ...string) bool {
	for k := range obj {
		for _, want := range keys {
			if strings.EqualFold(k, want) && k != want {
				return false
			}
		}
	}
	return true
}

// prepareGuardedAppImage independently reconciles the full desired spec with
// the separately fetched active deployment spec. It computes a safe nonsecret
// plan and keeps the prepared raw spec internal to the service.
func prepareGuardedAppImage(appRaw, deploymentRaw []byte, intent GuardedAppImageIntent) (GuardedAppImagePlan, []byte, error) {
	refuse := func(category string) (GuardedAppImagePlan, []byte, error) {
		return GuardedAppImagePlan{}, nil, GuardedAppPlanFailure{"projection", category, errGuardedAppImage}
	}
	if !intent.valid() {
		return GuardedAppImagePlan{}, nil, GuardedAppPlanFailure{"intent", "invalid_intent", errGuardedAppImage}
	}
	if _, err := validateAppImageJSON(appRaw); err != nil {
		return refuse("raw_app_shape")
	}
	appEnvelope, err := guardedRawObject(appRaw)
	if err != nil || !guardedExactKeys(appEnvelope, "app") {
		return refuse("raw_app_shape")
	}
	app, err := guardedRawObject(appEnvelope["app"])
	if err != nil || !guardedExactKeys(app, "id", "spec", "active_deployment", "in_progress_deployment", "pending_deployment") ||
		!guardedRawString(app["id"], intent.AppID) || appImageValuePresent(app["pending_deployment"]) || appImageValuePresent(app["in_progress_deployment"]) {
		return refuse("app_identity")
	}
	pointer, err := guardedRawObject(app["active_deployment"])
	if err != nil || !guardedExactKeys(pointer, "id", "phase", "spec") ||
		!guardedRawString(pointer["id"], intent.ActiveDeploymentID) || !guardedRawString(pointer["phase"], "ACTIVE") {
		return refuse("active_pointer")
	}
	deploymentEnvelope, err := guardedRawObject(deploymentRaw)
	if err != nil || !guardedExactKeys(deploymentEnvelope, "deployment") {
		return refuse("deployment_identity")
	}
	deployment, err := guardedRawObject(deploymentEnvelope["deployment"])
	if err != nil || !guardedExactKeys(deployment, "id", "phase", "spec") ||
		!guardedRawString(deployment["id"], intent.ActiveDeploymentID) || !guardedRawString(deployment["phase"], "ACTIVE") {
		return refuse("deployment_identity")
	}
	pre, err := guardedAppHash(app["spec"])
	active, activeErr := guardedAppHash(deployment["spec"])
	if err != nil || activeErr != nil || pre != intent.ExpectedSpecSHA256 || active != pre {
		return refuse("preimage_digest")
	}
	if raw, present := pointer["spec"]; present {
		observed, err := guardedAppHash(raw)
		if err != nil || observed != pre {
			return refuse("pointer_digest")
		}
	}
	return transformGuardedAppImagePreimage(app["spec"], deployment["spec"], intent, pre)
}

// transformGuardedAppImagePreimage is a pure transform of already validated
// raw preimage bytes. Its local envelope is only input to the existing image
// transformer, never an asserted provider observation. Reconciliation may
// use the exact historical spec as both inputs after independently proving
// its digest and predecessor identity; it never reconstructs prior names.
func transformGuardedAppImagePreimage(desiredRaw, corroboratingRaw json.RawMessage, intent GuardedAppImageIntent, pre string) (GuardedAppImagePlan, []byte, error) {
	refuse := func(category string) (GuardedAppImagePlan, []byte, error) {
		return GuardedAppImagePlan{}, nil, GuardedAppPlanFailure{"projection", category, errGuardedAppImage}
	}
	obj, err := guardedAppObject(desiredRaw)
	if err != nil || !guardedAppSecretEnvelopes(obj) {
		return refuse("secret_envelope")
	}
	// The exact raw desired and independently verified active spec bytes are
	// retained in the transformer input, not round-tripped through typed SDK
	// structs that omit unknown extensions or change opaque values.
	wrapper := []byte(`{"app":{"id":"` + intent.AppID + `","spec":` +
		string(desiredRaw) + `,"active_deployment":{"id":"` + intent.ActiveDeploymentID + `","phase":"ACTIVE","spec":` +
		string(corroboratingRaw) + `}}}`)
	request := appImageUpdate{AppID: intent.AppID, ActiveID: intent.ActiveDeploymentID, EnvPin: intent.EnvPin, retainedNamedDOCR: true}
	for _, t := range intent.Targets {
		request.Targets = append(request.Targets, appImageTarget{Kind: t.Kind, Name: t.Name,
			Expected: appImageSelector{RegistryType: t.RegistryType, Registry: t.Registry, Repository: t.Repository, Digest: t.ExpectedDigest},
			Digest:   t.NextDigest})
	}
	var transformCategory string
	prepared, err := prepareAppImageSpecWithCategory(wrapper, request, &transformCategory)
	if err != nil {
		return refuse(transformCategory)
	}
	post, err := guardedAppHash(prepared)
	if err != nil || pre == post {
		return refuse("postimage_digest")
	}
	rawIntent, err := json.Marshal(intent)
	if err != nil {
		return refuse("postimage_digest")
	}
	intentSHA, err := guardedAppHash(rawIntent)
	if err != nil {
		return refuse("postimage_digest")
	}
	return GuardedAppImagePlan{GuardedAppImagePlanVersion, intent.AppID, intent.ActiveDeploymentID, intentSHA, pre, post}, prepared, nil
}

func readGuardedAppImage(ctx context.Context, backend GuardedAppImageBackend, intent GuardedAppImageIntent) (GuardedAppImagePlan, []byte, error) {
	if ctx == nil || ctx.Err() != nil || backend == nil || !intent.valid() {
		return GuardedAppImagePlan{}, nil, GuardedAppPlanFailure{"intent", "invalid_intent", errGuardedAppImage}
	}
	app, err := backend.ReadApp(ctx, intent.AppID)
	if err != nil {
		return GuardedAppImagePlan{}, nil, GuardedAppPlanFailure{"app_read", "", err}
	}
	deployment, err := backend.ReadDeployment(ctx, intent.AppID, intent.ActiveDeploymentID)
	if err != nil || ctx.Err() != nil {
		if err == nil {
			err = ctx.Err()
		}
		return GuardedAppImagePlan{}, nil, GuardedAppPlanFailure{"deployment_read", "", err}
	}
	return prepareGuardedAppImage(app, deployment, intent)
}

func PlanGuardedAppImage(ctx context.Context, backend GuardedAppImageBackend, intent GuardedAppImageIntent) (GuardedAppImagePlan, error) {
	plan, _, err := readGuardedAppImage(ctx, backend, intent)
	return plan, err
}

// Apply prepares again immediately before the only permitted PUT. A transport
// error/malformed acknowledgment is unknown, never a retry or confirmation.
// The existing owner approval and serialization must span this invocation.
// The caller separately obtains the final healthy deployment and census.
func ApplyGuardedAppImage(ctx context.Context, backend GuardedAppImageBackend, intent GuardedAppImageIntent, reviewed GuardedAppImagePlan) error {
	plan, prepared, err := readGuardedAppImage(ctx, backend, intent)
	if err != nil || plan != reviewed || ctx.Err() != nil {
		return errGuardedAppImage
	}
	// Final exact GET bracket: no provider mutation if either source changed
	// while independently reading the active deployment.
	bracket, next, err := readGuardedAppImage(ctx, backend, intent)
	if err != nil || bracket != plan || !bytes.Equal(next, prepared) || ctx.Err() != nil {
		return errGuardedAppImage
	}
	if err := backend.UpdateAppSpec(ctx, intent.AppID, prepared); err != nil || ctx.Err() != nil {
		return errors.New("guarded app image: update outcome unknown")
	}
	return nil
}
