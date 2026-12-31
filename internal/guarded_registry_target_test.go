package internal

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestGuardedRegistryTargetExactObservation(t *testing.T) {
	const registry, repo, tag = "fixture-registry", "nested/repo", "unique-target"
	const registryHost = "registry.digitalocean.com"
	const apiHost = "api.digitalocean.com"
	const apiToken, dockerUser, dockerSecret, bearer = "fixture-api-secret", "fixture-user", "fixture-docker-secret", "fixture-bearer-secret"
	const mediaType = "application/vnd.oci.image.manifest.v1+json"
	const anchorBody = `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":"sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","size":2},"layers":[]}`
	const targetBody = `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":"sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","size":2},"layers":[]}`
	digest := func(s string) string { return fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(s))) }
	anchorDigest, targetDigest := digest(anchorBody), digest(targetBody)
	const dockerMedia = "application/vnd.docker.distribution.manifest.v2+json"
	const indexMedia = "application/vnd.oci.image.index.v1+json"
	dockerBody := strings.ReplaceAll(strings.ReplaceAll(targetBody, mediaType, dockerMedia), "application/vnd.oci.image.config.v1+json", "application/vnd.docker.container.image.v1+json")
	indexBody := `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":"` + targetDigest + `","size":` + fmt.Sprint(len(targetBody)) + `,"platform":{"architecture":"amd64","os":"linux"}}]}`
	anchorPath := "/v2/" + registry + "/" + repo + "/manifests/" + anchorDigest
	targetPath := "/v2/" + registry + "/" + repo + "/manifests/" + tag
	credentialsPath := "/v2/registries/" + registry + "/docker-credentials"
	authPath := "/v2/registry/auth"
	scope := "repository:" + registry + "/" + repo + ":pull"
	realm := "https://" + apiHost + authPath
	challenge := func(realm, service, scope string) string {
		return fmt.Sprintf("Bearer realm=%q,service=%q,scope=%q", realm, service, scope)
	}
	basic := "Basic " + base64.StdEncoding.EncodeToString([]byte(dockerUser+":"+dockerSecret))
	config := `{"auths":{"registry.digitalocean.com":{"auth":"` + base64.StdEncoding.EncodeToString([]byte(dockerUser+":"+dockerSecret)) + `"}}}`
	for _, tc := range []struct {
		name, stage, category string
		calls                 int
	}{
		{"absent", "", "", 5}, {"present", "", "", 5}, {"docker_present", "", "", 5}, {"index_present", "", "", 5},
		{"foreign_realm", "challenge", "unproved", 1}, {"wrong_service", "challenge", "unproved", 1},
		{"write_scope", "challenge", "unproved", 1}, {"foreign_scope", "challenge", "unproved", 1},
		{"duplicate_challenge", "challenge", "unproved", 1}, {"missing_challenge", "challenge", "unproved", 1},
		{"anonymous_absence", "challenge", "unproved", 1}, {"anonymous_anchor", "challenge", "unproved", 1},
		{"credential_denied", "credentials", "unproved", 2}, {"credential_foreign_config", "credentials", "unproved", 2},
		{"token_denied", "request", "http_authorization", 3}, {"token_redirect", "request", "http_status", 3},
		{"token_duplicate", "auth", "token_unproved", 3}, {"token_empty", "auth", "token_unproved", 3}, {"token_conflict", "auth", "token_unproved", 3},
		{"anchor_absent", "anchor", "manifest_unproved", 4}, {"anchor_digest_mismatch", "anchor", "digest_mismatch", 4},
		{"anchor_header_missing", "anchor", "digest_mismatch", 4}, {"anchor_media_invalid", "anchor", "manifest_unproved", 4},
		{"target_authorization", "request", "http_authorization", 5}, {"target_rate", "request", "http_rate_limited", 5},
		{"target_redirect", "request", "http_status", 5}, {"target_transport", "request", "transport", 5},
		{"target_generic_404", "target", "absence_unproved", 5}, {"target_name_unknown", "target", "absence_unproved", 5},
		{"target_no_detail", "target", "absence_unproved", 5}, {"target_foreign_tag", "target", "absence_unproved", 5},
		{"target_revision", "target", "absence_unproved", 5}, {"target_mixed_detail", "target", "absence_unproved", 5},
		{"target_null_detail", "target", "absence_unproved", 5}, {"target_alias_detail", "target", "absence_unproved", 5},
		{"target_mixed_errors", "target", "absence_unproved", 5}, {"target_duplicate_code", "target", "absence_unproved", 5},
		{"target_auth_challenge", "target", "absence_unproved", 5}, {"target_digest_mismatch", "target", "digest_mismatch", 5},
		{"target_media_invalid", "target", "manifest_unproved", 5}, {"target_shape_invalid", "target", "manifest_unproved", 5}, {"target_encoding_ambiguous", "target", "manifest_unproved", 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeManifest := func(w http.ResponseWriter, body, d, ct string) {
				w.Header().Set("Content-Type", ct)
				if d != "" {
					w.Header().Set("Docker-Content-Digest", d)
				}
				_, _ = fmt.Fprint(w, body)
			}
			write404 := func(w http.ResponseWriter, body string) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusNotFound)
				_, _ = fmt.Fprint(w, body)
			}
			absent := `{"errors":[{"code":"MANIFEST_UNKNOWN","message":"private-canary","detail":{"Tag":"unique-target"}}]}`
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case credentialsPath:
					if tc.name == "credential_denied" {
						w.WriteHeader(403)
						return
					}
					if tc.name == "credential_foreign_config" {
						_, _ = fmt.Fprint(w, `{"auths":{"evil.invalid":{"auth":"`+base64.StdEncoding.EncodeToString([]byte(dockerUser+":"+dockerSecret))+`"}}}`)
						return
					}
					_, _ = fmt.Fprint(w, config)
				case authPath:
					switch tc.name {
					case "token_denied":
						w.WriteHeader(401)
					case "token_redirect":
						w.Header().Set("Location", "https://evil.invalid/token")
						w.WriteHeader(302)
					case "token_duplicate":
						_, _ = fmt.Fprint(w, `{"token":"`+bearer+`","Token":"`+bearer+`"}`)
					case "token_empty":
						_, _ = fmt.Fprint(w, `{"token":""}`)
					case "token_conflict":
						w.Header().Set("Content-Type", "application/json")
						_, _ = fmt.Fprint(w, `{"token":"`+bearer+`","access_token":"other-secret"}`)
					default:
						w.Header().Set("Content-Type", "application/json")
						_, _ = fmt.Fprint(w, `{"token":"`+bearer+`","expires_in":60}`)
					}
				case anchorPath:
					if r.Header.Get("Authorization") == "" {
						c := challenge(realm, registryHost, scope)
						switch tc.name {
						case "foreign_realm":
							c = challenge("https://evil.invalid/token", registryHost, scope)
						case "wrong_service":
							c = challenge(realm, "evil.invalid", scope)
						case "write_scope":
							c = challenge(realm, registryHost, scope+",push")
						case "foreign_scope":
							c = challenge(realm, registryHost, "repository:other/repo:pull")
						case "duplicate_challenge":
							c += ",realm=" + fmt.Sprintf("%q", realm)
						case "missing_challenge":
							c = ""
						case "anonymous_absence":
							write404(w, absent)
							return
						case "anonymous_anchor":
							writeManifest(w, anchorBody, anchorDigest, mediaType)
							return
						}
						if c != "" {
							w.Header().Set("WWW-Authenticate", c)
						}
						w.WriteHeader(http.StatusUnauthorized)
						return
					}
					switch tc.name {
					case "anchor_absent":
						write404(w, absent)
					case "anchor_digest_mismatch":
						writeManifest(w, targetBody, anchorDigest, mediaType)
					case "anchor_header_missing":
						writeManifest(w, anchorBody, "", mediaType)
					case "anchor_media_invalid":
						writeManifest(w, anchorBody, anchorDigest, "text/plain")
					default:
						writeManifest(w, anchorBody, anchorDigest, mediaType)
					}
				case targetPath:
					switch tc.name {
					case "present":
						writeManifest(w, targetBody, targetDigest, mediaType)
					case "docker_present":
						writeManifest(w, dockerBody, digest(dockerBody), dockerMedia)
					case "index_present":
						writeManifest(w, indexBody, digest(indexBody), indexMedia)
					case "target_encoding_ambiguous":
						w.Header().Add("Content-Encoding", "identity")
						w.Header().Add("Content-Encoding", "identity")
						writeManifest(w, targetBody, targetDigest, mediaType)
					case "target_authorization":
						w.WriteHeader(403)
					case "target_rate":
						w.WriteHeader(429)
					case "target_redirect":
						w.Header().Set("Location", "https://evil.invalid/manifest")
						w.WriteHeader(302)
					case "target_generic_404":
						write404(w, `{"message":"private-canary"}`)
					case "target_name_unknown":
						write404(w, `{"errors":[{"code":"NAME_UNKNOWN"}]}`)
					case "target_no_detail":
						write404(w, `{"errors":[{"code":"MANIFEST_UNKNOWN","message":"OCI index found, but accept header does not support OCI indexes"}]}`)
					case "target_foreign_tag":
						write404(w, `{"errors":[{"code":"MANIFEST_UNKNOWN","detail":{"Tag":"different-tag"}}]}`)
					case "target_revision":
						write404(w, `{"errors":[{"code":"MANIFEST_UNKNOWN","detail":{"Name":"fixture-registry/nested/repo","Revision":"sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}}]}`)
					case "target_mixed_detail":
						write404(w, `{"errors":[{"code":"MANIFEST_UNKNOWN","detail":{"Tag":"unique-target","Revision":"sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}}]}`)
					case "target_null_detail":
						write404(w, `{"errors":[{"code":"MANIFEST_UNKNOWN","detail":null}]}`)
					case "target_alias_detail":
						write404(w, `{"errors":[{"code":"MANIFEST_UNKNOWN","detail":{"tag":"unique-target"}}]}`)
					case "target_mixed_errors":
						write404(w, `{"errors":[{"code":"MANIFEST_UNKNOWN"},{"code":"DENIED"}]}`)
					case "target_duplicate_code":
						write404(w, `{"errors":[{"code":"DENIED","Code":"MANIFEST_UNKNOWN"}]}`)
					case "target_auth_challenge":
						w.Header().Set("WWW-Authenticate", challenge(realm, registryHost, scope))
						write404(w, absent)
					case "target_digest_mismatch":
						writeManifest(w, targetBody, anchorDigest, mediaType)
					case "target_media_invalid":
						writeManifest(w, targetBody, targetDigest, "text/plain")
					case "target_shape_invalid":
						bad := `{"schemaVersion":2}`
						writeManifest(w, bad, digest(bad), mediaType)
					default:
						write404(w, absent)
					}
				default:
					t.Error("unexpected provider path")
				}
			}))
			defer server.Close()
			destination, err := url.Parse(server.URL)
			if err != nil {
				t.Fatal("invalid fixture")
			}
			calls := 0
			transport := registryTestTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				if r.Method != "GET" || r.URL.Scheme != "https" || r.URL.User != nil || r.URL.Fragment != "" {
					t.Fatal("unsafe target request")
				}
				switch calls {
				case 1:
					if r.URL.Host != registryHost || r.URL.Path != anchorPath || r.URL.RawQuery != "" || r.Header.Get("Authorization") != "" || r.Header.Get("Cache-Control") != "no-cache" {
						t.Fatal("unauthenticated anchor request not exact")
					}
				case 2:
					q := r.URL.Query()
					if r.URL.Host != apiHost || r.URL.Path != credentialsPath || len(q) != 2 || len(q["read_write"]) != 1 || len(q["expiry_seconds"]) != 1 || q.Get("read_write") != "false" || q.Get("expiry_seconds") != "60" || r.Header.Get("Authorization") != "Bearer "+apiToken {
						t.Fatal("named short-lived read-only credential request not exact")
					}
				case 3:
					q := r.URL.Query()
					if r.URL.Host != apiHost || r.URL.Path != authPath || len(q) != 2 || len(q["service"]) != 1 || len(q["scope"]) != 1 || q.Get("service") != registryHost || q.Get("scope") != scope || r.Header.Get("Authorization") != basic {
						t.Fatal("token request escaped exact supported scope")
					}
				case 4, 5:
					path := anchorPath
					if calls == 5 {
						path = targetPath
					}
					if r.URL.Host != registryHost || r.URL.Path != path || r.URL.RawQuery != "" || r.Header.Get("Authorization") != "Bearer "+bearer || !strings.Contains(r.Header.Get("Accept"), mediaType) || r.Header.Get("Cache-Control") != "no-cache" {
						t.Fatal("authenticated manifest request not exact")
					}
					if tc.name == "target_transport" && calls == 5 {
						return nil, fmt.Errorf("private-canary")
					}
				default:
					t.Fatal("unexpected request: retry, redirect or census")
				}
				clone := r.Clone(r.Context())
				clone.URL.Scheme = destination.Scheme
				clone.URL.Host = destination.Host
				return http.DefaultTransport.RoundTrip(clone)
			})
			var out bytes.Buffer
			err = runGuardedRegistryCLI(context.Background(), []string{"target", "--registry", registry, "--repository", repo, "--tag", tag, "--anchor-digest", anchorDigest}, apiToken, transport, &out)
			if calls != tc.calls {
				t.Fatalf("target requests=%d want=%d", calls, tc.calls)
			}
			for _, secret := range []string{apiToken, dockerSecret, bearer, basic, "private-canary"} {
				if strings.Contains(out.String(), secret) || (err != nil && strings.Contains(err.Error(), secret)) {
					t.Fatal("target leaked provider data")
				}
			}
			if tc.stage == "" {
				want := map[string]any{"version": "digitalocean.guarded-registry-target.v1", "registry": registry, "repository": repo, "tag": tag, "anchor_digest": anchorDigest, "present": tc.name != "absent"}
				switch tc.name {
				case "present":
					want["manifest_digest"] = targetDigest
				case "docker_present":
					want["manifest_digest"] = digest(dockerBody)
				case "index_present":
					want["manifest_digest"] = digest(indexBody)
				}
				wantBytes, _ := json.Marshal(want)
				var got map[string]any
				if err != nil || json.Unmarshal(out.Bytes(), &got) != nil {
					t.Fatal("exact target observation unavailable")
				}
				gotBytes, _ := json.Marshal(got)
				if !bytes.Equal(gotBytes, wantBytes) {
					t.Fatal("target receipt shape/identity mismatch")
				}
				return
			}
			want := fmt.Sprintf("{\"version\":\"digitalocean.guarded-registry-target-refusal.v1\",\"stage\":%q,\"category\":%q}\n", tc.stage, tc.category)
			if err == nil || out.String() != want {
				t.Fatal("target did not fail closed with typed refusal")
			}
		})
	}
}

func TestGuardedRegistryTargetInvocationRefusal(t *testing.T) {
	args := []string{"target", "--registry", "fixture-registry", "--repository", "nested/repo", "--tag", "unique-target", "--anchor-digest", "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}
	for _, tc := range []struct {
		args            []string
		token, category string
	}{
		{args, "", "credential_unavailable"},
		{args[:len(args)-2], "fixture-api-secret", "invalid_arguments"},
		{append(append([]string{}, args...), "--tag", "duplicate"), "fixture-api-secret", "invalid_arguments"},
	} {
		var out bytes.Buffer
		transport := registryTestTransport(func(*http.Request) (*http.Response, error) {
			t.Fatal("invalid invocation read provider")
			return nil, nil
		})
		err := runGuardedRegistryCLI(context.Background(), tc.args, tc.token, transport, &out)
		want := fmt.Sprintf("{\"version\":\"digitalocean.guarded-registry-target-refusal.v1\",\"stage\":\"invocation\",\"category\":%q}\n", tc.category)
		if err == nil || out.String() != want {
			t.Fatal("invalid target invocation not refused")
		}
	}
}
