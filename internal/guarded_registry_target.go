package internal

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/GoCodeAlone/workflow-plugin-digitalocean/internal/drivers"
	"github.com/digitalocean/godo"
	"golang.org/x/oauth2"
)

const (
	registryTargetVersion          = "digitalocean.guarded-registry-target.v1"
	registryTargetRefusalVersion   = "digitalocean.guarded-registry-target-refusal.v1"
	registryTargetRealm            = "https://api.digitalocean.com/v2/registry/auth"
	registryTargetCredentialExpiry = 60
	registryTargetAccept           = "application/vnd.oci.image.manifest.v1+json, application/vnd.oci.image.index.v1+json, application/vnd.docker.distribution.manifest.v2+json, application/vnd.docker.distribution.manifest.list.v2+json"
)

var registryTargetTokenPattern = regexp.MustCompile(`^[A-Za-z0-9._~+/-]+={0,2}$`)

type registryTargetFailure struct{ stage, category string }

func (e registryTargetFailure) Error() string { return errGuardedRegistry.Error() }
func (e registryTargetFailure) Unwrap() error { return errGuardedRegistry }

func refuseRegistryTarget(out io.Writer, fault registryTargetFailure) error {
	if out != nil {
		_ = writeRegistryReceipt(out, struct {
			Version  string `json:"version"`
			Stage    string `json:"stage"`
			Category string `json:"category"`
		}{registryTargetRefusalVersion, fault.stage, fault.category})
	}
	return errGuardedRegistry
}

type registryTargetObservation struct {
	Version        string `json:"version"`
	Registry       string `json:"registry"`
	Repository     string `json:"repository"`
	Tag            string `json:"tag"`
	AnchorDigest   string `json:"anchor_digest"`
	Present        bool   `json:"present"`
	ManifestDigest string `json:"manifest_digest,omitempty"`
}

// Exact named target observation is independent of inventory completeness.
// Prove authenticated access to the same repository using an independently
// known manifest digest before treating a target-specific 404 as absence.
// Never send the account token to the registry or follow an auth realm URL.
func runGuardedRegistryTarget(ctx context.Context, r guardedRegistryRequest, apiToken string, base http.RoundTripper, out io.Writer) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	client := &http.Client{Transport: base, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }, Timeout: 20 * time.Second}
	result, err := observeGuardedRegistryTarget(ctx, r, apiToken, base, client)
	if ctx.Err() != nil {
		return refuseRegistryTarget(out, registryTargetFailure{"request", "deadline"})
	}
	if err != nil {
		var fault registryTargetFailure
		if errors.As(err, &fault) {
			return refuseRegistryTarget(out, fault)
		}
		return refuseRegistryTarget(out, registryTargetFailure{"request", "wire_shape"})
	}
	return writeRegistryReceipt(out, result)
}

func registryTargetURL(r guardedRegistryRequest, reference string) string {
	return "https://" + godo.RegistryServer + "/v2/" + r.registry + "/" + r.repository + "/manifests/" + reference
}

func registryTargetGet(ctx context.Context, client *http.Client, address, authorization, accept string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, registryTargetFailure{"request", "wire_shape"}
	}
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	if accept == registryTargetAccept {
		req.Header.Set("Cache-Control", "no-cache")
	}
	// Hash the unencoded manifest bytes, never a transparent transformation.
	req.Header.Set("Accept-Encoding", "identity")
	resp, err := client.Do(req)
	if err != nil {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, registryTargetFailure{"request", "deadline"}
		}
		return nil, registryTargetFailure{"request", "transport"}
	}
	if resp == nil || resp.Body == nil {
		return nil, registryTargetFailure{"request", "wire_shape"}
	}
	return resp, nil
}

func registryTargetHTTPRefusal(status int) error {
	category := "http_status"
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden:
		category = "http_authorization"
	case http.StatusTooManyRequests:
		category = "http_rate_limited"
	}
	return registryTargetFailure{"request", category}
}

