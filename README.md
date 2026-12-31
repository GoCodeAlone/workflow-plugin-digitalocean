# workflow-plugin-digitalocean

> ✅ **Verified** — used in production at **buymywishlist, core-dump, workflow-compute**. This plugin has been validated end-to-end in a merged main-branch wfctl.yaml of an active GoCodeAlone project.

DigitalOcean IaC provider for the [GoCodeAlone/workflow](https://github.com/GoCodeAlone/workflow) engine. Manages App Platform, App Platform domains, DOKS, databases, Redis cache, load balancers, VPC, firewall, DNS, Spaces, DOCR, certificates, Droplets, Block Storage volumes, IAM (declared), and API gateway resources via `wfctl infra`.

## Supported resource types

| Type | Description |
|------|-------------|
| `infra.container_service` | DigitalOcean App Platform service |
| `infra.app_domain` | App Platform domain binding |
| `infra.k8s_cluster` | DigitalOcean Kubernetes (DOKS) |
| `infra.database` | Managed database (PostgreSQL, MySQL, Redis, MongoDB) |
| `digitalocean.database_user` | Parent-bound managed database user with explicit credential rotation |
| `infra.cache` | Managed Redis cache |
| `infra.load_balancer` | Load balancer |
| `infra.vpc` | Virtual Private Cloud |
| `infra.firewall` | Cloud firewall (Droplet/DOKS tag-based) |
| `infra.dns` | DNS domain, records, and targeted stale-record removal |
| `infra.storage` | Spaces object storage |
| `infra.registry` | DigitalOcean Container Registry (DOCR) |
| `infra.certificate` | TLS certificate |
| `infra.droplet` | Droplet (VM) |
| `infra.volume` | Block Storage volume |
| `infra.iam_role` | IAM role (declarative) |
| `infra.api_gateway` | API gateway |

`digitalocean.database_user` is a provider-owned resource type. wfctl v0.86.1
supports its driver and saved-plan execution, but its YAML desired-resource
discovery currently omits provider-specific types. Before applying a YAML plan,
verify that every declared resource appears; do not accept an incomplete plan.
Generic host discovery needs an upstream correction, not a provider type alias.

## Quick start

See [`examples/minimal/config.yaml`](examples/minimal/config.yaml) for a minimal working configuration.

```sh
wfctl infra plan   --env staging
wfctl infra apply  --env staging
```

## Read-only infrastructure inspection

Use an installed, checksum-verified provider plugin through `wfctl plugin run`
to inspect current DigitalOcean metadata without a Workflow project or direct
API integration. Supply `DIGITALOCEAN_TOKEN` through the caller's protected
environment with only the read permissions required for the selected operation.

```sh
wfctl plugin run workflow-plugin-digitalocean -- digitalocean inspect account
wfctl plugin run workflow-plugin-digitalocean -- digitalocean inspect droplets-by-tag "$RESOURCE_TAG"
wfctl plugin run workflow-plugin-digitalocean -- digitalocean inspect image "$IMAGE_SLUG"
wfctl plugin run workflow-plugin-digitalocean -- digitalocean inspect size "$SIZE_SLUG"
wfctl plugin run workflow-plugin-digitalocean -- digitalocean inspect droplet "$DROPLET_ID"
```

Each successful command writes one bounded JSON object to stdout:

- `account`: observed account status and team UUID.
- `droplets-by-tag`: complete bounded census of the exact tag, with
  `droplets` and `meta.total`; incomplete or contradictory pages fail.
- `image`: exact observed image ID, slug, status and available regions.
- `size`: one exact selected row in `sizes` and `meta.total: 1`, after
  checking the entire bounded catalog for completeness and unique slugs.
  The row includes availability, regions, CPU, memory, disk and live hourly
  and monthly USD prices. The total describes the returned selection.
- `droplet`: exact numeric ID, name, size, region, image, creation time,
  tags, volume IDs, backup IDs and features. An exact provider HTTP 404 with
  `id: "not_found"` instead returns
  `{"id":"not_found","provider_id":"<requested ID>"}`.

Unknown, incomplete, malformed, forbidden or failed observations return a
nonzero exit status, not an absence result. These commands never create,
change or delete resources, and do not print raw provider response bodies or
credentials. The caller must still verify its expected account, resource
identity, prices, and other policy constraints against the observation.
A catalog or resource observation is not authorization to mutate it later.

## Guarded existing-app image operations

The registered provider CLI can inspect an app's desired and independently
read active deployment identities, complete spec digests, health counts and
instance names without emitting opaque app environment or credential values.

```sh
wfctl plugin run workflow-plugin-digitalocean -- digitalocean app-image observe --app "$APP_ID"
wfctl plugin run workflow-plugin-digitalocean -- digitalocean app-image observe --app "$APP_ID" --deployment "$PREVIOUS_DEPLOYMENT_ID"
wfctl plugin run workflow-plugin-digitalocean -- digitalocean app-image plan --intent intent.json > reviewed-plan.json
# Execute only after independent approval and while holding the owner writer fence.
wfctl plugin run workflow-plugin-digitalocean -- digitalocean app-image apply --intent intent.json --review reviewed-plan.json
```

The intent is an exact typed JSON object with `app_id`,
`active_deployment_id`, `expected_spec_sha256`, and one or more `targets`.
Each target names an existing service or worker with `kind` (`services` or
`workers`), `name`, `registry_type`, `registry`, `repository`,
`expected_digest` and `next_digest`. An optional `env_pin` specifies only
one existing nonsecret GENERAL runtime digest using `component_kind`,
`component_name`, `key`, `expected_sha256` and `next_sha256`.
It must not shadow an app-level or component variable, add a variable, or
change secret values. Only the reviewed immutable image and digest pin
selectors change. The canonical spec digest domain is sorted UTF-8 JSON with
a final LF; unsupported nonintegral or out-of-range numbers refuse.

Apply re-reads the exact app and independently selected active deployment
before one PUT. It does not retry an unconfirmed update, claim provider-side
CAS, or substitute its acknowledgment for a healthy deployment and complete
replica observation. The owner must serialize competing writers, verify its
exact app policy, and independently observe the new active deployment.
Read-only and mutation credentials should be separately scoped.

## App Platform outputs

`infra.container_service` reads expose App Platform ingress and deployment
snapshot fields through `wfctl infra refresh-outputs` and `wfctl infra
outputs`. Hosts should use these provider-owned outputs for staging URL and
readiness decisions instead of calling DigitalOcean App Platform APIs directly.

Key output fields include:

| Output | Description |
|--------|-------------|
| `live_url` | App Platform live URL. |
| `default_ingress` | Default App Platform ingress URL. |
| `active_deployment_id`, `active_deployment_phase` | Current active deployment slot when present. |
| `in_progress_deployment_id`, `in_progress_deployment_phase` | Current in-progress deployment slot when present. |
| `pending_deployment_id`, `pending_deployment_phase` | Current pending deployment slot when present. |
| `image` | Desired AppSpec's first service image, used for reconciliation. |
| `active_deployment_image_refs` | Active deployment spec's services/workers mapped by exact component name to canonical image refs. |
| `active_deployment_image_refs_source` | `active_deployment.spec` when active image refs are available. |

Active refs and their source are omitted without an identified `ACTIVE`
deployment and its embedded spec. Digest-based images, unknown registry types,
and DOCR images missing a registry namespace are omitted rather than assigned
a guessed ref. Tags identify the deployment spec, not a resolved content digest.
Readiness consumers must require the source, their configured components, and
settled deployment slots; desired `image` is not active-image evidence.

## App Platform workers

For long-running background processes that should run with an App Platform
service, declare them as nested `workers` on the parent `infra.container_service`.
Workers are for outbound/background work. They do not expose an inbound port, so
do not use a worker for a process that another component must dial directly.

```yaml
modules:
  - name: app
    type: infra.container_service
    config:
      provider: do-provider
      name: example-app
      image: registry.digitalocean.com/acme/web:${IMAGE_SHA}
      http_port: 8080
      env_vars:
        QUEUE_NAME: image-jobs
      workers:
        - name: example-worker
          image: registry.digitalocean.com/acme/worker:${IMAGE_SHA}
          instance_count: 1
          env_vars:
            QUEUE_NAME: image-jobs
```

If another component must connect to the process over the app's private network,
model that process as an internal service instead:

```yaml
modules:
  - name: internal-broker
    type: infra.container_service
    config:
      provider: do-provider
      name: internal-broker
      image: registry.digitalocean.com/acme/broker:${IMAGE_SHA}
      expose: internal
      internal_ports:
        - 4222
```

Sibling services and workers in the same DigitalOcean App can reach an internal
service on its declared internal port. Standalone background workloads that do
not need an in-App web sibling should still be modeled deliberately; this plugin
does not expose a separate worker-only resource type today.

## Database outputs

`infra.database` reads expose lifecycle status through `wfctl infra
refresh-outputs` and `wfctl infra outputs`. Hosts can use the `status` output
(`online` for healthy managed databases) without calling DigitalOcean database
APIs directly.

## DNS stale-record removal

`infra.dns` is not authoritative for every record in a zone. Use `absent_records` to delete specific stale records while leaving unmanaged records intact.

```yaml
resources:
  - name: site-dns
    type: infra.dns
    config:
      domain: example.com
      absent_records:
        - type: CNAME
          name: www
          data: example.com.
```

`data` is optional. When omitted, every record matching `type` and `name` is deleted. When set for hostname-like records such as `CNAME`, `MX`, `NS`, and `SRV`, matching ignores case and a trailing dot.

DNS reads and imports preserve a provider-neutral `authority` output alongside the legacy `authoritative_nameservers` list:

```json
{
  "authority": {
    "role": "authoritative_dns",
    "dns_host": "DigitalOcean",
    "name_servers": ["ns1.digitalocean.com", "ns2.digitalocean.com", "ns3.digitalocean.com"]
  }
}
```

The nested shape matches Workflow DNS replay fixtures while keeping existing flat outputs stable for current consumers.

## Deployment strategies

- [Deployment strategies](docs/DEPLOYMENT_STRATEGIES.md) — what `AppDeployDriver`, `AppPrevalidatedRollingDriver` / legacy `AppBlueGreenDriver`, and `AppCanaryDriver` actually do on DO App Platform, including the in-rollout availability probe, the InstanceCount<2 single-instance non-guarantee, and when true front-door blue/green requires DO Load Balancer + Droplets or an external proxy.

## Requirements

- workflow engine ≥ `0.86.1`
- `DIGITALOCEAN_TOKEN` environment variable set to a valid DO personal access token

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md).
