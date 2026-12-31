package internal

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type registryTestTransport func(*http.Request) (*http.Response, error)

func (f registryTestTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func registryTestResponse(req *http.Request, status int, body string) *http.Response {
	return &http.Response{Request: req, StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
}

func TestGuardedRegistryNamedCredentialSink(t *testing.T) {
	if !registryPrivateSinkSupported {
		t.Skip("Linux/macOS private owner/mode sink only")
	}
	for _, mode := range []string{"read-only", "read-write"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.Chmod(dir, 0700); err != nil {
				t.Fatal(err)
			}
			r, ok := parseGuardedRegistryArgs([]string{"credentials", "--registry", "sample-registry",
				"--mode", mode, "--expiry-seconds", "900", "--docker-config-dir", dir})
			if !ok {
				t.Fatal("valid arguments refused")
			}
			secret := base64.StdEncoding.EncodeToString([]byte("fixture-user:fixture-secret"))
			config := `{"auths":{"registry.digitalocean.com":{"auth":"` + secret + `"}}}`
			calls := 0
			transport := registryTestTransport(func(req *http.Request) (*http.Response, error) {
				calls++
				if req.Method != http.MethodGet || req.URL.Path != "/v2/registries/sample-registry/docker-credentials" ||
					req.URL.Query().Get("expiry_seconds") != "900" ||
					(req.URL.Query().Get("read_write") == "true") != (mode == "read-write") {
					t.Fatal("wrong named credential request")
				}
				return registryTestResponse(req, 200, config), nil
			})
			var out bytes.Buffer
			if err := runGuardedRegistry(context.Background(), r, transport, &out); err != nil {
				t.Fatal(err)
			}
			var receipt registryCredentialReceipt
			if json.Unmarshal(out.Bytes(), &receipt) != nil || receipt.Registry != "sample-registry" ||
				receipt.Mode != mode || receipt.ExpirySeconds != 900 || !receipt.ConfigWritten ||
				strings.Contains(out.String(), secret) || strings.Contains(out.String(), "fixture-secret") || calls != 1 {
				t.Fatal("invalid redacted receipt")
			}
			path := filepath.Join(dir, "config.json")
			info, err := os.Stat(path)
			if err != nil || info.Mode().Perm() != 0600 {
				t.Fatal("private config mode not retained")
			}
			data, err := os.ReadFile(path)
			if err != nil || string(data) != config {
				t.Fatal("exact single-host config not written")
			}
			out.Reset()
			if runGuardedRegistry(context.Background(), r, transport, &out) == nil || calls != 1 || out.Len() != 0 {
				t.Fatal("existing sink was not refused before credential request")
			}
			after, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(data, after) {
				t.Fatal("existing private config modified")
			}
		})
	}
}

func TestGuardedRegistryCredentialRefusals(t *testing.T) {
	if !registryPrivateSinkSupported {
		t.Skip("Linux/macOS private owner/mode sink only")
	}
	auth := base64.StdEncoding.EncodeToString([]byte("fixture-user:fixture-secret"))
	good := `{"auths":{"registry.digitalocean.com":{"auth":"` + auth + `"}}}`
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"redirect", 302, good},
		{"denied", 403, `{"message":"fixture-secret"}`},
		{"extra-host", 200, `{"auths":{"registry.digitalocean.com":{"auth":"` + auth + `"},"foreign":{"auth":"` + auth + `"}}}`},
		{"helper", 200, `{"auths":{"registry.digitalocean.com":{"auth":"` + auth + `"}},"credsStore":"foreign"}`},
		{"duplicate", 200, `{"auths":{"registry.digitalocean.com":{"auth":"` + auth + `","AUTH":"bad"}}}`},
		{"trailing", 200, good + "{}"},
		{"oversized", 200, good + strings.Repeat(" ", inspectBodyLimit)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.Chmod(dir, 0700); err != nil {
				t.Fatal(err)
			}
			r := guardedRegistryRequest{operation: "credentials", registry: "sample-registry", mode: "read-only", expiry: 900, configDir: dir}
			var out bytes.Buffer
			calls := 0
			err := runGuardedRegistry(context.Background(), r, registryTestTransport(func(req *http.Request) (*http.Response, error) {
				calls++
				return registryTestResponse(req, tc.status, tc.body), nil
			}), &out)
			if err != errGuardedRegistry || out.Len() != 0 || calls != 1 {
				t.Fatal("invalid credential response not refused")
			}
			data, err := os.ReadFile(filepath.Join(dir, "config.json"))
			if err != nil || len(data) != 0 {
				t.Fatal("invalid provider credential was retained")
			}
		})
	}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0755); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	r := guardedRegistryRequest{operation: "credentials", registry: "sample-registry", mode: "read-only", expiry: 900, configDir: dir}
	if runGuardedRegistry(context.Background(), r, registryTestTransport(func(*http.Request) (*http.Response, error) {
		t.Fatal("nonprivate destination reached provider")
		return nil, nil
	}), &out) == nil {
		t.Fatal("nonprivate destination accepted")
	}
}

