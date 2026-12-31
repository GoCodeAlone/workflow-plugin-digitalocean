package internal

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"reflect"
	"strings"
	"sync/atomic"
	"time"

	"github.com/GoCodeAlone/workflow-plugin-digitalocean/internal/drivers"
	"github.com/digitalocean/godo"
	"golang.org/x/oauth2"
)

var errGuardedAppCLI = errors.New("digitalocean app-image: invalid or unavailable operation")
var errGuardedAppUnknown = errors.New("digitalocean app-image: update outcome unconfirmed")

// Guarded App commands use the same registered CLI entry and provider SDK as
// inspect. No raw provider response or credential enters stdout.
func RunGuardedAppCLI(ctx context.Context, args []string, token string, out io.Writer) error {
	if token == "" || strings.TrimSpace(token) != token {
		if len(args) > 0 && (args[0] == "observe" || args[0] == "observe-lineage" || args[0] == "reconcile") {
			return refuseGuardedAppObservation(out, "invocation", "credential_unavailable")
		}
		if len(args) > 0 && args[0] == "plan" {
			return refuseGuardedAppPlan(out, "invocation", "credential_unavailable")
		}
		return errGuardedAppCLI
	}
	return runGuardedAppCLI(ctx, args, &oauth2.Transport{Source: &tokenSource{token: token}, Base: http.DefaultTransport}, out)
}

func readGuardedAppCLIFile(path string, target any) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	info, statErr := f.Stat()
	if statErr != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > 64<<10 {
		_ = f.Close()
		return false
	}
	raw, err := io.ReadAll(io.LimitReader(f, (64<<10)+1))
	closeErr := f.Close()
	if err != nil || closeErr != nil || int64(len(raw)) != info.Size() || !drivers.ValidStrictJSONObject(raw) {
		return false
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if d.Decode(target) != nil || d.Decode(new(any)) != io.EOF {
		return false
	}
	// DecodeStrict's normal field resolution is case-insensitive. Require
	// exact typed field names throughout and no extra optional null values.
	typed, err := json.Marshal(target)
	if err != nil {
		return false
	}
	var got, want any
	a, b := json.NewDecoder(bytes.NewReader(raw)), json.NewDecoder(bytes.NewReader(typed))
	a.UseNumber()
	b.UseNumber()
	return a.Decode(&got) == nil && b.Decode(&want) == nil && reflect.DeepEqual(got, want)
}

func runGuardedAppCLI(parent context.Context, args []string, transport http.RoundTripper, out io.Writer) error {
	isPlan := len(args) > 0 && args[0] == "plan"
	isObservation := len(args) > 0 && (args[0] == "observe" || args[0] == "observe-lineage" || args[0] == "reconcile")
	refuseInvocation := func(category string) error {
		if isPlan {
			return refuseGuardedAppPlan(out, "invocation", category)
		}
		if isObservation {
			return refuseGuardedAppObservation(out, "invocation", category)
		}
		return errGuardedAppCLI
	}
	if parent == nil || parent.Err() != nil || transport == nil || out == nil || len(args) < 3 {
		return refuseInvocation("invalid_arguments")
	}
	if args[0] == "observe" || args[0] == "observe-lineage" {
		return runGuardedAppObserve(parent, args[1:], transport, out, args[0] == "observe-lineage")
	}
	if args[0] == "reconcile" {
		return runGuardedAppReconcile(parent, args[1:], transport, out)
	}
	if args[1] != "--intent" ||
		(args[0] != "plan" && args[0] != "apply") ||
		(args[0] == "plan" && len(args) != 3) ||
		(args[0] == "apply" && (len(args) != 5 || args[3] != "--review")) {
		return refuseInvocation("invalid_arguments")
	}
	var intent drivers.GuardedAppImageIntent
	if !readGuardedAppCLIFile(args[2], &intent) {
		return refuseInvocation("intent_file")
	}
	if !validGuardedAppCLIUUID(intent.AppID) || !validGuardedAppCLIUUID(intent.ActiveDeploymentID) {
		if isPlan {
			return refuseGuardedAppPlan(out, "intent", "invalid_intent")
		}
		return errGuardedAppCLI
	}
	var reviewed drivers.GuardedAppImagePlan
	if args[0] == "apply" && !readGuardedAppCLIFile(args[4], &reviewed) {
		return errGuardedAppCLI
	}
	ctx, cancel := context.WithTimeout(parent, 60*time.Second)
	defer cancel()
	appPath := "/v2/apps/" + intent.AppID
	deploymentPath := appPath + "/deployments/" + intent.ActiveDeploymentID
	guard := &guardedAppTransport{base: transport, appPath: appPath, deploymentPath: deploymentPath, allowPut: args[0] == "apply"}
	client := godo.NewClient(&http.Client{Transport: guard, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }, Timeout: 20 * time.Second})
	backend := &guardedAppBackend{client: client, appID: intent.AppID, deploymentID: intent.ActiveDeploymentID}
	var result any
	if args[0] == "plan" {
		plan, err := drivers.PlanGuardedAppImage(ctx, backend, intent)
		if err != nil {
			return guardedAppPlanRefusal(out, err)
		}
		return emitGuardedAppPlanResult(ctx, out, plan)
	} else {
		if err := drivers.ApplyGuardedAppImage(ctx, backend, intent, reviewed); err != nil {
			if guard.putAttempted.Load() {
				return errGuardedAppUnknown
			}
			return errGuardedAppCLI
		}
		result = struct {
			Disposition string                      `json:"disposition"`
			Plan        drivers.GuardedAppImagePlan `json:"plan"`
		}{"acknowledged", reviewed}
	}
	return emitGuardedAppCLIResult(ctx, guard, out, result)
}

