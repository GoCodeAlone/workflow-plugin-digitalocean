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
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/GoCodeAlone/workflow-plugin-digitalocean/internal/drivers"
	"github.com/digitalocean/godo"
	"golang.org/x/oauth2"
)

var (
	errGuardedRegistry        = errors.New("digitalocean registry: operation unavailable or unconfirmed")
	errGuardedRegistryArgs    = errors.New("digitalocean registry: expected credentials, census, target, inventory, or retention-plan with exact named arguments")
	registryNamePattern       = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	registryRepositoryPattern = regexp.MustCompile(`^[a-z0-9]+(?:(?:[._-]|/)[a-z0-9]+)*$`)
	registryTagPattern        = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)
	registryDigestPattern     = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

const (
	registryCensusLimit    = 200
	registryCensusMaxPages = 32
)

type guardedRegistryRequest struct {
	operation, registry, repository, tag, mode, configDir, policyJSON, anchorDigest string
	expiry                                                                          int
}

// RunGuardedRegistryCLI uses only the named registry SDK, with an explicit
// credential mode and lifetime or one complete exact tag observation. The
// caller owns the private config directory and its eventual removal.
func RunGuardedRegistryCLI(ctx context.Context, args []string, token string, out io.Writer) error {
	return runGuardedRegistryCLI(ctx, args, token, http.DefaultTransport, out)
}

func runGuardedRegistryCLI(ctx context.Context, args []string, token string, base http.RoundTripper, out io.Writer) error {
	request, ok := parseGuardedRegistryArgs(args)
	census := len(args) > 0 && args[0] == "census"
	target := len(args) > 0 && args[0] == "target"
	if !ok {
		if census {
			_ = refuseRegistryCensus(out, registryCensusFailure{"invocation", "invalid_arguments"})
		}
		if target {
			return refuseRegistryTarget(out, registryTargetFailure{"invocation", "invalid_arguments"})
		}
		return errGuardedRegistryArgs
	}
	if token == "" || strings.TrimSpace(token) != token {
		if census {
			return refuseRegistryCensus(out, registryCensusFailure{"invocation", "credential_unavailable"})
		}
		if target {
			return refuseRegistryTarget(out, registryTargetFailure{"invocation", "credential_unavailable"})
		}
		return errGuardedRegistry
	}
	if target {
		return runGuardedRegistryTarget(ctx, request, token, base, out)
	}
	transport := &oauth2.Transport{Source: &tokenSource{token: token}, Base: base}
	err := runGuardedRegistry(ctx, request, transport, out)
	var fault registryCensusFailure
	if census && errors.As(err, &fault) {
		return refuseRegistryCensus(out, fault)
	}
	return err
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
		return r, len(values) == 3 && validRegistryRepository(r.repository) && registryTagPattern.MatchString(r.tag)
	case "target":
		r.repository, r.tag, r.anchorDigest = values["--repository"], values["--tag"], values["--anchor-digest"]
		return r, len(values) == 4 && validRegistryRepository(r.repository) && registryTagPattern.MatchString(r.tag) && registryDigestPattern.MatchString(r.anchorDigest)
	case "inventory":
		r.repository = values["--repository"]
		return r, len(values) == 2 && validRegistryRepository(r.repository)
	case "retention-plan":
		r.repository, r.policyJSON = values["--repository"], values["--policy-json"]
		return r, len(values) == 3 && validRegistryRepository(r.repository) && len(r.policyJSON) <= registryRetentionPolicyLimit
	default:
		return r, false
	}
}

func validRegistryRepository(repository string) bool {
	return len(repository) <= 255 && registryRepositoryPattern.MatchString(repository)
}

func (r guardedRegistryRequest) tagRead() bool {
	return r.operation == "census" || r.operation == "inventory" || r.operation == "retention-plan"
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
	page    int
}

// Closed diagnostic only. Provider bodies, URL values and errors are never
// returned to the caller. Successful receipts retain their existing schema.
type registryCensusFailure struct {
	stage, category string
}

func (e registryCensusFailure) Error() string { return errGuardedRegistry.Error() }
func (e registryCensusFailure) Unwrap() error { return errGuardedRegistry }

func refuseRegistryCensus(out io.Writer, fault registryCensusFailure) error {
	if out != nil {
		body, err := json.Marshal(struct {
			Version  string `json:"version"`
			Stage    string `json:"stage"`
			Category string `json:"category"`
		}{"digitalocean.guarded-registry-census-refusal.v1", fault.stage, fault.category})
		if err == nil {
			_, _ = out.Write(append(body, '\n'))
		}
	}
	return errGuardedRegistry
}

