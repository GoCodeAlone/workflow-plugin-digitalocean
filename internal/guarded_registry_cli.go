package internal

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/GoCodeAlone/workflow-plugin-digitalocean/internal/drivers"
	"github.com/digitalocean/godo"
	"golang.org/x/oauth2"
)

var (
	errGuardedRegistry        = errors.New("digitalocean registry: operation unavailable or unconfirmed")
	errGuardedRegistryArgs    = errors.New("digitalocean registry: expected credentials or census with exact named arguments")
	registryNamePattern       = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	registryRepositoryPattern = regexp.MustCompile(`^[a-z0-9]+(?:(?:[._-]|/)[a-z0-9]+)*$`)
	registryTagPattern        = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)
	registryDigestPattern     = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

const registryCensusLimit = 200

type guardedRegistryRequest struct {
	operation, registry, repository, tag, mode, configDir string
	expiry                                                int
}

// RunGuardedRegistryCLI uses only the named registry SDK, with an explicit
// credential mode and lifetime or one complete exact tag observation. The
// caller owns the private config directory and its eventual removal.
func RunGuardedRegistryCLI(ctx context.Context, args []string, token string, out io.Writer) error {
	request, ok := parseGuardedRegistryArgs(args)
	if !ok {
		return errGuardedRegistryArgs
	}
	if token == "" || strings.TrimSpace(token) != token {
		return errGuardedRegistry
	}
	transport := &oauth2.Transport{Source: &tokenSource{token: token}, Base: http.DefaultTransport}
	return runGuardedRegistry(ctx, request, transport, out)
}

func parseGuardedRegistryArgs(args []string) (guardedRegistryRequest, bool) {
	var r guardedRegistryRequest
	if len(args) < 1 || len(args)%2 != 1 {
		return r, false
	}
	r.operation = args[0]
	values := map[string]string{}
	for i := 1; i < len(args); i += 2 {
		if _, exists := values[args[i]]; exists || args[i+1] == "" {
			return r, false
		}
		values[args[i]] = args[i+1]
	}
	r.registry = values["--registry"]
	if !registryNamePattern.MatchString(r.registry) {
		return r, false
	}
	switch r.operation {
	case "credentials":
		r.mode, r.configDir = values["--mode"], values["--docker-config-dir"]
		expiry, err := strconv.Atoi(values["--expiry-seconds"])
		r.expiry = expiry
		return r, len(values) == 4 && (r.mode == "read-only" || r.mode == "read-write") &&
			err == nil && expiry >= 1 && expiry <= 3600 && strconv.Itoa(expiry) == values["--expiry-seconds"] &&
			filepath.IsAbs(r.configDir) && filepath.Clean(r.configDir) == r.configDir
	case "census":
		r.repository, r.tag = values["--repository"], values["--tag"]
		return r, len(values) == 3 && len(r.repository) <= 255 &&
			registryRepositoryPattern.MatchString(r.repository) && registryTagPattern.MatchString(r.tag)
	default:
		return r, false
	}
}

type registryCensus struct {
	Registry       string `json:"registry"`
	Repository     string `json:"repository"`
	Tag            string `json:"tag"`
	Present        bool   `json:"present"`
	ManifestDigest string `json:"manifest_digest,omitempty"`
	Total          int    `json:"total"`
}

// Mode and ExpirySeconds echo the requested SDK parameters; the provider
// response does not independently attest effective permission or expiry.
type registryCredentialReceipt struct {
	Registry      string `json:"registry"`
	Mode          string `json:"mode"`
	ExpirySeconds int    `json:"expiry_seconds"`
	ConfigWritten bool   `json:"config_written"`
}

// Use the same fixed-origin bounded SDK transport pattern as inspect, but
// never classify HTTP errors as absence, including a provider 404.
type guardedRegistryTransport struct {
	base    http.RoundTripper
	request guardedRegistryRequest
}

