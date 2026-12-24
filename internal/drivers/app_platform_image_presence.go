package drivers

import (
	"context"
	"fmt"
	"strings"

	"github.com/GoCodeAlone/workflow/interfaces"
	"github.com/digitalocean/godo"
)

// verifyImagePresentInDOCR is a conservative pre-flight that returns an
// interfaces.ErrImageNotInRegistry-wrapping error when imageRef is a DOCR
// reference whose tag is absent from the registry. For non-DOCR refs,
// unparseable refs, or optional DOCR presence API errors, it returns nil.
// Explicitly named DOCR digest references require verified account-registry
// identity before dropping the registry name for the App Platform wire API.
//
// The conservative behavior is intentional: false-negatives (mistakenly
// flagging a present image as missing) would block valid deploys; better
// to let the real apply error surface.
func verifyImagePresentInDOCR(ctx context.Context, regClient RegistryClient, imageRef string) error {
	// ParseImageRef handles the DOCR convention: for
	// "registry.digitalocean.com/<reg>/<repo>:<tag>" the middle path segment
	// (registry name) is discarded and spec.Repository is the FINAL path
	// segment (e.g. "core-dump-server"), which is exactly what
	// RegistryService.ListRepositoryTags expects as its repository arg.
	// Registry name is fetched separately via RegistryService.Get below.
	spec, err := ParseImageRef(imageRef)
	if err != nil || spec == nil {
		return nil // unparseable: skip
	}
	return verifyImageSpecPresentInDOCR(ctx, regClient, spec, imageRef)
}

// verifyImageConfigPresentInDOCR accepts spec.Config and checks image presence
// for both string and map[string]any image config forms. This covers the full
// config surface that imageSpecFromConfig handles (see app_platform_buildspec.go).
// Non-DOCR and parse errors leave validation to the build spec. Optional
// inventory errors retain conservative behavior, but an explicitly named
// digest requires successful account-registry identity verification.
func verifyImageConfigPresentInDOCR(ctx context.Context, regClient RegistryClient, cfg map[string]any) error {
	// Preserve the established primary-image tag preflight. Explicit digest
	// selectors on each declared component deserve the same manifest check;
	// leave legacy child tag behavior untouched.
	verify := func(component map[string]any, digestOnly bool) error {
		spec, err := imageSpecFromConfig(component)
		if err != nil || spec == nil || (digestOnly && spec.Digest == "") {
			return nil // validation is separately performed by Diff/buildAppSpec
		}
		var explicitRef string
		if spec.Digest != "" {
			explicitRef, _ = component["image"].(string)
		}
		return verifyImageSpecPresentInDOCR(ctx, regClient, spec, explicitRef)
	}
	if err := verify(cfg, false); err != nil {
		return err
	}
	for _, key := range []string{"jobs", "workers", "sidecars"} {
		components, _ := cfg[key].([]any)
		for _, item := range components {
			component, _ := item.(map[string]any)
			if err := verify(component, true); err != nil {
				return fmt.Errorf("app platform %s digest preflight: %w", key, err)
			}
		}
	}
	return nil
}

// verifyImageSpecPresentInDOCR performs the actual DOCR selector lookup for a
// pre-parsed godo.ImageSourceSpec. imageRef carries an explicitly declared
// registry name for digest identity verification as well as diagnostic context.
func verifyImageSpecPresentInDOCR(ctx context.Context, regClient RegistryClient, spec *godo.ImageSourceSpec, imageRef string) error {
	if spec.RegistryType != godo.ImageSourceSpecRegistryType_DOCR {
		return nil // only DOCR is checked
	}
	// App Platform requires an implicit account DOCR registry on the wire.
	// The declared registry must be independently verified before discarding
	// its name. An absent/unavailable lookup cannot authorize substitution.
	namedDigest := spec.Digest != "" && strings.HasPrefix(imageRef, "registry.digitalocean.com/")
	if regClient == nil {
		if namedDigest {
			return fmt.Errorf("declared DOCR digest registry identity could not be verified")
		}
		return nil
	}
	reg, _, err := regClient.Get(ctx)
	if err != nil || reg == nil || reg.Name == "" {
		if namedDigest {
			// Do not expose raw registry API errors/credential data.
			return fmt.Errorf("declared DOCR digest registry identity could not be verified")
		}
		return nil // legacy tag or explicitly implicit registry
	}
	if namedDigest {
		parts := strings.SplitN(imageRef, "/", 3)
		if len(parts) != 3 || parts[1] != reg.Name {
			return fmt.Errorf("declared DOCR digest registry does not match the account registry")
		}
	}
	// The existing preflight is deliberately conservative on API failures.
	// A digest can be present without any tag, so use the actual manifest API
	// rather than comparing a digest selector (empty Tag) to repository tags.
	manifestClient, canListManifests := regClient.(interface {
		ListRepositoryManifests(context.Context, string, string, *godo.ListOptions) ([]*godo.RepositoryManifest, *godo.Response, error)
	})
	if spec.Digest != "" && !canListManifests {
		return nil
	}
	// Paginate through the selector inventory (up to 200 entries per page).
	opts := &godo.ListOptions{Page: 1, PerPage: 200}
	for {
		var resp *godo.Response
		if spec.Digest != "" {
			manifests, response, err := manifestClient.ListRepositoryManifests(ctx, reg.Name, spec.Repository, opts)
			if err != nil {
				return nil // conservative
			}
			resp = response
			for _, manifest := range manifests {
				if manifest != nil && manifest.Digest == spec.Digest &&
					(manifest.RegistryName == "" || manifest.RegistryName == reg.Name) &&
					(manifest.Repository == "" || manifest.Repository == spec.Repository) {
					return nil
				}
			}
		} else {
			tags, response, err := regClient.ListRepositoryTags(ctx, reg.Name, spec.Repository, opts)
			if err != nil {
				return nil // conservative
			}
			resp = response
			for _, t := range tags {
				if t != nil && t.Tag == spec.Tag {
					return nil
				}
			}
		}
		if resp == nil || resp.Links == nil || resp.Links.IsLastPage() {
			break
		}
		opts.Page++
		if opts.Page > 10 {
			// Safety cap: 10 pages * 200/page = 2k tags. Beyond this, fail-open
			// (any real DOCR repo holds far fewer; cap protects against an
			// accidentally infinite loop from a misbehaving Links header).
			return nil
		}
	}
	label := imageRef
	if label == "" {
		label = formatImageSpec(spec)
	}
	return fmt.Errorf("image %q not found in DOCR repo %q: %w",
		label, spec.Repository, interfaces.ErrImageNotInRegistry)
}