// The plan command is read-only. Only closed labels, never raw provider
// responses, paths or underlying errors, may cross this diagnostic boundary.
type guardedAppPlanRefusalEnvelope struct {
	Version  string `json:"version"`
	Stage    string `json:"stage"`
	Category string `json:"category"`
}

func refuseGuardedAppPlan(out io.Writer, stage, category string) error {
	if out != nil {
		raw, err := json.Marshal(guardedAppPlanRefusalEnvelope{"digitalocean.guarded-app-image-plan-refusal.v1", stage, category})
		if err == nil {
			_, _ = out.Write(append(raw, '\n'))
		}
	}
	return errGuardedAppCLI
}

func guardedAppPlanRefusal(out io.Writer, err error) error {
	var failure drivers.GuardedAppPlanFailure
	if errors.As(err, &failure) {
		switch failure.Stage {
		case "intent":
			if failure.Category == "invalid_intent" {
				return refuseGuardedAppPlan(out, "intent", "invalid_intent")
			}
		case "app_read", "deployment_read":
			return refuseGuardedAppPlan(out, failure.Stage, guardedReadCategory(err))
		case "projection":
			switch failure.Category {
			case "raw_app_shape", "app_identity", "active_pointer", "deployment_identity", "preimage_digest", "pointer_digest", "secret_envelope", "component_shape", "image_selector", "env_pin", "env_pin_intent", "env_pin_shape", "env_pin_type", "env_pin_scope", "env_pin_value", "env_pin_missing", "env_pin_duplicate", "env_pin_location", "env_pin_span", "env_pin_shared_scope", "edit_shape", "postimage_digest":
				return refuseGuardedAppPlan(out, "projection", failure.Category)
			}
		}
	}
	return refuseGuardedAppPlan(out, "projection", "projection_unproved")
}

func emitGuardedAppPlanResult(ctx context.Context, out io.Writer, result drivers.GuardedAppImagePlan) error {
	if ctx.Err() != nil {
		return refuseGuardedAppPlan(out, "output", "deadline")
	}
	raw, err := json.Marshal(result)
	if err != nil || len(raw) >= 64<<10 {
		return refuseGuardedAppPlan(out, "output", "wire_shape")
	}
	raw = append(raw, '\n')
	n, err := out.Write(raw)
	if err != nil || n != len(raw) || ctx.Err() != nil {
		// A partially written receipt cannot be repaired by writing a second
		// envelope. The command still exits nonzero.
		return errGuardedAppCLI
	}
	return nil
}