func (t guardedRegistryTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	r := t.request
	path := "/v2/registries/" + r.registry
	query := req.URL.Query()
	if r.operation == "credentials" {
		path += "/docker-credentials"
		if len(query) != 2 || len(query["read_write"]) != 1 || len(query["expiry_seconds"]) != 1 ||
			query.Get("read_write") != strconv.FormatBool(r.mode == "read-write") ||
			query.Get("expiry_seconds") != strconv.Itoa(r.expiry) {
			return nil, errGuardedRegistry
		}
	} else {
		path += "/repositories/" + r.repository + "/tags"
		if len(query) != 2 || len(query["page"]) != 1 || len(query["per_page"]) != 1 ||
			query.Get("page") != "1" || query.Get("per_page") != strconv.Itoa(registryCensusLimit) {
			return nil, errGuardedRegistry
		}
	}
	if req.Method != http.MethodGet || req.URL.Scheme != "https" ||
		req.URL.Host != "api.digitalocean.com" || req.URL.User != nil || req.URL.Path != path {
		return nil, errGuardedRegistry
	}
	resp, err := t.base.RoundTrip(req)
	if err != nil || resp == nil || resp.Body == nil {
		return nil, errGuardedRegistry
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return nil, errGuardedRegistry
	}
	body, ok := drivers.ReadBoundedJSONObject(resp.Body, inspectBodyLimit)
	if !ok {
		return nil, errGuardedRegistry
	}
	if r.operation == "census" {
		// SDK zero-value metadata or omitted/null list must never establish absence.
		var fields, meta map[string]json.RawMessage
		var tags []json.RawMessage
		var total *int
		if json.Unmarshal(body, &fields) != nil ||
			json.Unmarshal(fields["tags"], &tags) != nil || tags == nil ||
			json.Unmarshal(fields["meta"], &meta) != nil ||
			json.Unmarshal(meta["total"], &total) != nil || total == nil ||
			*total != len(tags) || len(tags) > registryCensusLimit {
			return nil, errGuardedRegistry
		}
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	resp.ContentLength = int64(len(body))
	return resp, nil
}

func runGuardedRegistry(ctx context.Context, r guardedRegistryRequest, base http.RoundTripper, out io.Writer) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	client := godo.NewClient(&http.Client{
		Transport:     guardedRegistryTransport{base: base, request: r},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Timeout:       20 * time.Second,
	})
	if r.operation == "credentials" {
		// Open an exclusive sink before requesting credentials. No existing
		// config can be overwritten. A failed/unknown operation can leave an
		// empty/partial owned file; caller must discard the entire private dir.
		root, file, err := openRegistryConfig(r.configDir)
		if err != nil {
			return errGuardedRegistry
		}
		defer root.Close()
		defer file.Close()
		creds, _, err := client.Registries.DockerCredentials(ctx, r.registry, &godo.RegistryDockerCredentialsRequest{
			ReadWrite: r.mode == "read-write", ExpirySeconds: &r.expiry,
		})
		if err != nil || creds == nil || ctx.Err() != nil {
			return errGuardedRegistry
		}
		data, ok := registryDockerConfig(creds.DockerConfigJSON)
		if !ok || !registryConfigStillExact(r.configDir, root, file) {
			return errGuardedRegistry
		}
		n, err := file.Write(data)
		if err != nil || n != len(data) || file.Sync() != nil || !registryConfigStillExact(r.configDir, root, file) {
			return errGuardedRegistry
		}
		if _, err := file.Seek(0, io.SeekStart); err != nil {
			return errGuardedRegistry
		}
		readback, err := io.ReadAll(io.LimitReader(file, int64(len(data))+1))
		if err != nil || !bytes.Equal(readback, data) ||
			!registryConfigStillExact(r.configDir, root, file) || file.Close() != nil || ctx.Err() != nil {
			return errGuardedRegistry
		}
		return writeRegistryReceipt(out, registryCredentialReceipt{r.registry, r.mode, r.expiry, true})
	}
	tags, resp, err := client.Registries.ListRepositoryTags(ctx, r.registry, r.repository, &godo.ListOptions{Page: 1, PerPage: registryCensusLimit})
	if err != nil || resp == nil || resp.Meta == nil || resp.Meta.Total != len(tags) || ctx.Err() != nil ||
		!registrySinglePage(r, resp.Links) {
		return errGuardedRegistry
	}
	result := registryCensus{Registry: r.registry, Repository: r.repository, Tag: r.tag, Total: len(tags)}
	seen := make(map[string]bool, len(tags))
	for _, row := range tags {
		if row == nil || row.RegistryName != r.registry || row.Repository != r.repository ||
			!registryTagPattern.MatchString(row.Tag) || !registryDigestPattern.MatchString(row.ManifestDigest) || seen[row.Tag] {
			return errGuardedRegistry
		}
		seen[row.Tag] = true
		if row.Tag == r.tag {
			result.Present, result.ManifestDigest = true, row.ManifestDigest
		}
	}
	return writeRegistryReceipt(out, result)
}

func registrySinglePage(r guardedRegistryRequest, links *godo.Links) bool {
	if links == nil || links.Pages == nil {
		return true
	}
	p := links.Pages
	if p.Next != "" || p.Prev != "" {
		return false
	}
	for _, raw := range []string{p.First, p.Last} {
		if raw == "" {
			continue
		}
		u, err := url.Parse(raw)
		if err != nil || u.Scheme != "https" || u.Host != "api.digitalocean.com" || u.User != nil ||
			u.Fragment != "" || u.Path != "/v2/registries/"+r.registry+"/repositories/"+r.repository+"/tags" {
			return false
		}
		q, err := url.ParseQuery(u.RawQuery)
		if err != nil || len(q) != 2 || len(q["page"]) != 1 || len(q["per_page"]) != 1 ||
			q.Get("page") != "1" || q.Get("per_page") != strconv.Itoa(registryCensusLimit) {
			return false
		}
	}
	return true
}

