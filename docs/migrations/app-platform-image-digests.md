# App Platform immutable image selectors

The declarative App Platform driver accepts either a legacy image tag or a
SHA-256 digest. Existing tag syntax and the unqualified `latest` default
continue to work. Use a digest to request immutable image content, including
for migration jobs:

```yaml
image: registry.digitalocean.com/example-registry/application@sha256:<64-lowercase-hex>
jobs:
  - name: migrate
    kind: pre_deploy
    image: registry.digitalocean.com/example-registry/migrations@sha256:<64-lowercase-hex>
  - name: migration-postflight
    kind: post_deploy
    image: registry.digitalocean.com/example-registry/migrations@sha256:<64-lowercase-hex>
```

The equivalent structured `image` is
`{registry_type: DOCR, repository: application, digest: "sha256:<64-lowercase-hex>"}`.
Do not supply a tag with a digest, even an empty tag. Explicit malformed image
selectors now fail instead of becoming a tag or silently disappearing from a
configured job, worker or sidecar. Digest references use the documented
single namespace/repository forms, including bare Docker Hub namespace/repository;
unknown hosts and unsupported nested paths are rejected rather than truncated.
For structured GHCR/Docker Hub images, provide the explicit namespace in
`registry`; for DOCR the account registry remains implicit on the wire. A digest-pinned flat DOCR reference must successfully verify that the named
registry is the actual account registry. An identity mismatch, missing registry
client or unavailable/empty identity lookup fails plan/create/update before
mutation. An explicitly implicit DOCR map does not impose that new named
registry requirement. A component with no image field retains
its existing source-build behavior.

Job and worker drift fingerprints now include the canonical image selector,
in addition to existing kind and environment fingerprints. They still exclude
registry credentials and expose no environment values. Refresh existing
resources before reviewing a saved plan; legacy hashes may cause a one-time
update where configured images are present. Missing legacy component hashes
cannot establish a no-op for an explicitly digest-pinned component. Sibling
sidecar services have separate name-indexed image-selector hashes; older state
without these hashes does not trigger a tag-only change, but cannot prove a
sidecar digest is current. There is no new sidecar environment drift rule.

DOCR digest presence checks use the repository manifest inventory for the main
service, migration jobs, other jobs, workers and sidecars, not tags;
as with the existing tag preflight, incomplete inventory or API errors leave
final enforcement to App Platform. Review independent registry provenance and
active deployment evidence for sensitive releases.

Desired App Platform image readback preserves the digest. The existing
`active_deployment_image_digests` output now includes explicitly reported
migration job digests under `jobs`, in addition to services and workers. This
is image selection evidence from the active deployment spec, **not** proof
that a migration or job completed successfully. Verify deployment and job
outcomes separately. The existing driver update remains a declarative full
AppSpec update, not a lossless image-selector-only update.