// Any loss of a complete result after the one permitted PUT was attempted
// is unknown. A caller must independently read back, not replay.
func emitGuardedAppCLIResult(ctx context.Context, guard *guardedAppTransport, out io.Writer, result any) error {
	refuse := func() error {
		if guard.putAttempted.Load() {
			return errGuardedAppUnknown
		}
		return errGuardedAppCLI
	}
	if ctx.Err() != nil {
		return refuse()
	}
	raw, err := json.Marshal(result)
	if err != nil || len(raw) >= 64<<10 {
		return refuse()
	}
	raw = append(raw, '\n')
	n, err := out.Write(raw)
	if err != nil || n != len(raw) || ctx.Err() != nil {
		return refuse()
	}
	return nil
}

func validGuardedAppCLIUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i, r := range s {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if r != '-' {
				return false
			}
		} else if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f')) {
			return false
		}
	}
	return true
}

// Read diagnostics carry a fixed internal category only. The public error
// text remains generic; the observation command can emit a separate typed
// refusal on stdout while retaining its nonzero exit status.
type guardedAppReadFailure string

const (
	guardedReadScope     guardedAppReadFailure = "request_scope"
	guardedReadTransport guardedAppReadFailure = "transport"
	guardedReadStatus    guardedAppReadFailure = "http_status"
	guardedReadAuth      guardedAppReadFailure = "http_authorization"
	guardedReadRate      guardedAppReadFailure = "http_rate_limited"
	guardedReadWire      guardedAppReadFailure = "wire_shape"
	guardedReadUnknown   guardedAppReadFailure = "request_unproved"
)

func (e guardedAppReadFailure) Error() string { return errGuardedAppCLI.Error() }
func (e guardedAppReadFailure) Unwrap() error { return errGuardedAppCLI }

func guardedReadCategory(err error) string {
	var e guardedAppReadFailure
	if errors.As(err, &e) {
		switch e {
		case guardedReadScope, guardedReadTransport, guardedReadStatus, guardedReadAuth, guardedReadRate, guardedReadWire, guardedReadUnknown:
			return string(e)
		}
	}
	return string(guardedReadUnknown)
}

func guardedProjectionCategory(err error) string {
	var e drivers.GuardedAppProjectionError
	if errors.As(err, &e) {
		switch e {
		case drivers.GuardedProjectionAppIdentity, drivers.GuardedProjectionDesiredSpec, drivers.GuardedProjectionActiveDeployment,
			drivers.GuardedProjectionOtherDeployments, drivers.GuardedProjectionHealth, drivers.GuardedProjectionInstances,
			drivers.GuardedProjectionActivePointerUnavailable, drivers.GuardedProjectionReconciliation:
			return string(e)
		}
	}
	return "projection_unproved"
}

type guardedAppObserveStage string

type guardedAppObservationRefusal struct {
	Version  string                 `json:"version"`
	Stage    guardedAppObserveStage `json:"stage"`
	Category string                 `json:"category"`
}

func refuseGuardedAppObservation(out io.Writer, stage guardedAppObserveStage, category string) error {
	// All callers supply closed literals or the closed category projections.
	// Do not write underlying errors, provider response bytes, IDs or URLs.
	if out != nil {
		raw, err := json.Marshal(guardedAppObservationRefusal{"digitalocean.guarded-app-observation-refusal.v1", stage, category})
		if err == nil {
			_, _ = out.Write(append(raw, '\n'))
		}
	}
	return errGuardedAppCLI
}

type guardedAppTransport struct {
	base                                            http.RoundTripper
	appPath, deploymentPath, selectedDeploymentPath string
	allowCensus                                     bool
	allowPut                                        bool
	putAttempted                                    atomic.Bool
}

func (t *guardedAppTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req == nil || req.URL == nil || req.URL.Scheme != "https" || req.URL.Host != "api.digitalocean.com" ||
		req.URL.User != nil || req.URL.RawQuery != "" || req.URL.RawPath != "" ||
		(req.URL.Path != t.appPath && req.URL.Path != t.deploymentPath && req.URL.Path != t.selectedDeploymentPath &&
			!(t.allowCensus && (req.URL.Path == t.appPath+"/health" || req.URL.Path == t.appPath+"/instances"))) {
		return nil, guardedReadScope
	}
	if req.Method == http.MethodPut {
		if !t.allowPut || req.URL.Path != t.appPath || !t.putAttempted.CompareAndSwap(false, true) {
			return nil, guardedReadScope
		}
	} else if req.Method != http.MethodGet {
		return nil, guardedReadScope
	}
	resp, err := t.base.RoundTrip(req)
	if err != nil || resp == nil || resp.Body == nil {
		return nil, guardedReadTransport
	}
	raw, ok := drivers.ReadBoundedJSONObject(resp.Body, drivers.ProviderWireBodyLimit)
	if resp.StatusCode != http.StatusOK {
		switch resp.StatusCode {
		case http.StatusUnauthorized, http.StatusForbidden:
			return nil, guardedReadAuth
		case http.StatusTooManyRequests:
			return nil, guardedReadRate
		default:
			return nil, guardedReadStatus
		}
	}
	if !ok {
		return nil, guardedReadWire
	}
	resp.Body = io.NopCloser(bytes.NewReader(raw))
	return resp, nil
}

