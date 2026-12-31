package drivers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"reflect"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/GoCodeAlone/workflow/interfaces"
	"github.com/digitalocean/godo"
)

// ErrSpacesKeyCreateRefused means validation failed before any Create call.
// ErrSpacesKeyCreateUnknown means a Create call occurred or its outcome
// could not be verified. It is not an absence or deletion authorization.
var (
	ErrSpacesKeyCreateRefused = errors.New("digitalocean spaces key create: refused before send")
	ErrSpacesKeyCreateUnknown = errors.New("digitalocean spaces key create: outcome unknown")
)

type spacesKeyCreator interface {
	Create(context.Context, *godo.SpacesKeyCreateRequest) (*godo.SpacesKey, *godo.Response, error)
}

// Reuse the caller's initialized authentication transport; only the
// request/response boundary for a one-time secret is different. The SDK
// client clone is isolated so no redirect policy or debug setting changes
// the ordinary provider client. HTTP is accepted only for loopback tests.
func newSpacesCreateClient(source *godo.Client, base http.RoundTripper) spacesKeyCreator {
	if source == nil || source.HTTPClient == nil || source.BaseURL == nil {
		return nil
	}
	u := source.BaseURL
	if u.Host == "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawPath != "" || u.RawQuery != "" || u.Fragment != "" || u.ForceQuery {
		return nil
	}
	if !(u.Scheme == "https" && u.Host == "api.digitalocean.com") {
		ip := net.ParseIP(u.Hostname())
		if u.Scheme != "http" || ip == nil || !ip.IsLoopback() {
			return nil
		}
	}
	if base == nil {
		if source.HTTPClient.Transport != nil {
			return nil
		}
		base = http.DefaultTransport
	}
	client := godo.NewClient(&http.Client{
		Transport:     spacesCreateTransport{base: base, scheme: u.Scheme, host: u.Host},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Timeout:       20 * time.Second,
	})
	origin := *u
	client.BaseURL = &origin
	client.UserAgent = source.UserAgent
	return client.SpacesKeys
}

type spacesCreateTransport struct {
	base         http.RoundTripper
	scheme, host string
}