func registryTagsPath(r guardedRegistryRequest) string {
	return "/v2/registries/" + r.registry + "/repositories/" + url.PathEscape(r.repository) + "/tags"
}

// Reject case-fold aliases for interpreted fields. The shared strict JSON
// reader already refuses duplicate keys and malformed UTF-8 throughout.
func registryCensusCanonicalKeys(obj map[string]json.RawMessage, keys ...string) bool {
	for key := range obj {
		for _, canonical := range keys {
			if strings.EqualFold(key, canonical) && key != canonical {
				return false
			}
		}
	}
	return true
}

func (t guardedRegistryTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	r := t.request
	fail := func(stage, category string) (*http.Response, error) {
		if r.tagRead() {
			return nil, registryCensusFailure{stage, category}
		}
		return nil, errGuardedRegistry
	}
	if req == nil || req.URL == nil || req.Method != http.MethodGet || req.URL.Scheme != "https" ||
		req.URL.Host != "api.digitalocean.com" || req.URL.User != nil || req.URL.Fragment != "" {
		return fail("request", "request_scope")
	}
	path := "/v2/registries/" + r.registry
	query, err := url.ParseQuery(req.URL.RawQuery)
	if err != nil {
		return fail("request", "request_scope")
	}
	if r.operation == "credentials" {
		path += "/docker-credentials"
		if len(query) != 2 || len(query["read_write"]) != 1 || len(query["expiry_seconds"]) != 1 ||
			query.Get("read_write") != strconv.FormatBool(r.mode == "read-write") ||
			query.Get("expiry_seconds") != strconv.Itoa(r.expiry) {
			return fail("request", "request_scope")
		}
	} else {
		path = registryTagsPath(r)
		if t.page < 1 || t.page > registryCensusMaxPages || len(query) != 2 || len(query["page"]) != 1 || len(query["per_page"]) != 1 ||
			query.Get("page") != strconv.Itoa(t.page) || query.Get("per_page") != strconv.Itoa(registryCensusLimit) {
			return fail("request", "request_scope")
		}
	}
	if req.URL.EscapedPath() != path {
		return fail("request", "request_scope")
	}
	resp, err := t.base.RoundTrip(req)
	if err != nil || resp == nil || resp.Body == nil {
		return fail("request", "transport")
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		switch resp.StatusCode {
		case http.StatusUnauthorized, http.StatusForbidden:
			return fail("request", "http_authorization")
		case http.StatusTooManyRequests:
			return fail("request", "http_rate_limited")
		default:
			return fail("request", "http_status")
		}
	}
	body, ok := drivers.ReadBoundedJSONObject(resp.Body, inspectBodyLimit)
	if !ok {
		return fail("request", "wire_shape")
	}
	if r.tagRead() {
		// Zero/default SDK metadata and missing/null lists are not evidence.
		var fields, meta map[string]json.RawMessage
		var tags []json.RawMessage
		var total *int
		if json.Unmarshal(body, &fields) != nil || !registryCensusCanonicalKeys(fields, "tags", "meta", "links") ||
			json.Unmarshal(fields["tags"], &tags) != nil || tags == nil ||
			json.Unmarshal(fields["meta"], &meta) != nil || !registryCensusCanonicalKeys(meta, "total") ||
			json.Unmarshal(meta["total"], &total) != nil || total == nil || *total < 0 {
			return fail("request", "wire_shape")
		}
		if *total > registryCensusLimit*registryCensusMaxPages {
			return fail("page", "page_bound")
		}
		remaining := *total - (t.page-1)*registryCensusLimit
		if remaining < 0 || (t.page > 1 && remaining == 0) || len(tags) != min(remaining, registryCensusLimit) {
			return fail("page", "page_total")
		}
		if raw, present := fields["links"]; present {
			var links, pages map[string]json.RawMessage
			if json.Unmarshal(raw, &links) != nil || links == nil || !registryCensusCanonicalKeys(links, "pages") {
				return fail("page", "page_links")
			}
			if raw, present := links["pages"]; present {
				if json.Unmarshal(raw, &pages) != nil || pages == nil || !registryCensusCanonicalKeys(pages, "first", "last", "prev", "next") {
					return fail("page", "page_links")
				}
				for _, key := range []string{"first", "last", "prev", "next"} {
					if raw, present := pages[key]; present {
						var value *string
						if json.Unmarshal(raw, &value) != nil || value == nil {
							return fail("page", "page_links")
						}
					}
				}
			}
		}
		for _, raw := range tags {
			var row map[string]json.RawMessage
			if json.Unmarshal(raw, &row) != nil || row == nil {
				return fail("page", "row_shape")
			}
			if !registryCensusCanonicalKeys(row, "registry_name", "repository", "tag", "manifest_digest") ||
				(r.operation != "census" && !registryCensusCanonicalKeys(row, "updated_at")) {
				return fail("page", "row_field_alias")
			}
			// The named list endpoint documents both scope echoes as
			// optional. Only true absence is allowed, under the exact
			// authenticated registry/repository request verified above.
			// A supplied echo must be canonical, nonnull and exact.
			for _, scope := range []struct{ key, expected string }{
				{"registry_name", r.registry}, {"repository", r.repository},
			} {
				if raw, present := row[scope.key]; present {
					var value *string
					if json.Unmarshal(raw, &value) != nil || value == nil || *value == "" {
						return fail("page", "row_scope_shape")
					}
					if *value != scope.expected {
						return fail("page", "row_scope_mismatch")
					}
				}
			}
			var tag, digest string
			if json.Unmarshal(row["tag"], &tag) != nil || !registryTagPattern.MatchString(tag) {
				return fail("page", "row_tag_invalid")
			}
			if json.Unmarshal(row["manifest_digest"], &digest) != nil || !registryDigestPattern.MatchString(digest) {
				return fail("page", "row_digest_invalid")
			}
		}
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	resp.ContentLength = int64(len(body))
	return resp, nil
}

func runGuardedRegistry(ctx context.Context, r guardedRegistryRequest, base http.RoundTripper, out io.Writer) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	newClient := func(page int) *godo.Client {
		return godo.NewClient(&http.Client{
			Transport:     guardedRegistryTransport{base: base, request: r, page: page},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
			Timeout:       20 * time.Second,
		})
	}
	client := newClient(1)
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
	var policy registryRetentionPolicy
	if r.operation == "retention-plan" {
		var err error
		policy, err = parseRegistryRetentionPolicy(r.policyJSON, r.registry, r.repository)
		if err != nil {
			return errGuardedRegistry
		}
	}
	inventory, err := collectRegistryTags(ctx, r, newClient)
	if err != nil {
		return err
	}
	switch r.operation {
	case "inventory":
		if ctx.Err() != nil {
			return registryCensusFailure{"census", "deadline"}
		}
		return writeRegistryInventoryReceipt(out, inventory)
	case "retention-plan":
		plan, err := planRegistryRetention(inventory, policy)
		if err != nil {
			return errGuardedRegistry
		}
		if ctx.Err() != nil {
			return registryCensusFailure{"census", "deadline"}
		}
		return writeRegistryInventoryReceipt(out, plan)
	case "census":
		result := registryCensus{Registry: r.registry, Repository: r.repository, Tag: r.tag, Total: inventory.Total}
		for _, row := range inventory.Rows {
			if row.Tag == r.tag {
				result.Present, result.ManifestDigest = true, row.ManifestDigest
				break
			}
		}
		return writeRegistryReceipt(out, result)
	default:
		return errGuardedRegistryArgs
	}
}

