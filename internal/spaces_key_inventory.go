package internal

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/GoCodeAlone/workflow-plugin-digitalocean/internal/drivers"
	"github.com/GoCodeAlone/workflow/interfaces"
	"github.com/digitalocean/godo"
)

const spacesInventoryPages = 8
const spacesInventoryPerPage = 200

var errSpacesInventory = errors.New("digitalocean: complete Spaces key inventory unavailable")

// spacesInventoryClient uses the initialized provider's existing SDK
// authentication and trusted endpoint. It never changes that client, follows
// a provider-supplied continuation URL, or adds credentials. The closed
// inspection transport validates the actual HTTP body before godo's typed
// decoder so a missing meta.total is not mistaken for an empty inventory.
func spacesInventoryClient(source *godo.Client) (*godo.Client, error) {
	if source == nil || source.HTTPClient == nil || source.BaseURL == nil ||
		source.BaseURL.Host == "" || source.BaseURL.User != nil ||
		(source.BaseURL.Scheme != "https" && source.BaseURL.Scheme != "http") ||
		(source.BaseURL.Path != "" && source.BaseURL.Path != "/") ||
		source.BaseURL.RawQuery != "" || source.BaseURL.Fragment != "" {
		return nil, errSpacesInventory
	}
	base := source.HTTPClient.Transport
	// The provider debug wrapper reads and logs raw error bodies. Inventory
	// must stay bounded and sanitized even if global API debugging is set.
	if debug, ok := base.(*loggingRoundTripper); ok {
		base = debug.base
	}
	if base == nil {
		base = http.DefaultTransport
	}
	client := godo.NewClient(&http.Client{
		Transport: inspectTransport{
			base: base, originScheme: source.BaseURL.Scheme,
			originHost: source.BaseURL.Host, onlyPath: "/v2/spaces/keys",
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Timeout:       20 * time.Second,
	})
	origin := *source.BaseURL
	client.BaseURL = &origin
	client.UserAgent = source.UserAgent
	return client, nil
}

// Spaces access keys are opaque credential IDs, not arbitrary URL path
// fragments. Accept the SDK's alphanumeric IDs and standard safe separators
// without interpreting their shape as ownership.
func validSpacesInventoryID(id string) bool {
	if len(id) == 0 || len(id) > 255 {
		return false
	}
	for _, r := range id {
		if (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') ||
			(r >= '0' && r <= '9') || r == '-' || r == '_' {
			continue
		}
		return false
	}
	return true
}

// Absent or empty grants preserve the existing omitted-metadata shape (not
// evidence that a key has no permissions). If grants are supplied, every
// entry must be a valid typed permission and scope.
func validSpacesInventoryGrants(grants []*godo.Grant) bool {
	for _, grant := range grants {
		if grant == nil {
			return false
		}
		switch grant.Permission {
		case godo.SpacesKeyRead, godo.SpacesKeyReadWrite:
			if grant.Bucket == "" || strings.TrimSpace(grant.Bucket) != grant.Bucket {
				return false
			}
		case godo.SpacesKeyFullAccess:
			if grant.Bucket != "" {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// enumerateAllSpacesKeys is the authoritative typed inventory used by
// audit/prune/orphan consumers. A successful result means every bounded
// page was validated; any incomplete or ambiguous observation returns no
// rows. This is an observation, not deletion authorization or a snapshot
// against concurrent provider changes.
func (p *DOProvider) enumerateAllSpacesKeys(ctx context.Context) ([]*interfaces.ResourceOutput, error) {
	client, err := spacesInventoryClient(p.client)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	all := make([]*interfaces.ResourceOutput, 0)
	seen := make(map[string]bool)
	total, projectedBytes := -1, 0
	for page := 1; page <= spacesInventoryPages; page++ {
		if ctx.Err() != nil {
			return nil, errSpacesInventory
		}
		keys, resp, err := client.SpacesKeys.List(ctx, &godo.ListOptions{Page: page, PerPage: spacesInventoryPerPage})
		if err != nil || keys == nil || len(keys) > spacesInventoryPerPage || resp == nil ||
			resp.Meta == nil || resp.Meta.Total < 0 || resp.Meta.Total > spacesInventoryPages*spacesInventoryPerPage {
			return nil, errSpacesInventory
		}
		if total < 0 {
			total = resp.Meta.Total
		}
		if total != resp.Meta.Total || len(all)+len(keys) > total {
			return nil, errSpacesInventory
		}
		for _, key := range keys {
			if key == nil || !validSpacesInventoryID(key.AccessKey) || key.Name == "" || seen[key.AccessKey] || !validSpacesInventoryGrants(key.Grants) {
				return nil, errSpacesInventory
			}
			if _, err := time.Parse(time.RFC3339, key.CreatedAt); err != nil {
				return nil, errSpacesInventory
			}
			seen[key.AccessKey] = true
			outputs := map[string]any{
				"name": key.Name, "access_key": key.AccessKey, "created_at": key.CreatedAt,
			}
			if grants := grantsToMaps(key.Grants); grants != nil {
				outputs["grants"] = grants
			}
			out := &interfaces.ResourceOutput{
				Name: key.Name, Type: "infra.spaces_key", ProviderID: key.AccessKey,
				Outputs: outputs, Sensitive: map[string]bool{"access_key": true}, Status: "active",
			}
			// Preserve only the existing typed projection, never the raw body
			// or one-time secret_key; bound aggregate output before returning.
			data, err := json.Marshal(out)
			if err != nil || len(data)+1 > inspectBodyLimit-projectedBytes {
				return nil, errSpacesInventory
			}
			projectedBytes += len(data) + 1
			all = append(all, out)
		}
		next := ""
		if resp.Links != nil && resp.Links.Pages != nil {
			next = resp.Links.Pages.Next
		}
		if next == "" {
			if len(all) != total || ctx.Err() != nil {
				return nil, errSpacesInventory
			}
			return all, nil
		}
		if len(keys) == 0 || len(all) >= total ||
			!drivers.ValidCatalogNext(next, "/v2/spaces/keys", "", page, spacesInventoryPerPage) {
			return nil, errSpacesInventory
		}
	}
	return nil, errSpacesInventory
}