func TestGuardedRegistryCompleteNamedTagCensus(t *testing.T) {
	digest := "sha256:" + strings.Repeat("a", 64)
	row := `{"registry_name":"sample-registry","repository":"sample-repo","tag":"wanted","manifest_digest":"` + digest + `"}`
	foreign := strings.Replace(row, "sample-registry", "foreign-registry", 1)
	other := strings.Replace(row, "wanted", "other", 1)
	for _, tc := range []struct {
		name           string
		status         int
		body           string
		valid, present bool
		total          int
	}{
		{"present", 200, `{"tags":[` + row + `,` + other + `],"meta":{"total":2}}`, true, true, 2},
		{"absent", 200, `{"tags":[` + other + `],"meta":{"total":1}}`, true, false, 1},
		{"empty-explicit", 200, `{"tags":[],"meta":{"total":0}}`, true, false, 0},
		{"missing-total", 200, `{"tags":[],"meta":{}}`, false, false, 0},
		{"null-list", 200, `{"tags":null,"meta":{"total":0}}`, false, false, 0},
		{"missing-list", 200, `{"meta":{"total":0}}`, false, false, 0},
		{"partial", 200, `{"tags":[` + row + `],"meta":{"total":2}}`, false, false, 0},
		{"next-page", 200, `{"tags":[` + row + `],"meta":{"total":1},"links":{"pages":{"next":"https://api.digitalocean.com/next"}}}`, false, false, 0},
		{"matched-first-last", 200, `{"tags":[],"meta":{"total":0},"links":{"pages":{"first":"https://api.digitalocean.com/v2/registries/sample-registry/repositories/sample-repo/tags?page=1&per_page=200","last":"https://api.digitalocean.com/v2/registries/sample-registry/repositories/sample-repo/tags?per_page=200&page=1"}}}`, true, false, 0},
		{"contradictory-last", 200, `{"tags":[],"meta":{"total":0},"links":{"pages":{"last":"https://api.digitalocean.com/v2/registries/sample-registry/repositories/sample-repo/tags?page=2&per_page=200"}}}`, false, false, 0},
		{"foreign-first", 200, `{"tags":[],"meta":{"total":0},"links":{"pages":{"first":"https://api.digitalocean.com/v2/registries/foreign/repositories/sample-repo/tags?page=1&per_page=200"}}}`, false, false, 0},
		{"foreign-origin", 200, `{"tags":[],"meta":{"total":0},"links":{"pages":{"first":"https://foreign.example/v2/registries/sample-registry/repositories/sample-repo/tags?page=1&per_page=200"}}}`, false, false, 0},

		{"duplicate", 200, `{"tags":[` + row + `,` + row + `],"meta":{"total":2}}`, false, false, 0},
		{"foreign", 200, `{"tags":[` + foreign + `],"meta":{"total":1}}`, false, false, 0},
		{"malformed-digest", 200, `{"tags":[` + strings.Replace(row, digest, "unknown", 1) + `],"meta":{"total":1}}`, false, false, 0},
		{"not-found-is-unknown", 404, `{"id":"not_found"}`, false, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, ok := parseGuardedRegistryArgs([]string{"census", "--registry", "sample-registry",
				"--repository", "sample-repo", "--tag", "wanted"})
			if !ok {
				t.Fatal("valid census arguments refused")
			}
			var out bytes.Buffer
			calls := 0
			err := runGuardedRegistry(context.Background(), r, registryTestTransport(func(req *http.Request) (*http.Response, error) {
				calls++
				if req.URL.Path != "/v2/registries/sample-registry/repositories/sample-repo/tags" ||
					req.URL.Query().Get("per_page") != "200" {
					t.Fatal("wrong named census request")
				}
				return registryTestResponse(req, tc.status, tc.body), nil
			}), &out)
			if calls != 1 {
				t.Fatal("not exactly one provider census")
			}
			if !tc.valid {
				if err != errGuardedRegistry || out.Len() != 0 {
					t.Fatal("incomplete evidence treated as absence")
				}
				return
			}
			var result registryCensus
			if err != nil || json.Unmarshal(out.Bytes(), &result) != nil ||
				result.Registry != "sample-registry" || result.Repository != "sample-repo" || result.Tag != "wanted" ||
				result.Total != tc.total || result.Present != tc.present ||
				(tc.present && result.ManifestDigest != digest) || (!tc.present && result.ManifestDigest != "") {
				t.Fatal("wrong complete census result")
			}
		})
	}
}