func collectRegistryTags(ctx context.Context, r guardedRegistryRequest, newClient func(int) *godo.Client) (registryTagInventory, error) {
	var empty registryTagInventory
	// The provider offers a paginated list, not an exact tag GET. Iterate
	// locally constructed page numbers only; links are evidence, never URLs
	// to follow. No success (even a found target) until the complete bounded
	// set and stable total are established.
	result := registryTagInventory{Version: registryTagInventoryVersion, Registry: r.registry, Repository: r.repository, Rows: []registryInventoryRow{}}
	seen := make(map[string]bool)
	digests := make(map[string]bool)
	total := -1
	observedAt := time.Now().UTC().Format(time.RFC3339Nano)
	for page := 1; page <= registryCensusMaxPages; page++ {
		if ctx.Err() != nil {
			return empty, registryCensusFailure{"census", "deadline"}
		}
		tags, resp, err := newClient(page).Registries.ListRepositoryTags(ctx, r.registry, r.repository, &godo.ListOptions{Page: page, PerPage: registryCensusLimit})
		if ctx.Err() != nil {
			return empty, registryCensusFailure{"census", "deadline"}
		}
		if err != nil {
			var fault registryCensusFailure
			if errors.As(err, &fault) {
				return empty, fault
			}
			return empty, registryCensusFailure{"request", "request_unproved"}
		}
		if resp == nil || resp.Meta == nil || resp.Meta.Total < 0 {
			return empty, registryCensusFailure{"page", "page_total"}
		}
		if total < 0 {
			total = resp.Meta.Total
		} else if total != resp.Meta.Total {
			return empty, registryCensusFailure{"page", "page_total"}
		}
		if total > registryCensusLimit*registryCensusMaxPages {
			return empty, registryCensusFailure{"page", "page_bound"}
		}
		remaining := total - (page-1)*registryCensusLimit
		if remaining < 0 || len(tags) != min(remaining, registryCensusLimit) {
			return empty, registryCensusFailure{"page", "page_total"}
		}
		last := max(1, (total+registryCensusLimit-1)/registryCensusLimit)
		if !registryCensusLinks(r, resp.Links, page, last) {
			return empty, registryCensusFailure{"page", "page_links"}
		}
		for _, row := range tags {
			if row == nil {
				return empty, registryCensusFailure{"page", "row_shape"}
			}
			// The guarded raw transport rejects every supplied empty,
			// null, aliased or foreign scope echo. The SDK's empty string
			// therefore means omitted here; scope is the verified named
			// request, not a guessed or provider-controlled default.
			if (row.RegistryName != "" && row.RegistryName != r.registry) ||
				(row.Repository != "" && row.Repository != r.repository) {
				return empty, registryCensusFailure{"page", "row_scope_mismatch"}
			}
			if !registryTagPattern.MatchString(row.Tag) {
				return empty, registryCensusFailure{"page", "row_tag_invalid"}
			}
			if !registryDigestPattern.MatchString(row.ManifestDigest) {
				return empty, registryCensusFailure{"page", "row_digest_invalid"}
			}
			if seen[row.Tag] {
				return empty, registryCensusFailure{"page", "row_duplicate"}
			}
			seen[row.Tag] = true
			digests[row.ManifestDigest] = true
			entry := registryInventoryRow{Tag: row.Tag, ManifestDigest: row.ManifestDigest}
			if !row.UpdatedAt.IsZero() {
				stamp := row.UpdatedAt.UTC().Format(time.RFC3339Nano)
				entry.UpdatedAt = &stamp
			}
			result.Rows = append(result.Rows, entry)
		}
		if page == last {
			if len(seen) != total {
				return empty, registryCensusFailure{"page", "page_total"}
			}
			result.Total = total
			if ctx.Err() != nil {
				return empty, registryCensusFailure{"census", "deadline"}
			}
			sort.Slice(result.Rows, func(i, j int) bool { return result.Rows[i].Tag < result.Rows[j].Tag })
			result.UniqueDigests = len(digests)
			result.ObservedAt = observedAt
			if ctx.Err() != nil {
				return empty, registryCensusFailure{"census", "deadline"}
			}
			return result, nil
		}
	}
	return empty, registryCensusFailure{"page", "page_bound"}
}