// Only one syntactically exact, verified HTTPS-origin challenge may permit
// credentials to be sent. No general challenge URL parser or URL-following.
func registryTargetChallenge(header http.Header, scope string) bool {
	values := header.Values("WWW-Authenticate")
	if len(values) != 1 || len(values[0]) > 2048 {
		return false
	}
	scheme, params, ok := strings.Cut(strings.TrimSpace(values[0]), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return false
	}
	want := map[string]string{"realm": registryTargetRealm, "service": godo.RegistryServer, "scope": scope}
	pairs := strings.Split(params, ",")
	if len(pairs) != len(want) {
		return false
	}
	for _, pair := range pairs {
		name, value, ok := strings.Cut(strings.TrimSpace(pair), "=")
		name = strings.ToLower(strings.TrimSpace(name))
		expected, known := want[name]
		if !ok || !known || strings.TrimSpace(value) != fmt.Sprintf("%q", expected) {
			return false
		}
		delete(want, name)
	}
	return len(want) == 0
}

func registryTargetCredential(ctx context.Context, r guardedRegistryRequest, apiToken string, base http.RoundTripper) (string, error) {
	// Account OAuth authority is confined to the existing fixed named SDK
	// credentials endpoint. The OCI client uses the unwrapped transport.
	request := guardedRegistryRequest{operation: "credentials", registry: r.registry, mode: "read-only", expiry: registryTargetCredentialExpiry}
	transport := &oauth2.Transport{Source: &tokenSource{token: apiToken}, Base: base}
	client := godo.NewClient(&http.Client{Transport: guardedRegistryTransport{base: transport, request: request, page: 1},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }, Timeout: 20 * time.Second})
	creds, _, err := client.Registries.DockerCredentials(ctx, r.registry, &godo.RegistryDockerCredentialsRequest{ReadWrite: false, ExpirySeconds: &request.expiry})
	if err != nil || creds == nil {
		return "", registryTargetFailure{"credentials", "unproved"}
	}
	data, ok := registryDockerConfig(creds.DockerConfigJSON)
	if !ok {
		return "", registryTargetFailure{"credentials", "unproved"}
	}
	var cfg struct {
		Auths map[string]struct {
			Auth string `json:"auth"`
		} `json:"auths"`
	}
	if json.Unmarshal(data, &cfg) != nil || cfg.Auths[godo.RegistryServer].Auth == "" {
		return "", registryTargetFailure{"credentials", "unproved"}
	}
	return "Basic " + cfg.Auths[godo.RegistryServer].Auth, nil
}

func registryTargetToken(ctx context.Context, client *http.Client, basic, scope string) (string, error) {
	query := url.Values{"service": {godo.RegistryServer}, "scope": {scope}}
	resp, err := registryTargetGet(ctx, client, registryTargetRealm+"?"+query.Encode(), basic, "application/json")
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return "", registryTargetHTTPRefusal(resp.StatusCode)
	}
	body, ok := drivers.ReadBoundedJSONObject(resp.Body, 64<<10)
	if !ok || !registryTargetJSONContent(resp.Header) || !registryTargetIdentityEncoding(resp) {
		return "", registryTargetFailure{"auth", "token_unproved"}
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(body, &obj) != nil || !registryCensusCanonicalKeys(obj, "token", "access_token", "expires_in", "issued_at", "refresh_token") {
		return "", registryTargetFailure{"auth", "token_unproved"}
	}
	for key := range obj {
		switch key {
		case "token", "access_token", "expires_in", "issued_at":
		default:
			return "", registryTargetFailure{"auth", "token_unproved"}
		}
	}
	var token string
	for _, key := range []string{"token", "access_token"} {
		if raw, exists := obj[key]; exists {
			var candidate string
			if json.Unmarshal(raw, &candidate) != nil || len(candidate) > 16384 || !registryTargetTokenPattern.MatchString(candidate) || (token != "" && token != candidate) {
				return "", registryTargetFailure{"auth", "token_unproved"}
			}
			token = candidate
		}
	}
	if raw, exists := obj["expires_in"]; exists {
		var n *int
		if json.Unmarshal(raw, &n) != nil || n == nil || *n <= 0 {
			return "", registryTargetFailure{"auth", "token_unproved"}
		}
	}
	if raw, exists := obj["issued_at"]; exists {
		var issued string
		if json.Unmarshal(raw, &issued) != nil || issued == "" {
			return "", registryTargetFailure{"auth", "token_unproved"}
		}
		if _, err := time.Parse(time.RFC3339Nano, issued); err != nil {
			return "", registryTargetFailure{"auth", "token_unproved"}
		}
	}
	if token == "" {
		return "", registryTargetFailure{"auth", "token_unproved"}
	}
	return "Bearer " + token, nil
}

