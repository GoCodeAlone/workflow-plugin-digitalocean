package internal

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/GoCodeAlone/workflow-plugin-digitalocean/internal/drivers"
	"github.com/digitalocean/godo"
	"golang.org/x/oauth2"
)

const inspectBodyLimit = 1 << 20

var errInspect = errors.New("digitalocean inspect: invalid or unavailable observation")
var errInspectArgs = errors.New("digitalocean inspect: expected account, droplets-by-tag TAG, image SLUG, size SLUG, or droplet ID")

// RunInspectCLI is the plugin's read-only CLI entrypoint. Credentials are
// supplied by the caller's environment, not command arguments or stdout.
func RunInspectCLI(ctx context.Context, args []string, token string, out io.Writer) error {
	if !validInspectArgs(args) {
		return errInspectArgs
	}
	if token == "" || strings.TrimSpace(token) != token {
		return errInspect
	}
	transport := &oauth2.Transport{Source: &tokenSource{token: token}, Base: http.DefaultTransport}
	return runInspect(ctx, args, transport, out)
}

// The same godo SDK as the IaC provider, but an intentionally closed
// read-only transport: no redirects, writes, arbitrary base URLs, debug
// logging, unbounded response bodies, or raw error text at the CLI boundary.
func runInspect(ctx context.Context, args []string, base http.RoundTripper, out io.Writer) error {
	if !validInspectArgs(args) {
		return errInspectArgs
	}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	client := godo.NewClient(&http.Client{
		Transport:     inspectTransport{base: base},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Timeout:       20 * time.Second,
	})
	result, err := inspect(ctx, client, args)
	if err != nil || ctx.Err() != nil {
		return errInspect
	}
	data, err := json.Marshal(result)
	if err != nil || len(data)+1 > inspectBodyLimit {
		return errInspect
	}
	data = append(data, '\n')
	n, err := out.Write(data)
	if err != nil || n != len(data) {
		return errInspect
	}
	return nil
}

type inspectTransport struct {
	base http.RoundTripper
	// Empty origin retains the fixed public API used by the plugin CLI.
	// The existing initialized SDK client supplies its trusted origin only
	// for internal typed inventory reads (no CLI or config URL override).
	originScheme, originHost, onlyPath string
}