func registryCensusLinks(r guardedRegistryRequest, links *godo.Links, page, last int) bool {
	if links == nil || links.Pages == nil {
		return page == last
	}
	p := links.Pages
	valid := func(raw string, expected int) bool {
		if raw == "" {
			return true
		}
		u, err := url.Parse(raw)
		if err != nil || u.Scheme != "https" || u.Host != "api.digitalocean.com" || u.User != nil ||
			u.Fragment != "" || u.EscapedPath() != registryTagsPath(r) {
			return false
		}
		q, err := url.ParseQuery(u.RawQuery)
		if err != nil || len(q["page"]) != 1 || q.Get("page") != strconv.Itoa(expected) {
			return false
		}
		// Some official pagination links omit per_page. Links are only
		// evidence of the numeric page, never followed; every actual SDK
		// request independently pins per_page=200. If supplied, the link
		// must agree, and no extra query key is allowed.
		if len(q) == 1 {
			return true
		}
		return len(q) == 2 && len(q["per_page"]) == 1 && q.Get("per_page") == strconv.Itoa(registryCensusLimit)
	}
	if (page < last) != (p.Next != "") || (page == 1 && p.Prev != "") {
		return false
	}
	return valid(p.Next, page+1) && valid(p.Prev, page-1) && valid(p.First, 1) && valid(p.Last, last)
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