func registryTargetContentType(header http.Header) string {
	values := header.Values("Content-Type")
	if len(values) != 1 {
		return ""
	}
	value, _, err := mime.ParseMediaType(values[0])
	if err != nil {
		return ""
	}
	return value
}
func registryTargetJSONContent(header http.Header) bool {
	return registryTargetContentType(header) == "application/json"
}
func registryTargetIdentityEncoding(resp *http.Response) bool {
	values := resp.Header.Values("Content-Encoding")
	return !resp.Uncompressed && (len(values) == 0 || (len(values) == 1 && strings.EqualFold(values[0], "identity")))
}

func registryTargetDescriptor(raw json.RawMessage) bool {
	var obj map[string]json.RawMessage
	var media, digest string
	var size *int64
	return json.Unmarshal(raw, &obj) == nil && obj != nil && registryCensusCanonicalKeys(obj, "mediaType", "digest", "size") &&
		json.Unmarshal(obj["mediaType"], &media) == nil && media != "" && len(media) <= 255 && !strings.ContainsAny(media, "\x00\r\n") &&
		json.Unmarshal(obj["digest"], &digest) == nil && registryDigestPattern.MatchString(digest) &&
		json.Unmarshal(obj["size"], &size) == nil && size != nil && *size >= 0
}

func registryTargetManifestShape(body []byte, media string) bool {
	var obj map[string]json.RawMessage
	var version int
	if json.Unmarshal(body, &obj) != nil || obj == nil || !registryCensusCanonicalKeys(obj, "schemaVersion", "mediaType", "config", "layers", "manifests") ||
		json.Unmarshal(obj["schemaVersion"], &version) != nil || version != 2 {
		return false
	}
	if raw, exists := obj["mediaType"]; exists {
		var declared string
		if json.Unmarshal(raw, &declared) != nil || declared != media {
			return false
		}
	}
	var descriptors []json.RawMessage
	switch media {
	case "application/vnd.oci.image.manifest.v1+json", "application/vnd.docker.distribution.manifest.v2+json":
		if _, exists := obj["manifests"]; exists {
			return false
		}
		if !registryTargetDescriptor(obj["config"]) || json.Unmarshal(obj["layers"], &descriptors) != nil || descriptors == nil {
			return false
		}
	case "application/vnd.oci.image.index.v1+json", "application/vnd.docker.distribution.manifest.list.v2+json":
		if _, exists := obj["config"]; exists {
			return false
		}
		if _, exists := obj["layers"]; exists {
			return false
		}
		if json.Unmarshal(obj["manifests"], &descriptors) != nil || len(descriptors) == 0 {
			return false
		}
	default:
		return false
	}
	for _, raw := range descriptors {
		if !registryTargetDescriptor(raw) {
			return false
		}
	}
	return true
}

func registryTargetManifest(resp *http.Response, stage, expected string) (string, error) {
	body, ok := drivers.ReadBoundedJSONObject(resp.Body, inspectBodyLimit)
	media := registryTargetContentType(resp.Header)
	if !ok || !registryTargetIdentityEncoding(resp) || len(resp.Header.Values("WWW-Authenticate")) != 0 ||
		!registryTargetManifestShape(body, media) {
		return "", registryTargetFailure{stage, "manifest_unproved"}
	}
	digest := fmt.Sprintf("sha256:%x", sha256.Sum256(body))
	values := resp.Header.Values("Docker-Content-Digest")
	if len(values) != 1 || values[0] != digest || (expected != "" && digest != expected) {
		return "", registryTargetFailure{stage, "digest_mismatch"}
	}
	return digest, nil
}