// Recheck the externally visible directory and file against the original held
// objects. This proves the handoff at observation time, not custody after the
// caller takes over; caller must retain exclusive control of its private dir.
func registryConfigStillExact(dir string, root *os.Root, file *os.File) bool {
	held, err := root.Stat(".")
	if err != nil || !held.IsDir() || held.Mode().Perm() != 0700 || !registryPrivateOwner(held) {
		return false
	}
	visible, err := os.Lstat(dir)
	if err != nil || !visible.IsDir() || !os.SameFile(held, visible) || visible.Mode().Perm() != 0700 || !registryPrivateOwner(visible) {
		return false
	}
	original, err := file.Stat()
	if err != nil || !original.Mode().IsRegular() || original.Mode().Perm() != 0600 || !registryPrivateOwner(original) {
		return false
	}
	current, err := root.Lstat("config.json")
	if err != nil || !current.Mode().IsRegular() || !os.SameFile(original, current) || current.Mode().Perm() != 0600 || !registryPrivateOwner(current) {
		return false
	}
	external, err := os.Lstat(filepath.Join(dir, "config.json"))
	return err == nil && external.Mode().IsRegular() && os.SameFile(original, external) &&
		external.Mode().Perm() == 0600 && registryPrivateOwner(external)
}

func openRegistryConfig(dir string) (*os.Root, *os.File, error) {
	// Linux/macOS owner and private mode are checked. Other platforms
	// must qualify a corresponding owner/ACL contract before use.
	if !registryPrivateSinkSupported {
		return nil, nil, errGuardedRegistry
	}
	before, err := os.Lstat(dir)
	if err != nil || !before.IsDir() || before.Mode().Perm() != 0700 || !registryPrivateOwner(before) {
		return nil, nil, errGuardedRegistry
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, nil, errGuardedRegistry
	}
	held, err := root.Stat(".")
	if err != nil || !os.SameFile(before, held) || held.Mode().Perm() != 0700 || !registryPrivateOwner(held) {
		root.Close()
		return nil, nil, errGuardedRegistry
	}
	// A dedicated empty sink, never merge with an existing Docker config.
	home, err := os.UserHomeDir()
	if err != nil {
		root.Close()
		return nil, nil, errGuardedRegistry
	}
	defaultDir, err := os.Stat(filepath.Join(home, ".docker"))
	if (err == nil && os.SameFile(held, defaultDir)) || (err != nil && !os.IsNotExist(err)) {
		root.Close()
		return nil, nil, errGuardedRegistry
	}
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil || len(entries) != 0 {
		root.Close()
		return nil, nil, errGuardedRegistry
	}
	file, err := root.OpenFile("config.json", os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		root.Close()
		return nil, nil, errGuardedRegistry
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || !registryPrivateOwner(info) || !registryConfigStillExact(dir, root, file) {
		file.Close()
		root.Close()
		return nil, nil, errGuardedRegistry
	}
	return root, file, nil
}

func registryDockerConfig(raw []byte) ([]byte, bool) {
	// Strict one-host projection: no credential helpers, plugins, foreign
	// registries, arbitrary keys or provider-controlled config behavior.
	var top map[string]json.RawMessage
	var hosts map[string]json.RawMessage
	var fields map[string]json.RawMessage
	var auth string
	if json.Unmarshal(raw, &top) != nil || len(top) != 1 ||
		json.Unmarshal(top["auths"], &hosts) != nil || len(hosts) != 1 ||
		json.Unmarshal(hosts[godo.RegistryServer], &fields) != nil || len(fields) != 1 ||
		json.Unmarshal(fields["auth"], &auth) != nil || auth == "" {
		return nil, false
	}
	decoded, err := base64.StdEncoding.Strict().DecodeString(auth)
	if err != nil || base64.StdEncoding.EncodeToString(decoded) != auth {
		return nil, false
	}
	user, secret, ok := strings.Cut(string(decoded), ":")
	if !ok || user == "" || secret == "" || strings.ContainsAny(string(decoded), "\x00\r\n") {
		return nil, false
	}
	data, err := json.Marshal(map[string]any{"auths": map[string]any{godo.RegistryServer: map[string]string{"auth": auth}}})
	return data, err == nil
}

func writeRegistryReceipt(out io.Writer, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return errGuardedRegistry
	}
	data = append(data, '\n')
	n, err := out.Write(data)
	if err != nil || n != len(data) {
		return errGuardedRegistry
	}
	return nil
}