func (t spacesCreateTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.base == nil || req == nil || req.URL == nil || req.Context().Err() != nil ||
		req.Method != http.MethodPost || req.URL.Scheme != t.scheme || req.URL.Host != t.host || req.URL.User != nil ||
		(req.Host != "" && req.Host != t.host) || req.URL.Path != "/v2/spaces/keys" || req.URL.EscapedPath() != "/v2/spaces/keys" || req.URL.RawQuery != "" || req.URL.ForceQuery || req.URL.Fragment != "" {
		return nil, ErrSpacesKeyCreateUnknown
	}
	resp, err := t.base.RoundTrip(req)
	if err != nil || resp == nil || resp.Body == nil {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		return nil, ErrSpacesKeyCreateUnknown
	}
	// Status is not an absence proof. Never read/log a raw error body
	// and never return a redirect to an HTTP client that might follow it.
	if resp.StatusCode != http.StatusCreated || resp.ContentLength > ProviderWireBodyLimit {
		_ = resp.Body.Close()
		return nil, ErrSpacesKeyCreateUnknown
	}
	body, ok := ReadBoundedJSONObject(resp.Body, ProviderWireBodyLimit)
	if !ok || !validRawSpacesCreate(body) || req.Context().Err() != nil {
		return nil, ErrSpacesKeyCreateUnknown
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	resp.ContentLength = int64(len(body))
	return resp, nil
}

// Validate the exact raw authority member names before godo's case-folding
// decoder. Extra unrelated key metadata is not emitted by the driver.
// Grant entries, unlike ancillary key metadata, are exact permission scopes.
func validRawSpacesCreate(body []byte) bool {
	var outer, key map[string]json.RawMessage
	if json.Unmarshal(body, &outer) != nil || json.Unmarshal(outer["key"], &key) != nil || key == nil {
		return false
	}
	for _, name := range []string{"name", "access_key", "secret_key", "created_at"} {
		var v string
		if json.Unmarshal(key[name], &v) != nil || !validSpacesCreateString(v) {
			return false
		}
	}
	var rows []map[string]json.RawMessage
	if json.Unmarshal(key["grants"], &rows) != nil || len(rows) == 0 {
		return false
	}
	for _, row := range rows {
		if row == nil || len(row) < 1 || len(row) > 2 {
			return false
		}
		for k := range row {
			if k != "permission" && k != "bucket" {
				return false
			}
		}
		var permission string
		if json.Unmarshal(row["permission"], &permission) != nil || permission == "" {
			return false
		}
		if raw, ok := row["bucket"]; ok {
			var bucket *string
			if json.Unmarshal(raw, &bucket) != nil || bucket == nil {
				return false
			}
		}
	}
	return true
}

func validSpacesCreateString(s string) bool {
	return s != "" && utf8.ValidString(s) && !strings.ContainsRune(s, unicode.ReplacementChar) && strings.TrimSpace(s) == s && strings.IndexFunc(s, unicode.IsControl) < 0
}

// ValidSpacesKeyID accepts opaque SDK key identifiers, never path fragments.
func ValidSpacesKeyID(id string) bool {
	if len(id) == 0 || len(id) > 255 {
		return false
	}
	for _, r := range id {
		if (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			continue
		}
		return false
	}
	return true
}

// A grant is one explicit scope. Reject repeated buckets even when
// permissions differ, and mixed full-access plus bucket scopes. The
// actual provider may reorder independent scopes; compare the resulting
// exact permission set, not positional order.
func qualifiedSpacesGrantSet(grants []*godo.Grant) (map[string]godo.SpacesKeyPermission, bool) {
	if len(grants) == 0 {
		return nil, false
	}
	result := make(map[string]godo.SpacesKeyPermission, len(grants))
	for _, g := range grants {
		if g == nil {
			return nil, false
		}
		switch g.Permission {
		case godo.SpacesKeyFullAccess:
			if g.Bucket != "" || len(grants) != 1 {
				return nil, false
			}
		case godo.SpacesKeyRead, godo.SpacesKeyReadWrite:
			if len(g.Bucket) < 3 || len(g.Bucket) > 63 || !validSpacesCreateString(g.Bucket) {
				return nil, false
			}
		default:
			return nil, false
		}
		if _, exists := result[g.Bucket]; exists {
			return nil, false
		}
		result[g.Bucket] = g.Permission
	}
	return result, true
}

func qualifiedSpacesCreateRequest(spec interfaces.ResourceSpec) (*godo.SpacesKeyCreateRequest, map[string]godo.SpacesKeyPermission, bool) {
	if spec.Type != "infra.spaces_key" || !validSpacesCreateString(spec.Name) {
		return nil, nil, false
	}
	// Preserve the driver's existing explicit provider name override,
	// but refuse a malformed supplied override rather than silently falling back.
	if raw, ok := spec.Config["name"]; ok {
		name, ok := raw.(string)
		if !ok || !validSpacesCreateString(name) {
			return nil, nil, false
		}
	}
	// The raw typed RPC decoder rejects duplicate/case aliases. Here
	// validate the canonical normalized grant fields before the shared
	// request converter accepts them. Direct in-process typed grants
	// use the same semantic validation below.
	if rows, ok := spec.Config["grants"].([]any); ok {
		for _, row := range rows {
			fields, ok := row.(map[string]any)
			if !ok || len(fields) < 1 || len(fields) > 2 {
				return nil, nil, false
			}
			for k, v := range fields {
				if k != "permission" && k != "bucket" {
					return nil, nil, false
				}
				if _, ok := v.(string); !ok {
					return nil, nil, false
				}
			}
		}
	}
	req, err := spacesKeyCreateRequest(spec)
	if err != nil || req == nil || !validSpacesCreateString(req.Name) {
		return nil, nil, false
	}
	grants, ok := qualifiedSpacesGrantSet(req.Grants)
	if !ok {
		return nil, nil, false
	}
	return req, grants, true
}

func qualifiedSpacesCreateResult(key *godo.SpacesKey, name string, expected map[string]godo.SpacesKeyPermission) bool {
	if key == nil || key.Name != name || !ValidSpacesKeyID(key.AccessKey) || !validSpacesCreateString(key.SecretKey) {
		return false
	}
	created, err := time.Parse(time.RFC3339, key.CreatedAt)
	if err != nil || created.IsZero() {
		return false
	}
	grants, ok := qualifiedSpacesGrantSet(key.Grants)
	return ok && reflect.DeepEqual(grants, expected)
}