type guardedAppBackend struct {
	client              *godo.Client
	appID, deploymentID string
}

func (b *guardedAppBackend) raw(ctx context.Context, method, path string, body any) ([]byte, error) {
	req, err := b.client.NewRequest(ctx, method, path, body)
	if err != nil {
		return nil, errGuardedAppCLI
	}
	var out json.RawMessage
	resp, err := b.client.Do(ctx, req, &out)
	if err != nil {
		var fault guardedAppReadFailure
		if errors.As(err, &fault) {
			return nil, fault
		}
		return nil, guardedReadUnknown
	}
	if resp == nil || resp.StatusCode != http.StatusOK || !drivers.ValidStrictJSONObject(out) {
		return nil, guardedReadWire
	}
	return out, nil
}
func (b *guardedAppBackend) ReadApp(ctx context.Context, id string) ([]byte, error) {
	if id != b.appID {
		return nil, errGuardedAppCLI
	}
	return b.raw(ctx, http.MethodGet, "/v2/apps/"+id, nil)
}
func (b *guardedAppBackend) ReadDeployment(ctx context.Context, id, dep string) ([]byte, error) {
	if id != b.appID || dep != b.deploymentID {
		return nil, errGuardedAppCLI
	}
	return b.raw(ctx, http.MethodGet, "/v2/apps/"+id+"/deployments/"+dep, nil)
}
func (b *guardedAppBackend) UpdateAppSpec(ctx context.Context, id string, spec []byte) error {
	if id != b.appID || !drivers.ValidStrictJSONObject(spec) {
		return errGuardedAppCLI
	}
	// godo.NewRequest/Do owns the provider transport. RawMessage preserves
	// unknown AppSpec fields unlike the SDK AppSpec struct representation.
	raw, err := b.raw(ctx, http.MethodPut, "/v2/apps/"+id, struct {
		Spec json.RawMessage `json:"spec"`
	}{spec})
	if err != nil {
		return errGuardedAppCLI
	}
	return drivers.ConfirmGuardedAppDesiredSpec(raw, id, spec)
}

func runGuardedAppObserve(parent context.Context, args []string, base http.RoundTripper, out io.Writer, lineage bool) error {
	if len(args) != 2 && len(args) != 4 {
		return refuseGuardedAppObservation(out, "invocation", "invalid_arguments")
	}
	if args[0] != "--app" || !validGuardedAppCLIUUID(args[1]) {
		return refuseGuardedAppObservation(out, "invocation", "invalid_arguments")
	}
	appID := args[1]
	selectedID := ""
	if len(args) == 4 {
		if args[2] != "--deployment" || !validGuardedAppCLIUUID(args[3]) {
			return refuseGuardedAppObservation(out, "invocation", "invalid_arguments")
		}
		selectedID = args[3]
	}
	return runGuardedAppRead(parent, appID, selectedID, base, out, lineage, nil)
}

func runGuardedAppReconcile(parent context.Context, args []string, base http.RoundTripper, out io.Writer) error {
	if len(args) != 2 || args[0] != "--intent" {
		return refuseGuardedAppObservation(out, "invocation", "invalid_arguments")
	}
	var intent drivers.GuardedAppImageIntent
	if !readGuardedAppCLIFile(args[1], &intent) {
		return refuseGuardedAppObservation(out, "invocation", "intent_file")
	}
	if !validGuardedAppCLIUUID(intent.AppID) || !validGuardedAppCLIUUID(intent.ActiveDeploymentID) {
		return refuseGuardedAppObservation(out, "invocation", "invalid_arguments")
	}
	return runGuardedAppRead(parent, intent.AppID, intent.ActiveDeploymentID, base, out, false, &intent)
}