func (t inspectTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	scheme, host := "https", "api.digitalocean.com"
	if t.originScheme != "" && t.originHost != "" {
		scheme, host = t.originScheme, t.originHost
	}
	if req.Method != http.MethodGet || req.URL.Scheme != scheme || req.URL.Host != host || req.URL.User != nil ||
		(t.onlyPath != "" && req.URL.Path != t.onlyPath) {
		return nil, errInspect
	}
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		return nil, errInspect
	}
	if resp == nil || resp.Body == nil {
		return nil, errInspect
	}
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, inspectBodyLimit+1))
	closeErr := resp.Body.Close()
	if readErr != nil || closeErr != nil || len(body) > inspectBodyLimit {
		return nil, errInspect
	}
	// SDK Decode accepts a first JSON document. Reject trailing data and
	// ambiguous duplicate keys before the SDK interprets typed records.
	if !validInspectJSON(body) {
		return nil, errInspect
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(body, &fields) != nil {
		return nil, errInspect
	}
	if resp.StatusCode == http.StatusNotFound {
		var id string
		if json.Unmarshal(fields["id"], &id) != nil || id != "not_found" {
			return nil, errInspect
		}
	} else if resp.StatusCode == http.StatusOK {
		switch req.URL.Path {
		case "/v2/droplets", "/v2/sizes", "/v2/spaces/keys":
			// Meta.Total's Go zero value alone cannot prove a complete
			// census. Inspection requires an explicit integer on every page.
			var meta map[string]json.RawMessage
			var total *int
			if json.Unmarshal(fields["meta"], &meta) != nil ||
				json.Unmarshal(meta["total"], &total) != nil || total == nil || *total < 0 {
				return nil, errInspect
			}
		}
	} else {
		return nil, errInspect
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	return resp, nil
}

func validInspectJSON(body []byte) bool {
	if !utf8.Valid(body) {
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	first, err := dec.Token()
	if err != nil || first != json.Delim('{') || !inspectJSONContainer(dec, '{', 0) {
		return false
	}
	_, err = dec.Token()
	return errors.Is(err, io.EOF)
}

// Match encoding/json's Unicode case-fold equivalence without quadratic
// comparisons over an attacker-controlled object.
func foldInspectKey(name string) string {
	var b strings.Builder
	for _, r := range name {
		minimum := r
		for next := unicode.SimpleFold(r); next != r; next = unicode.SimpleFold(next) {
			if next < minimum {
				minimum = next
			}
		}
		b.WriteRune(minimum)
	}
	return b.String()
}

func inspectJSONContainer(dec *json.Decoder, kind json.Delim, depth int) bool {
	if depth >= 64 {
		return false
	}
	seen := make(map[string]bool)
	for dec.More() {
		if kind == '{' {
			key, err := dec.Token()
			name, ok := key.(string)
			folded := foldInspectKey(name)
			if err != nil || !ok || seen[folded] {
				return false
			}
			seen[folded] = true
		}
		value, err := dec.Token()
		if err != nil {
			return false
		}
		if child, ok := value.(json.Delim); ok {
			if (child != '{' && child != '[') || !inspectJSONContainer(dec, child, depth+1) {
				return false
			}
		}
	}
	end, err := dec.Token()
	return err == nil && ((kind == '{' && end == json.Delim('}')) || (kind == '[' && end == json.Delim(']')))
}

func validInspectArgs(args []string) bool {
	if len(args) == 1 {
		return args[0] == "account"
	}
	if len(args) != 2 {
		return false
	}
	switch args[0] {
	case "droplets-by-tag":
		return inspectSelector(args[1], true)
	case "image", "size":
		return inspectSelector(args[1], false)
	case "droplet":
		_, ok := inspectID(args[1])
		return ok
	default:
		return false
	}
}

func inspectSelector(s string, tag bool) bool {
	if len(s) == 0 || len(s) > 255 {
		return false
	}
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' ||
			(tag && ((r >= 'A' && r <= 'Z') || r == '_' || r == ':')) {
			continue
		}
		return false
	}
	return true
}

func inspectID(raw string) (int, bool) {
	n, err := strconv.Atoi(raw)
	return n, err == nil && n > 0 && int64(n) <= 9007199254740991 && strconv.Itoa(n) == raw
}

type inspectTeam struct {
	UUID string `json:"uuid"`
}
type inspectAccount struct {
	Status string      `json:"status"`
	Team   inspectTeam `json:"team"`
}
type inspectImage struct {
	ID      int      `json:"id"`
	Slug    string   `json:"slug"`
	Status  string   `json:"status"`
	Regions []string `json:"regions"`
}
type inspectSlug struct {
	Slug string `json:"slug"`
}
type inspectNumericID struct {
	ID int `json:"id"`
}
type inspectDroplet struct {
	ID        int              `json:"id"`
	Name      string           `json:"name"`
	Size      inspectSlug      `json:"size"`
	Region    inspectSlug      `json:"region"`
	Image     inspectNumericID `json:"image"`
	Created   string           `json:"created_at"`
	Tags      []string         `json:"tags"`
	VolumeIDs []string         `json:"volume_ids"`
	BackupIDs []int            `json:"backup_ids"`
	Features  []string         `json:"features"`
}
type inspectSize struct {
	Slug         string   `json:"slug"`
	Available    bool     `json:"available"`
	VCPUs        int      `json:"vcpus"`
	Memory       int      `json:"memory"`
	Disk         int      `json:"disk"`
	Regions      []string `json:"regions"`
	PriceHourly  float64  `json:"price_hourly"`
	PriceMonthly float64  `json:"price_monthly"`
}
type inspectMeta struct {
	Total int `json:"total"`
}

func projectInspectDroplet(d *godo.Droplet) (inspectDroplet, error) {
	if d == nil || d.ID <= 0 || int64(d.ID) > 9007199254740991 || d.Name == "" ||
		d.Size == nil || d.Size.Slug == "" || (d.SizeSlug != "" && d.SizeSlug != d.Size.Slug) ||
		d.Region == nil || d.Region.Slug == "" || d.Image == nil || d.Image.ID <= 0 || int64(d.Image.ID) > 9007199254740991 ||
		d.Tags == nil || d.VolumeIDs == nil || d.BackupIDs == nil || d.Features == nil {
		return inspectDroplet{}, errInspect
	}
	if _, err := time.Parse(time.RFC3339, d.Created); err != nil {
		return inspectDroplet{}, errInspect
	}
	return inspectDroplet{d.ID, d.Name, inspectSlug{d.Size.Slug}, inspectSlug{d.Region.Slug},
		inspectNumericID{d.Image.ID}, d.Created, d.Tags, d.VolumeIDs, d.BackupIDs, d.Features}, nil
}

func inspect(ctx context.Context, c *godo.Client, args []string) (any, error) {
	switch args[0] {
	case "account":
		a, _, err := c.Account.Get(ctx)
		if err != nil || a == nil || a.Team == nil || a.Team.UUID == "" || a.Status == "" {
			return nil, errInspect
		}
		return struct {
			Account inspectAccount `json:"account"`
		}{inspectAccount{a.Status, inspectTeam{a.Team.UUID}}}, nil
	case "image":
		i, _, err := c.Images.GetBySlug(ctx, args[1])
		if err != nil || i == nil || i.ID <= 0 || int64(i.ID) > 9007199254740991 || i.Slug != args[1] || i.Status == "" || i.Regions == nil {
			return nil, errInspect
		}
		return struct {
			Image inspectImage `json:"image"`
		}{inspectImage{i.ID, i.Slug, i.Status, i.Regions}}, nil
	case "size":
		s, err := drivers.LookupDropletSize(ctx, c.Sizes, args[1])
		if err != nil || s == nil || s.Vcpus <= 0 || s.Memory <= 0 || s.Disk <= 0 ||
			s.Regions == nil || s.PriceHourly <= 0 || s.PriceMonthly <= 0 ||
			math.IsNaN(s.PriceHourly) || math.IsInf(s.PriceHourly, 0) ||
			math.IsNaN(s.PriceMonthly) || math.IsInf(s.PriceMonthly, 0) {
			return nil, errInspect
		}
		return struct {
			Sizes []inspectSize `json:"sizes"`
			Meta  inspectMeta   `json:"meta"`
		}{[]inspectSize{{s.Slug, s.Available, s.Vcpus, s.Memory, s.Disk, s.Regions, s.PriceHourly, s.PriceMonthly}}, inspectMeta{1}}, nil
	case "droplet":
		id, _ := inspectID(args[1])
		d, _, err := c.Droplets.Get(ctx, id)
		if err != nil {
			var api *godo.ErrorResponse
			// The closed transport already requires the actual provider 404
			// object with id=not_found. No list or arbitrary error is absence.
			if errors.As(err, &api) && api.Response != nil && api.Response.StatusCode == http.StatusNotFound {
				return struct {
					ID         string `json:"id"`
					ProviderID string `json:"provider_id"`
				}{"not_found", args[1]}, nil
			}
			return nil, errInspect
		}
		if d == nil || d.ID != id {
			return nil, errInspect
		}
		row, err := projectInspectDroplet(d)
		if err != nil {
			return nil, err
		}
		return struct {
			Droplet inspectDroplet `json:"droplet"`
		}{row}, nil
	case "droplets-by-tag":
		return inspectDropletsByTag(ctx, c, args[1])
	default:
		return nil, errInspectArgs
	}
}

func inspectDropletsByTag(ctx context.Context, c *godo.Client, tag string) (any, error) {
	rows := make([]inspectDroplet, 0)
	seen := make(map[int]bool)
	total := -1
	for page := 1; page <= 8; page++ {
		droplets, response, err := c.Droplets.ListByTag(ctx, tag, &godo.ListOptions{Page: page, PerPage: 200})
		if err != nil || droplets == nil || len(droplets) > 200 || response == nil || response.Meta == nil ||
			response.Meta.Total < 0 || response.Meta.Total > 1600 {
			return nil, errInspect
		}
		if total < 0 {
			total = response.Meta.Total
		}
		if total != response.Meta.Total || len(rows)+len(droplets) > total {
			return nil, errInspect
		}
		for i := range droplets {
			d := &droplets[i]
			if seen[d.ID] || !slices.Contains(d.Tags, tag) {
				return nil, errInspect
			}
			row, err := projectInspectDroplet(d)
			if err != nil {
				return nil, err
			}
			seen[d.ID] = true
			rows = append(rows, row)
		}
		next := ""
		if response.Links != nil && response.Links.Pages != nil {
			next = response.Links.Pages.Next
		}
		if next == "" {
			if len(rows) != total {
				return nil, errInspect
			}
			return struct {
				Droplets []inspectDroplet `json:"droplets"`
				Meta     inspectMeta      `json:"meta"`
			}{rows, inspectMeta{total}}, nil
		}
		if len(droplets) == 0 || len(rows) >= total || !drivers.ValidCatalogNext(next, "/v2/droplets", tag, page, 200) {
			return nil, errInspect
		}
	}
	return nil, errInspect
}