func registryTargetAbsent(resp *http.Response, tag string) bool {
	body, ok := drivers.ReadBoundedJSONObject(resp.Body, 64<<10)
	if !ok || !registryTargetJSONContent(resp.Header) || !registryTargetIdentityEncoding(resp) || len(resp.Header.Values("WWW-Authenticate")) != 0 {
		return false
	}
	var obj map[string]json.RawMessage
	var rows []json.RawMessage
	if json.Unmarshal(body, &obj) != nil || len(obj) != 1 || json.Unmarshal(obj["errors"], &rows) != nil || len(rows) != 1 {
		return false
	}
	var row map[string]json.RawMessage
	var code string
	if json.Unmarshal(rows[0], &row) != nil || !registryCensusCanonicalKeys(row, "code", "message", "detail") || json.Unmarshal(row["code"], &code) != nil || code != "MANIFEST_UNKNOWN" {
		return false
	}
	for key := range row {
		switch key {
		case "code", "message", "detail":
		default:
			return false
		}
	}
	if raw, exists := row["message"]; exists {
		var message *string
		if json.Unmarshal(raw, &message) != nil || message == nil {
			return false
		}
	}
	// Distribution uses MANIFEST_UNKNOWN for several conditions, including a
	// resolved tag whose manifest revision is missing or unacceptable media.
	// Only explicit exact unknown-tag detail is absence evidence.
	var detail map[string]json.RawMessage
	var missing string
	return json.Unmarshal(row["detail"], &detail) == nil && len(detail) == 1 &&
		json.Unmarshal(detail["Tag"], &missing) == nil && missing == tag
}

func observeGuardedRegistryTarget(ctx context.Context, r guardedRegistryRequest, apiToken string, base http.RoundTripper, client *http.Client) (registryTargetObservation, error) {
	var empty registryTargetObservation
	scope := "repository:" + r.registry + "/" + r.repository + ":pull"
	anchor := registryTargetURL(r, r.anchorDigest)
	resp, err := registryTargetGet(ctx, client, anchor, "", registryTargetAccept)
	if err != nil {
		return empty, err
	}
	challengeOK := resp.StatusCode == http.StatusUnauthorized && registryTargetChallenge(resp.Header, scope)
	closeErr := resp.Body.Close()
	if !challengeOK || closeErr != nil {
		return empty, registryTargetFailure{"challenge", "unproved"}
	}
	basic, err := registryTargetCredential(ctx, r, apiToken, base)
	if err != nil {
		return empty, err
	}
	token, err := registryTargetToken(ctx, client, basic, scope)
	if err != nil {
		return empty, err
	}
	resp, err = registryTargetGet(ctx, client, anchor, token, registryTargetAccept)
	if err != nil {
		return empty, err
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusNotFound {
			return empty, registryTargetFailure{"anchor", "manifest_unproved"}
		}
		return empty, registryTargetHTTPRefusal(resp.StatusCode)
	}
	if _, err = registryTargetManifest(resp, "anchor", r.anchorDigest); err != nil {
		return empty, err
	}
	resp, err = registryTargetGet(ctx, client, registryTargetURL(r, r.tag), token, registryTargetAccept)
	if err != nil {
		return empty, err
	}
	result := registryTargetObservation{Version: registryTargetVersion, Registry: r.registry, Repository: r.repository, Tag: r.tag, AnchorDigest: r.anchorDigest}
	switch resp.StatusCode {
	case http.StatusOK:
		result.ManifestDigest, err = registryTargetManifest(resp, "target", "")
		if err != nil {
			return empty, err
		}
		result.Present = true
	case http.StatusNotFound:
		if !registryTargetAbsent(resp, r.tag) {
			return empty, registryTargetFailure{"target", "absence_unproved"}
		}
	default:
		_ = resp.Body.Close()
		return empty, registryTargetHTTPRefusal(resp.StatusCode)
	}
	return result, nil
}