func TestGuardedRegistryArgumentRefusal(t *testing.T) {
	for _, args := range [][]string{
		{"census", "--registry", "../foreign", "--repository", "sample-repo", "--tag", "wanted"},
		{"census", "--registry", "sample", "--repository", "..", "--tag", "wanted"},
		{"census", "--registry", "sample", "--repository", "repo", "--tag", "wanted", "--tag", "other"},
		{"credentials", "--registry", "sample", "--mode", "write", "--expiry-seconds", "900", "--docker-config-dir", "/tmp/owned"},
		{"credentials", "--registry", "sample", "--mode", "read-write", "--expiry-seconds", "0", "--docker-config-dir", "/tmp/owned"},
		{"credentials", "--registry", "sample", "--mode", "read-write", "--expiry-seconds", "3601", "--docker-config-dir", "/tmp/owned"},
	} {
		var out bytes.Buffer
		if RunGuardedRegistryCLI(context.Background(), args, "synthetic-token", &out) != errGuardedRegistryArgs || out.Len() != 0 {
			t.Fatal("invalid CLI arguments accepted")
		}
	}
}

func TestGuardedRegistryCredentialHandoffReplacement(t *testing.T) {
	if !registryPrivateSinkSupported {
		t.Skip("Linux/macOS private owner/mode sink only")
	}
	auth := base64.StdEncoding.EncodeToString([]byte("fixture-user:fixture-secret"))
	config := `{"auths":{"registry.digitalocean.com":{"auth":"` + auth + `"}}}`
	for _, kind := range []string{"directory", "file", "directory-mode", "file-mode"} {
		t.Run(kind, func(t *testing.T) {
			parent := t.TempDir()
			dir := filepath.Join(parent, "owned")
			if err := os.Mkdir(dir, 0700); err != nil {
				t.Fatal(err)
			}
			old := filepath.Join(parent, "original")
			visible := filepath.Join(dir, "config.json")
			var out bytes.Buffer
			calls := 0
			r := guardedRegistryRequest{operation: "credentials", registry: "sample-registry", mode: "read-only", expiry: 900, configDir: dir}
			err := runGuardedRegistry(context.Background(), r, registryTestTransport(func(req *http.Request) (*http.Response, error) {
				calls++
				switch kind {
				case "directory":
					if err := os.Rename(dir, old); err != nil {
						t.Fatal(err)
					}
					if err := os.Mkdir(dir, 0700); err != nil {
						t.Fatal(err)
					}
				case "file":
					if err := os.Rename(visible, old); err != nil {
						t.Fatal(err)
					}
				case "directory-mode":
					if err := os.Chmod(dir, 0755); err != nil {
						t.Fatal(err)
					}
				case "file-mode":
					if err := os.Chmod(visible, 0644); err != nil {
						t.Fatal(err)
					}
				}
				if kind == "directory" || kind == "file" {
					if err := os.WriteFile(visible, []byte("replacement"), 0600); err != nil {
						t.Fatal(err)
					}
				}
				return registryTestResponse(req, 200, config), nil
			}), &out)
			if err != errGuardedRegistry || calls != 1 || out.Len() != 0 {
				t.Fatal("changed custody acknowledged")
			}
			if kind == "directory" || kind == "file" {
				data, err := os.ReadFile(visible)
				if err != nil || string(data) != "replacement" {
					t.Fatal("replacement modified")
				}
			}
			original := visible
			if kind == "directory" {
				original = filepath.Join(old, "config.json")
			} else if kind == "file" {
				original = old
			}
			data, err := os.ReadFile(original)
			if err != nil || len(data) != 0 {
				t.Fatal("credential written after custody loss")
			}
		})
	}
}