// All observation modes share the exact bounded GET-only transport and
// app pointer bracket. Reconcile derives a pure historical transform, not a
// mutation acknowledgement, and never calls the apply path.
func runGuardedAppRead(parent context.Context, appID, selectedID string, base http.RoundTripper, out io.Writer, lineage bool, intent *drivers.GuardedAppImageIntent) error {
	ctx, cancel := context.WithTimeout(parent, 60*time.Second)
	defer cancel()
	appPath := "/v2/apps/" + appID
	guard := &guardedAppTransport{base: base, appPath: appPath, allowCensus: true}
	if selectedID != "" {
		guard.selectedDeploymentPath = appPath + "/deployments/" + selectedID
	}
	client := godo.NewClient(&http.Client{Transport: guard, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }, Timeout: 20 * time.Second})
	b := &guardedAppBackend{client: client, appID: appID}
	app, err := b.ReadApp(ctx, appID)
	if err != nil {
		return refuseGuardedAppObservation(out, "app_read", guardedReadCategory(err))
	}
	activeID, err := drivers.GuardedAppActiveDeploymentID(app, appID)
	if err != nil {
		return refuseGuardedAppObservation(out, "active_id", guardedProjectionCategory(err))
	}
	if !validGuardedAppCLIUUID(activeID) {
		return refuseGuardedAppObservation(out, "active_id", "app_identity")
	}
	guard.deploymentPath = appPath + "/deployments/" + activeID
	b.deploymentID = activeID
	active, err := b.ReadDeployment(ctx, appID, activeID)
	if err != nil {
		return refuseGuardedAppObservation(out, "active_deployment", guardedReadCategory(err))
	}
	var selected []byte
	if selectedID != "" {
		if selectedID == activeID {
			selected = active
		} else {
			selected, err = b.raw(ctx, http.MethodGet, guard.selectedDeploymentPath, nil)
			if err != nil {
				return refuseGuardedAppObservation(out, "selected_deployment", guardedReadCategory(err))
			}
		}
	}
	health, err := b.raw(ctx, http.MethodGet, appPath+"/health", nil)
	if err != nil {
		return refuseGuardedAppObservation(out, "health_read", guardedReadCategory(err))
	}
	instances, err := b.raw(ctx, http.MethodGet, appPath+"/instances", nil)
	if err != nil {
		return refuseGuardedAppObservation(out, "instances_read", guardedReadCategory(err))
	}
	// Bracket the non-atomic census with a second exact app/active pointer
	// observation. The caller still repeats the complete paired census for
	// eligibility and termination proof.
	finalApp, err := b.ReadApp(ctx, appID)
	if err != nil {
		return refuseGuardedAppObservation(out, "app_reread", guardedReadCategory(err))
	}
	project := func(raw []byte) (any, error) {
		if intent != nil {
			return drivers.ProjectGuardedAppImageReconciliation(raw, active, selected, health, instances, *intent)
		}
		if lineage {
			return drivers.ProjectGuardedAppLineageObservation(raw, active, selected, health, instances, appID, selectedID)
		}
		return drivers.ProjectGuardedAppObservation(raw, active, selected, health, instances, appID, selectedID)
	}
	observed, err := project(app)
	if err != nil {
		return refuseGuardedAppObservation(out, "first_projection", guardedProjectionCategory(err))
	}
	finalObserved, err := project(finalApp)
	if err != nil {
		return refuseGuardedAppObservation(out, "second_projection", guardedProjectionCategory(err))
	}
	if ctx.Err() != nil {
		return refuseGuardedAppObservation(out, "census_drift", "deadline")
	}
	if !reflect.DeepEqual(observed, finalObserved) {
		return refuseGuardedAppObservation(out, "census_drift", "observation_changed")
	}
	raw, err := json.Marshal(observed)
	if err != nil || len(raw) > drivers.ProviderWireBodyLimit {
		return refuseGuardedAppObservation(out, "projection_output", "wire_shape")
	}
	raw = append(raw, '\n')
	n, err := out.Write(raw)
	if err != nil || n != len(raw) {
		return errGuardedAppCLI
	}
	return nil
}
