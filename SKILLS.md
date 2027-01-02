---
name: dantofa-platform
description: >-
  Conventions, infrastructure, and reusable primitives of the dantofa platform (the
  base cluster stack every dantofa-provisioned cluster runs). Use when building or
  changing deployment artifacts for a project that runs on a dantofa cluster (local
  kind, DOKS preview/prod): Flux/Kubernetes manifests, Ingress, TLS, secrets, cluster
  provisioning, CI, or observability wiring. Covers domain/ingress/GitOps/secret
  conventions, the local/preview/prod cluster lifecycle, local app access, and the
  required logging/metrics/traces model — so you reuse the platform instead of
  rebuilding what it already provides.
---

# dantofa platform — downstream deployment skill

The dantofa platform (`dctl` + a Flux GitOps tree) provisions Kubernetes clusters and a
fixed base stack. Your downstream project deploys its app **onto** a platform cluster —
so **do not rebuild what the platform already provides**. This skill is the map: match
your task to a section, follow the convention, reuse the primitive.

## What the platform already provides (never duplicate these)

- **Provisioning**: `dctl` creates DOKS + local (kind) clusters, installs Flux (a
  Flux Operator-managed `FluxInstance`; never install or upgrade Flux yourself), and
  reconciles the shared base stack.
- **Base stacks on every cluster**: cert-manager, External Secrets Operator (ESO),
  Velero (cluster backups), Kyverno (+ baseline governance policies), Trivy (image CVE
  scanning + gate), prometheus-operator CRDs, an always-on local Prometheus (metrics),
  local Loki (logs), local Tempo (traces), Grafana Alloy collectors, a cost-exporter,
  the CloudNativePG operator (see "Postgres"), tofu-controller (see "Terraform"), kro
  (see "Composite APIs (kro)"), and the Gateway API CRDs (see "Gateway API").
- **Ingress**: Cloudflare Tunnel (DOKS default) or Traefik + external-dns behind a DO
  LoadBalancer (`--dolb`); a local-only Traefik on kind, published on the host's real
  `:80`/`:443`.
- **TLS**: cert-manager — selfsigned by default, Let's Encrypt via Cloudflare DNS-01 on
  DOKS, and an in-cluster CA on kind. See "Which TLS issuer applies where".
- **Secrets**: Bitwarden via ESO.
- **Observability collection**: Alloy scrapes metrics/logs/traces to the local stores
  and (opt-in) forwards a curated subset to Grafana Cloud.

So: no app-shipped Prometheus/Loki/Tempo/Grafana, no app-shipped ingress controller or
cert-manager, no bespoke log/metric shipping. Emit signals the standard way and the
platform collects them.

## Project setup (devbox plugin)

Add the platform's **devbox plugin** (`github:dantofa/platform`) to your `devbox.json`.
It puts `dctl` + the CLI toolchain on `PATH` and, on every `devbox` shell init,
**materializes generated files into the project tree**, rev-pinned to the platform
version by `devbox.lock`:

- `.just/cluster.just` + `.just/.trivyignore-base` — the shared cluster-ops module your
  justfile `import`s. The hook also **ensures that import exists**: it creates a
  `justfile` if your project has none, or appends the import if it has one (matching on
  the import path, so a variant you wrote yourself is left alone). Idempotent, like the
  `.gitignore` entries.
- `.claude/skills/dantofa-platform/SKILL.md` — this skill (Claude Code auto-loads it).

Because they are **regenerated every init and pinned by `devbox.lock`**, they are build
output: **don't commit them** — a committed copy silently drifts from the pin. You don't
have to manage this by hand: the plugin's `init_hook` **adds their ignore entries to your
`.gitignore` for you** (idempotent, append-if-missing). Commit the pin, not its output.

- **Commit**: `.gitignore` (now carrying those entries), `devbox.json`, `devbox.lock`.
- **Plugin-managed ignores**: `.just/`, `.claude/skills/dantofa-platform/`, `.devbox/`,
  `.claude/settings.local.json`.
- It ignores the **specific** generated `.claude/` paths — **not** the whole `.claude/`
  directory — so a hand-authored `.claude/settings.json` or your own
  `.claude/skills/<name>/` stays committable.

### Keeping the platform pin current

`dctl`, the `flux/` tree it bootstraps kind clusters from, `.just/cluster.just` and
`.trivyignore-base` all come from **one platform rev**, so they move together when you
bump the pin. Nothing updates it for you; a stale pin is a stale platform.

- **devbox** — `devbox update` re-resolves the plugin and rewrites `devbox.lock`
  (verified: it re-pins the platform's packages to the current platform rev, and the
  other devbox packages with them). Commit the lock, nothing else (the generated files
  are build output). **Inside an already-open `devbox shell`, the generated files do
  not follow:** `devbox update`/`install` refresh `dctl` and the profile, but devbox
  skips the init_hook there (so does `devbox run` from that shell), so `.just/` and
  the skill stay at the old rev. Re-enter `devbox shell`, or run
  `bash "$DEVBOX_PACKAGES_DIR/platform-sync.sh"`. `just cluster …` warns when
  `.just/cluster.just` has drifted from the pin. A copy older than that warning cannot
  warn, so after the first bump do one of these by hand. To get a weekly PR for it, call the platform's reusable workflow
  from a scheduled workflow of your own. The devbox plugin scaffolds this caller into
  `.github/workflows/devbox-update.yml` when the file is absent (commit it; it never
  edits an existing one). By hand:

  ```yaml
  name: devbox-update
  on:
    schedule: [{ cron: "0 5 * * 1" }]
    workflow_dispatch:
  permissions: {}
  jobs:
    update:
      permissions: { contents: read }
      uses: dantofa/platform/.github/workflows/devbox-update.yml@<sha>
      with: { bws_project_id: "${{ vars.BWS_PROJECT_ID }}" }
      secrets: { bws_access_token: "${{ secrets.BWS_ACCESS_TOKEN }}" }
  ```

  It force-pushes one rolling `devbox-update` branch and opens (or refreshes) a single
  PR, only when `devbox.lock` changed. The push and PR use a PAT read from your bws
  project (key `PLATFORM_UPDATE_TOKEN` by default), via the `BWS_ACCESS_TOKEN` you already
  have for previews: PRs made with the default `GITHUB_TOKEN` don't trigger your checks,
  so your preview wouldn't gate the bump.
- **Nix flake** — `nix flake update platform` rewrites `flake.lock`. To get a weekly PR
  for it, extend the platform's Renovate preset. The devbox plugin scaffolds a
  `renovate.json5` with this when the project has no Renovate config (commit it); it
  never edits an existing config, and prints a hint if yours lacks the preset. By hand:

  ```json5
  {
    extends: [
      "config:recommended",
      "github>dantofa/platform//.github/renovate/preset",
    ],
  }
  ```

  It enables Renovate's `nix` manager with `lockFileMaintenance` (Mondays, label
  `platform`, never automerged). That re-locks **every** flake input, not only
  `platform`, so treat the PR like any dependency bump.

Gate a bump with your preview (create → deploy → verify) before merging: a new rev can
change chart versions and policies under your app. Pushing your own `flux/` tree to a
kind cluster is separate and unchanged: `dctl local cluster push --name <yours>`.

## Domain conventions

- Every cluster has a `base_domain` (Flux cluster-var `${base_domain}`) — e.g.
  `local.dantofa.dev`, `preview.dantofa.dev`, `dantofa.dev`.
- **Prefer routing by PATH on `${base_domain}`**: serve your app at
  `${base_domain}/<app>` (like echo at `/echo`, Grafana at `/grafana`). This needs no
  extra certificate anywhere: the apex + one level is covered by Cloudflare Universal
  SSL (`*.dantofa.dev`).
- **Dedicated hostnames are the exception, for apps that cannot live under a path**
  (e.g. Zitadel). Publish them as `<app>.${base_domain}`. Behind the Cloudflare Tunnel
  (the DOKS default) a nested name such as `auth.auth-pr42.preview.dantofa.dev` sits
  below Universal SSL's one wildcard level, so TLS would fail at the edge. `dctl
  digitalocean cluster bootstrap` therefore **orders a Cloudflare Advanced Certificate
  for `*.<base_domain>` and `<base_domain>`** whenever the base domain is below the zone
  apex (every preview), and `cluster delete` removes it. Nothing to do in your manifests.
  A base domain equal to the zone apex (production on `dantofa.com`) is already covered
  and orders nothing; `--edge-cert=false` opts a cluster out. Local (kind) clusters have
  no Cloudflare edge, so nothing extra is needed there.
- **The edge certificate, in detail.**
  - *Ordered early, awaited late.* Bootstrap orders the certificate first (issuance takes
    minutes) and waits for it to be `active` as its last step
    (`--edge-cert-timeout`, default 20m), so the preview's `deploy`/`verify` never start
    against a missing certificate. The first run per PR is slower; re-runs reuse it.
  - *Ownership is the exact host list.* A cluster's certificate is the pack whose hosts
    are exactly `{*.<base_domain>, <base_domain>}`. The shared `*.preview.…` wildcard
    and other PRs' certificates never match, so teardown cannot delete them.
  - *Its own token.* Certificates use a separate Cloudflare token, `CLOUDFLARE_CERT_TOKEN`
    in bws, read from the environment by bootstrap, `cluster delete` and the audit. It
    needs **Zone → SSL and Certificates → Edit** and **Zone → Zone → Read**, scoped to
    the preview zone(s) only, and it is deliberately **never synced into the cluster**
    (unlike `CLOUDFLARE_API_TOKEN`, which ESO hands to external-dns and the tunnel), so
    a workload that can read cluster Secrets cannot order or delete certificates.
    Bootstrap probes it before building anything and fails naming the permission. The
    zone must have Advanced Certificate Manager enabled.
  - *Verified three ways.* (1) `cluster verify health` also asserts the certificate is
    **active** when `DOKS_BASE_DOMAIN` is set (a DOKS/preview flow; set
    `DOKS_EDGE_CERT=false` for a cluster bootstrapped with `--edge-cert=false`), so a
    certificate problem fails as a platform failure instead of a downstream TLS timeout.
    It checks Cloudflare's record of the certificate, not a TLS handshake. (2) The
    `edge-cert` workflow drills the whole lifecycle against the real API with no cluster
    (order, wait for `active`, verify, re-order is idempotent, delete, verify now fails)
    on PRs touching this code and weekly, so a revoked permission or a changed API
    surfaces before a real preview. (3) `cluster doks audit --zone` catches leaks.
    `just cluster doks edge-cert request|verify|delete --base-domain <d>` runs the same
    primitives by hand.
  - *Teardown never blocks on it.* If deleting the certificate fails, or
    `CLOUDFLARE_CERT_TOKEN` is not set (an interactive delete without `bws run`, which
    warns), `cluster delete` still destroys the cluster (a leaked certificate costs far
    less than a leaked cluster) and prints `edge_cert_error`; the audit below finds the
    leftover.
  - *Audit.* `cluster doks audit --zone <zone>` (repeatable) also reports per-cluster
    certificates whose cluster no longer exists, and exits non-zero. A certificate counts
    as a cluster's own when its hosts are `{*.<cluster>.<suffix>, <cluster>.<suffix>}`
    with the suffix at least one label below the zone apex; certificates one level below
    the apex (the shared `*.preview.…`) are never reported. `--prune-edge-certs` also
    deletes them, and nothing else. A certificate is only deleted once it is older than
    `--prune-grace` (default 2h), because certificates ordered without a cluster (the
    drill, a manual `edge-cert request`) look orphaned while they live. Each certificate's
    cluster is also re-checked against a fresh cluster list right before its delete. The
    report marks each one `deleted`, `failed` or `skipped` with a reason, and the exit stays
    non-zero while any is left. The scheduled drift job passes
    `--zone dantofa.dev --prune-edge-certs`, so leaks stop eating the zone's certificate
    budget without anyone stepping in. Volumes, Snapshots and LoadBalancers stay
    report-only.
- **Edge certificates are a shared, finite resource.** The zone is assumed to allow 100
  edge certificates (the Enterprise figure; unconfirmed for this plan), shared by every
  repo's concurrent previews, the standing certs and any leaks. Bootstrap refuses to
  order at 80 or more (`edgecert.OrderCeiling`) and says to run the audit; an existing
  certificate is still reused at the ceiling. Previews belong on their own zone
  (planned: `dantofa.com` production, `dantofa.dev` previews, `dantofa.xyz` local) so
  their certificates cannot use production's quota and the certificate-capable token can
  be scoped to the preview zone. A separate zone does not remove the need for the
  certificate: nesting depth is the problem on any zone.
- Never hardcode a hostname — use `${base_domain}` + a path, or `<app>.${base_domain}`.

## Ingress definitions

Plain `networking.k8s.io/v1` Ingress, **omitting `ingressClassName`** so the cluster's
default IngressClass routes it — one manifest works on every cluster type. Use
`host: ${base_domain}` (Flux substitutes it), a `/<app>` path prefix, and **no `tls:`
block** (the controller serves the default cert). Model on `flux/echo/ingress.yaml`:

```yaml
apiVersion: networking.k8s.io/v1
kind: Ingress
metadata:
  name: myapp
  namespace: myapp
spec:
  rules:
    - host: ${base_domain}
      http:
        paths:
          - path: /myapp
            pathType: Prefix
            backend:
              service:
                name: myapp
                port:
                  number: 80
```

### Gateway API

The **Gateway API CRDs** (standard channel) are the cluster's, never yours: on **DOKS**
DigitalOcean installs and manages them (an admission policy rejects any other writer), and
on **kind** the platform installs them (pinned in `flux/local/gateway-api-crds.yaml`, the
`gateway-api-crds` Kustomization in `flux-system`). Either way, do not install them yourself
(no vendored `standard-install.yaml`, no chart's `installCRDs`): they are cluster-scoped, so
a second copy collides. Ship your Gateway API implementation (e.g. agentgateway) and declare
your own `GatewayClass`/`Gateway`/`HTTPRoute` in your own reconcile root. The CRDs already
exist on DOKS, so do not `dependsOn` `gateway-api-crds` there (the Kustomization does not
exist on DOKS and the root would never become Ready); on kind that `dependsOn` makes it
reconcile once the CRDs are established. The platform's own ingress stays Ingress-only
(above); plain Ingress remains the default for app routing.

## Flux GitOps conventions

- The platform reconciles from ONE source (a `GitRepository` on DOKS, an
  `OCIRepository` on kind), registered at bootstrap. Downstream layers its **own
  payload** as an additional reconcile root. On DOKS that root points at the same
  source. On kind your tree is a **separate OCI artifact**: `dctl local cluster push
  --name <yours>` publishes it and creates the `OCIRepository` `<yours>` on the
  cluster (pointed at the in-cluster registry; no kubectl lookup), so your root's
  `sourceRef` is `OCIRepository/<yours>`. Use `--cluster` if it is not named `local`.
- **The kind artifact contains only `flux/`.** `push` leaves everything else out, so
  your source, `.env` and build outputs never enter the cluster. On DOKS the
  `GitRepository` holds the whole repo, so a path outside `flux/` works there and then
  fails on kind with `path not found`. Keep **everything a reconcile root or a
  `Terraform` object references by path** (kustomize bases, Terraform modules) under
  `flux/`, e.g. `flux/terraform/<module>`, so both cluster types behave the same.
- A **reconcile root** is a Flux `Kustomization` CR with `wait: true`, a
  source-agnostic `sourceRef` (`${source_kind}`/`${source_name}`), and
  `postBuild.substituteFrom` the `cluster-vars` ConfigMap. Add `dependsOn` to order
  your root after the platform layers your app needs (e.g. `ingress`, `eso-config`).
- **cluster-vars** (namespace `flux-system`) carries the per-cluster values you
  substitute as `${…}`. Use them; never hardcode:
  `base_domain`, `cluster_name`, `env` (`local`/`preview`/`prod`), `storage_class`,
  `dns_zone`, `tls_issuer`, `acme_server`, `source_kind`/`source_name`,
  `platform_version` / `cluster_type` (`local`/`doks`; what `dctl component` checks),
  and the `node_hourly_price` / `node_transfer_gib` / `block_storage_gib_hourly` /
  `lb_hourly_price` cost constants.
- PVCs must use `storageClassName: ${storage_class}` (→ `do-block-storage` on DOKS,
  `standard` on kind), never a hardcoded class.
- **A private payload repo** — if your manifests live somewhere the cluster cannot read
  anonymously, register your own source with a credential instead of making the repo
  public:

  ```sh
  # HTTPS + a forge PAT: dctl mints the credential Secret (default <name>-auth)
  dctl flux source create app --type git --url https://github.com/org/app \
      --revision main --token "$GITHUB_TOKEN"        # or $DCTL_SOURCE_TOKEN
  # ...or reference a Secret you created yourself (the only option for SSH keys):
  flux create secret git app-deploy-key --url ssh://git@github.com/org/app
  dctl flux source create app --type git --url ssh://git@github.com/org/app \
      --revision main --secret-ref app-deploy-key
  ```

  In CI, skip assembling the URL and branch: **omit `--url`** and a git source points
  at the repository you are in. `--url` and (unless you pass it) `--revision` are inferred
  — under GitHub Actions from the environment (on `pull_request` events the **PR head
  branch**, never the `<n>/merge` ref), otherwise from the checkout's `origin` remote and
  current branch — and printed to stderr. Remotes are normalized to https with credentials
  stripped, so it composes with `--token`. With `--url` given, `--revision` keeps its
  default. A fork PR's branch lives in the fork, so pass `--url` there.

  ```sh
  dctl flux source create app --type git ${DCTL_SOURCE_TOKEN:+--token "$DCTL_SOURCE_TOKEN"}
  ```

  The same flags work for `--type oci` against a private registry (dctl mints a
  dockerconfigjson pull secret there). The auth flags are **declarative**: `source
  create` rewrites the whole source, so a later call without them leaves it
  unauthenticated — pass them on every invocation.

### Continuous image delivery

Flux's image-reflector and image-automation controllers are installed on every
cluster — build and push your image, and the cluster picks up the new tag itself.
Declare the three CRDs in your own reconcile root:

- An `ImageRepository` watching your registry.
- An `ImagePolicy` selecting a tag from it (e.g. `policy.semver` or `policy.numerical`).
- An `ImageUpdateAutomation` that commits the resolved tag back into your manifests.

This replaces reimplementing the same build → push → commit-a-tag-bump CI step
yourself, and the git write credential it would otherwise need in your app repo.

Two things that are easy to miss:

- `ImageUpdateAutomation` only works against a **git** source — it has nothing to
  write to on an OCI one. If your own reconcile root's source is `--type oci` (the
  kind default), register a `--type git` source for it instead (see above);
  independent of what the platform cluster itself bootstrapped with.
- It authenticates by reusing your source's own credential — the same
  `--token`/`--secret-ref` Secret `dctl flux source create` already mints, no
  separate write credential to provision. That credential needs **write** scope on
  the repo for this to work, not just the read scope a plain checkout needs.

## Components

A **component** is a project between the platform and your app, such as dantofa/auth
(Zitadel, plus a `ZitadelClient` API for OIDC clients). You install it on your
cluster. It is not part of the platform's base stack. A component ships as a devbox
plugin, and its bundle lands in the profile as `$DEVBOX_PACKAGES_DIR/<name>/`: a
`component.yaml` next to its `flux/` tree.

### Installing components (leaf projects)

```sh
just cluster local create            # or: just cluster doks create && just cluster doks bootstrap
dctl component install --all --wait  # every bundle in the profile, in dependency order
dctl local cluster push --name <app> # then your own payload
```

- `just cluster component install --all --wait` is the same through `cluster.just`.
  The reusable `preview.yml` runs it before your `deploy` (turn it off with
  `install_components: false`).
- **How the source gets there.** On kind, dctl pushes the bundle's `flux/` tree to the
  kind registry, stamped with the component's own repository and revision, so it works
  offline and from any directory, even one that is not a git repository. On DOKS, a
  component that publishes to a registry (`spec.source.oci`) is pulled from there: the
  artifact tagged with the bundle's revision, pinned to its digest, its cosign
  signature verified by Flux. Otherwise DOKS gets a `GitRepository` pinned to the
  component's commit. A bundle from a dirty local build can go to kind but is refused
  on DOKS, because there is no commit to pin.
- **Straight from the registry.** `dctl component install oci://ghcr.io/dantofa/auth@sha256:…`
  (or `:<commit>`, resolved and pinned) installs a published component with no bundle,
  reading its `component.yaml` from the artifact, on any cluster type. Useful in CI and
  for clusters managed outside a leaf repo. Private packages take `--token` (or
  `$DCTL_REGISTRY_TOKEN`): dctl reads with it and mints the source's pull secret. Like
  `flux source create`, the flag is declarative: a re-install without it drops the
  secret reference.
- **Requirements are checked first.** If the cluster's platform is too old (by
  `platform_version`), a required platform layer is missing, or a required component
  is not installed, the install fails by name before anything is written. A cluster
  bootstrapped before components existed has no `platform_version`; re-run bootstrap.
- **Settings.** A component's settings come from `--set name=value`, else the
  setting's env variable (e.g. `AUTH_ORG`), else the value already installed. So a
  plain re-install keeps your values; `--unset name` clears one. With `--all`, use the
  env variables.
- `--from <dir>` adds a bundle to `--all`, and replaces a profile bundle of the same
  name (to try a local build of a component). `--dry-run` validates and prints the
  order without touching a cluster.
- `dctl component list` shows what is installed, each component's revision and
  readiness, and flags a component whose profile bundle is at another revision.
- `dctl component uninstall <name>` refuses without `--yes`. Its roots prune, so
  uninstalling deletes everything the component applied, its database included.
  `--suspend` stops reconciling and keeps everything. A component another one
  requires cannot be uninstalled.
- What is installed is recorded on the Flux objects (`dantofa.dev/component` label,
  `dantofa.dev/component-revision` and `-requires` annotations). Don't hand-edit them.

### Writing a component (component authors)

**The manifest.** Ship `component.yaml` next to `flux/`:

```yaml
apiVersion: dantofa.dev/v1alpha1
kind: Component
metadata:
  name: auth                     # artifact, source and label name
spec:
  source:
    url: https://github.com/dantofa/auth
    revision: "<self.rev>"       # written by your flake; QUOTE it (an all-digit SHA is a YAML number)
    # path: components/auth      # only if the bundle is not at the repository root
    oci: ghcr.io/dantofa/auth    # optional: where publish-component.yml pushes it (no tag)
  requires:
    platform: ">=2026.12.21"     # the CalVer date of the platform commit you need
    layers: [ingress, eso-config, cnpg-backup-destination, tofu-controller-policies, kro]
    components: []               # other components, by name
  settings:                      # become postBuild.substitute on substituting roots
    - name: auth_org
      env: AUTH_ORG
      pattern: '^[A-Za-z0-9][A-Za-z0-9 ._-]*$'   # anchored; required
  roots:
    - name: auth
      path: ./flux/auth
      interval: 10m
      retryInterval: 1m
      timeout: 20m
      substitute: true           # cluster-vars, plus the settings
      # prune defaults to true; dependsOn defaults to requires.layers + required components' roots
```

- **Name the date that introduced what you need** in `requires.platform`. A date
  before the platform shipped a layer passes the version check and then fails on the
  missing layer.
- **Patterns are mandatory.** Flux substitutes into re-serialized YAML, where a value
  lands as a plain scalar, so a value has to stay one. Your pattern guarantees it.
  Line breaks are always refused. A setting may not reuse a cluster-vars name.
- Names (`metadata.name`, roots) are DNS labels and may not be a platform root
  (`cluster`, `ingress`, `local-requirements`, `local-ca`, `echo`, …). Install also
  refuses to take over any existing Kustomization or source that is not the
  component's own.
- **Validate locally**: `dctl component install --dry-run <dir>`.

**Publishing to a registry.** Call the platform's reusable workflow on every push to
master, so the artifact for a commit exists before any cluster installs it:

```yaml
on:
  push:
    branches: [master]
permissions: {}
jobs:
  publish:
    permissions: { contents: read, packages: write, id-token: write }
    uses: dantofa/platform/.github/workflows/publish-component.yml@<sha>
    # with: { path: ., repository: ghcr.io/dantofa/auth }   # defaults: repo root, spec.source.oci
```

- It runs `dctl component publish` (your devbox's dctl): the bundle's `flux/` tree plus
  `component.yaml`, stamped with the repository, commit and registry repository, pushed
  as a Flux artifact tagged with the commit SHA. Then it signs the digest keyless with
  cosign and verifies the signature. It outputs `ref` and `digest`.
- **Only that workflow's signature is accepted.** Install has Flux verify the artifact
  was signed by `dantofa/platform/.github/workflows/publish-component.yml` via GitHub
  OIDC. An artifact pushed any other way is published but never installs.
- **The digest is not committed anywhere.** Your bundle names only the repository; install
  resolves the tag of the bundle's revision to a digest and pins that. A revision whose
  publish has not finished fails by name ("is not published").
- **A new ghcr.io package is private.** Make it public once in the package settings, or
  install with `--token`.
- `oci` holds no tag. A `@sha256:…` pin is allowed but unusual, since a commit cannot
  name its own artifact.

**Conventions.** These came out of building auth's plugin and are easy to get wrong:

- **Unique profile paths.** Ship everything under `<name>/` in the profile. The
  profile is one merged tree, and the platform already owns top-level `SKILL.md`,
  `cluster.just` and `platform-sync.sh`.
- **No platform flake input.** Your flake must not take `dantofa/platform` as an
  input. It would lock a second platform version beside the leaf's, devbox has no
  `follows` to merge them, and the two `dctl`s would clash in the profile. Ship text
  only and rely on the platform plugin for tools. The same applies between
  components: they refer to each other by name in `requires`, never as flake inputs.
- **Leave the platform's files alone.** Your sync script writes only your own paths
  (`.just/<name>.just`, `.just/<name>/`, `.claude/skills/<name>/`), adds your own
  `.gitignore` lines, and adds your justfile import the way `ensure-justfile.sh` does.
- **Namespace recipes.** Name them `<name>-…` behind one `<name>` dispatcher, because a
  justfile `import` shares one namespace with the leaf's own `deploy`, `verify` and so on.
- **Stable names are the contract.** Root names and CRD kinds are what leaves depend
  on, the same contract `kro.yaml` states for the platform's layers.
- **Public source, or a registry token.** A git source is registered without a
  credential, so the repository must be publicly readable. A registry artifact can be
  private, given `--token` at install.

## Cluster lifecycle

Use `dctl` directly, or the shared `cluster.just` module — import it (materialized to
`.just/cluster.just` by the devbox plugin, or the flake output `packages.cluster-just`)
and compose YOUR own end-to-end flow over its primitives (the module never calls back
into your recipes):

- **Local (kind)** — `just cluster local create` (create + bootstrap) / `verify` /
  `delete` / `test`. Ingress is a local Traefik NodePort published on the host's real
  `:80`/`:443`; no Cloudflare, no tunnel. Bootstrap publishes the platform's `flux/`
  tree **embedded in `dctl`** (the rev your flake pins), so it runs from your repo with
  no platform checkout; your own `flux/` is published separately
  (`dctl local cluster push --name <yours>`). The cluster's credentials live in the
  project's `.kubeconfig` (or `$KUBECONFIG` / `--kubeconfig` when set): `create` writes
  it and `delete` removes it. Your global `~/.kube/config` and its current context are
  never touched. kind shares your disk with its own etcd, so bootstrap keeps the
  background load low: Trivy runs at most `--scan-concurrency` (default 2) scan jobs
  at once, all sharing one in-cluster Trivy server's vulnerability DB, and Velero's
  daily scheduled backup is
  not installed. Velero is still installed, so on-demand backups and
  `just cluster verify backup|restore` work as usual. Pass the flag through
  `just cluster local create --scan-concurrency 4`. On a slow machine,
  `cluster verify image-scan` takes longer; `IMAGE_SCAN_TIMEOUT` (seconds, default
  1200) raises its wait.
- **Preview (DOKS, ephemeral)** —
  `dctl … cluster bootstrap --base-domain preview.dantofa.dev [--grafana-cloud]`.
  Ingress is the Cloudflare Tunnel, which terminates TLS at the edge, so **no
  `--tls-issuer` is needed** (passing one without `--dolb` is inert and warns). Treat
  as disposable. **`cluster_name` must be unique per Cloudflare account**: the tunnel
  is named after it (`flux/ingress/tunnel`: `tunnel_name: "${cluster_name}"`), so two
  clusters sharing a name share or fight over one tunnel and its DNS records. For
  per-PR previews use `<project>-pr<N>` (e.g. `auth-pr42`) as `DOKS_CLUSTER` — never a
  fixed name — and the same name in `connect`/`bootstrap`/`delete`.
- **Production (DOKS)** — create with `--ha` and a node size, then
  `dctl … cluster bootstrap --base-domain <domain> --dolb --tls-issuer letsencrypt --env prod [--grafana-cloud]`.
  Traefik + external-dns behind a DO LoadBalancer, a real Let's Encrypt cert.

Both DOKS flows are also available as `cluster.just` recipes —
`just cluster doks create|bootstrap|connect|delete|list` — which act on
`${DOKS_CLUSTER:-doks}` with `${DOKS_BASE_DOMAIN:-doks.dantofa.dev}`, so export
`DOKS_CLUSTER` to point them at a real cluster. Two deliberate differences from the
local namespace: there is **no `cluster doks test`** (the local one deletes the
cluster it made; on billed infrastructure that belongs in an explicit workflow), and
`cluster doks create` does **not** bootstrap, since a DOKS cluster is usually
bootstrapped more than once with different per-environment flags.

Verification is **cluster-type-agnostic**: `just cluster verify health` (all nodes
Ready + the whole GitOps tree reconciled), plus `backup|restore|db-backup|image-scan`
and `just cluster debug`, all act on whatever `$KUBECONFIG` points at. `db-backup` is
the CNPG one: it declares a `Cluster` and nothing else, so it also proves the
destination the platform generates for you works — archive, destroy, recover, assert
the row comes back, then rotate the backup credential and assert a running database
follows it. That is the recovery path that is yours, not Velero's, and it needs no
configuration on either cluster type. One caveat: the rotation half rewrites the
credential every database on the cluster shares, so archiving fails cluster-wide for
about half a minute — pass `DB_DRILL_SKIP_ROTATION=1` on a cluster carrying databases
you cannot disturb. So a downstream
e2e differs between local and DOKS by only the lifecycle line — connect, then run
the same gates.

A downstream e2e is your own recipe: `create → deploy your app → test → delete`.

### Automated PR previews

`.github/workflows/preview.yml` is a reusable workflow that gives every pull request
its own DOKS cluster and tears it down on close, so you do not copy the platform half
of a preview workflow. The devbox plugin scaffolds the caller into
`.github/workflows/preview.yml` when absent (commit it; it never edits an existing
one). **It is off until you opt in**, because each PR then creates a billed cluster:
set the repository variable `PR_PREVIEW_DOMAIN_SUFFIX` (the domain previews are served
under, e.g. `preview.example.dev`), and replace the scaffold's `deploy: just deploy` /
`verify: just verify` with your commands. It needs the `BWS_ACCESS_TOKEN` secret and the
`BWS_PROJECT_ID` / `BWS_ORGANIZATION_ID` variables; everything else (the DigitalOcean
token, Cloudflare) is read from the bws project.

- **Per-PR names:** the cluster is `<cluster_prefix><PR number>` (`myapp-pr42`) and its
  base domain `<cluster>.<domain_suffix>`, both unique per PR (the Cloudflare tunnel is
  named after the cluster).
- **Platform steps, in order:** create or reuse the cluster → bootstrap (`--env`) →
  kubeconfig → `cluster verify health` → your `deploy` → your `verify` →
  `cluster verify image-scan`; on failure `cluster debug` is uploaded as the
  `preview-diagnostics` artifact. On `closed` the cluster is deleted.
- **Your commands** run inside `devbox run --` with `PR_NUMBER`, `PR_HEAD_SHA` (the PR's
  head commit — `GITHUB_SHA` is the merge commit on `pull_request` events, so use this
  to check what is deployed is this PR's build), `DOKS_CLUSTER`, `DOKS_BASE_DOMAIN` and
  `KUBECONFIG` set. The project's bws secrets are injected into them too.
- **Safety:** one concurrency group per PR, never cancelled midway (an interrupted
  create or delete leaks billed infrastructure); fork PRs are skipped (no secrets).

### Which TLS issuer applies where

`--tls-issuer` is a **DOKS-only** flag, and even there it only takes effect with
`--dolb` — it names the issuer of the _Traefik default cert_, and without a
LoadBalancer ingress there is no such cert to issue. It defaults to `selfsigned`.

| Cluster shape                         | What signs the cert clients see                                        | `--tls-issuer`                              | What a client must do                                                |
| ------------------------------------- | ---------------------------------------------------------------------- | ------------------------------------------- | -------------------------------------------------------------------- |
| **kind (local)**                      | `local-ca` — a cert-manager CA minted in-cluster                       | not accepted                                | export the CA (`just cluster local ca`), or use `http://`            |
| **DOKS, default (Cloudflare Tunnel)** | Cloudflare's edge cert (publicly trusted)                              | **ignored** — warns if set to a non-default | nothing                                                              |
| **DOKS `--dolb`, preview**            | cert-manager `selfsigned` ClusterIssuer, behind Cloudflare **Full**    | `selfsigned` (default)                      | nothing — the edge does not verify the origin cert                   |
| **DOKS `--dolb`, production**         | Let's Encrypt via Cloudflare DNS-01, behind Cloudflare **Full strict** | `letsencrypt`                               | nothing — publicly trusted                                           |
| **DOKS `--dolb`, ACME dry-run**       | Let's Encrypt **staging** CA via DNS-01                                | `staging`                                   | trust the LE staging root — staging certs are _not_ publicly trusted |

Note that `selfsigned` and the local `local-ca` are not the same mechanism, despite
both being self-signed in origin: `selfsigned` issues a self-signed **leaf** (fine
behind Cloudflare Full, which does not verify the origin), while `local-ca` mints a
**CA** whose leaves rotate under one stable, exportable trust anchor.

## Accessing local apps (kind)

**Use the real URL. Any tool. No routing flags.** The local cluster publishes its
Traefik ingress on the host's real `:80`/`:443` (kind `extraPortMappings` → a NodePort
Service), and `local.dantofa.dev` + `*.local.dantofa.dev` resolve to `127.0.0.1` via a
wildcard DNS record. So `${base_domain}/myapp` works from curl, a browser, Playwright,
an HTTP client in a test, or any CLI you happen to be holding — nothing has to be told
where the cluster is, and there is no port-forward to babysit:

```
curl http://${base_domain}/myapp
```

Your app needs no DNS work either: declare an Ingress for `<app>.${base_domain}` (or a
path on `${base_domain}`) and the wildcard record already points at it.

### TLS: export the local CA once, then point tools at it

The local cluster runs its **own CA**. cert-manager mints a self-signed root
(`local-ca`, in `flux/local/ca`) and issues Traefik's default cert from it with the
real SANs — `local.dantofa.dev` and `*.local.dantofa.dev`. Unlike a stock Traefik
cert, this one can actually be **verified** rather than only ignored. The CA is
**name-constrained** to `${base_domain}` and the names under it, so trusting it vouches
for no other site — and, by the same token, a cert you issue from the `local-ca`
ClusterIssuer for any other name (`localhost`, another domain) will not verify.

Export the trust anchor once per cluster:

```
just cluster local ca      # writes ./.local.pem and prints the exports
export SSL_CERT_FILE=$PWD/.local.pem CURL_CA_BUNDLE=$PWD/.local.pem \
       NODE_EXTRA_CA_CERTS=$PWD/.local.pem
```

Re-run it after recreating the cluster — the CA is minted per cluster, so a fresh
cluster means a fresh anchor. Leaf certs rotating (every 90d) does **not** stale it.

**How each stack consumes the anchor.** The env vars cover a lot, but not
everything — some stacks ignore them and need an explicit argument. Verified against
a live local cluster:

| Tool / runtime                          | How it takes the CA                                                                                                                                                         |
| --------------------------------------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| curl                                    | `SSL_CERT_FILE` **or** `CURL_CA_BUNDLE` (both work)                                                                                                                         |
| Go `net/http`                           | `SSL_CERT_FILE`                                                                                                                                                             |
| Node `fetch` / undici                   | `NODE_EXTRA_CA_CERTS`                                                                                                                                                       |
| openssl `s_client`                      | `-CAfile <pem>`                                                                                                                                                             |
| wget                                    | `--ca-certificate=<pem>` — it does **not** read `SSL_CERT_FILE`                                                                                                             |
| Python stdlib (`urllib`, `http.client`) | explicit `ssl.create_default_context(cafile=…)` — it reads **neither** `SSL_CERT_FILE` nor `REQUESTS_CA_BUNDLE`, because `create_default_context()` loads the system bundle |
| Python `requests`                       | `REQUESTS_CA_BUNDLE` (or `verify="<pem>"`)                                                                                                                                  |
| Python `httpx`                          | `verify="<pem>"`                                                                                                                                                            |
| git                                     | `GIT_SSL_CAINFO`                                                                                                                                                            |

So: set the three env vars for the stacks that honour them, and pass the PEM
explicitly in Python and wget. Either way there is **one anchor** — no per-tool
trust configuration beyond naming the same file.

**Plain `http://` still needs nothing at all** — outside a browser. Vanilla Ingresses
(no `tls:` block) serve on the `web` (:80) entrypoint, so `http://${base_domain}/...`
skips TLS entirely from curl, a test client or a CLI. Prefer it there unless you are
testing something TLS-specific.

**Browsers: trust the CA once.** Browsers ignore all of the above (on Linux they keep
their trusted CAs in their own NSS databases, not the system store), and `.dev` is on
the **HSTS preload list**: a browser upgrades `http://` to `https://`, and a
certificate error on a `.dev` name cannot be clicked through. So the durable fix is to
trust the CA in the browser itself:

```
just cluster local trust     # exports the CA, installs it into Chrome/Chromium + Firefox
just cluster local untrust   # removes it again
```

`trust` writes `~/.pki/nssdb` (Chrome / Chromium, created when missing), the snap
Chromium's database, and every Firefox profile in `profiles.ini` (plain, snap and
flatpak installs). The entry is named `dantofa-local <base domain>` and _replaced_ on
each run, so re-run it after recreating the cluster. Quit Firefox first — it can write
its database back on exit. Then restart the browser and open the real URL; its sandbox
and certificate checks stay on. On macOS the recipe only prints the `security
add-trusted-cert` command for the login keychain.

No browser ships with the toolchain. The Nix Chromium it once carried cannot start on
stock Ubuntu 24.04+: Ubuntu restricts unprivileged user namespaces to binaries with an
AppArmor profile (`kernel.apparmor_restrict_unprivileged_userns = 1`), and a store
path can never be the root-owned SUID helper Chromium falls back to, so it aborts
rather than run unsandboxed. Use your system browser.

If you cannot trust the CA (a shared machine, a locked-down profile), start a system
Chrome/Chromium in a throwaway window instead —
`google-chrome --ignore-certificate-errors --user-data-dir="$(mktemp -d)" https://${base_domain}/`
(the fresh profile is what makes the flag apply while your usual Chrome is running).
Playwright needs neither: set `ignoreHTTPSErrors: true`, or `NODE_EXTRA_CA_CERTS`.

**Fallback — skipping verification.** If you have not exported the CA (or are in a
throwaway shell), every stack has a skip-verify switch:

| Tool / runtime              | How to skip verification                                                  |
| --------------------------- | ------------------------------------------------------------------------- |
| curl                        | `-k` / `--insecure`                                                       |
| wget                        | `--no-check-certificate`                                                  |
| HTTPie                      | `--verify=no`                                                             |
| Python `requests` / `httpx` | `verify=False`                                                            |
| Python `urllib`             | `context=ssl._create_unverified_context()`                                |
| Node `fetch` / undici       | `NODE_TLS_REJECT_UNAUTHORIZED=0` (process-wide; no per-request option)    |
| Node `axios`                | `httpsAgent: new https.Agent({ rejectUnauthorized: false })`              |
| Go `net/http`               | `&http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}` |
| Chromium / Chrome           | `--ignore-certificate-errors`                                             |
| Playwright                  | `ignoreHTTPSErrors: true` (context or `playwright.config`)                |
| Puppeteer                   | `acceptInsecureCerts: true` (older: `ignoreHTTPSErrors: true`)            |
| grpcurl                     | `-insecure`                                                               |
| k6                          | `insecureSkipTLSVerify: true`                                             |
| git                         | `GIT_SSL_NO_VERIFY=1`                                                     |

**Scope — local only.** The CA and these flags belong to the local cluster. Never let
either reach a config path that also runs against **preview or production** (both get
real Let's Encrypt certs, where a skip-verify flag would silently mask a broken
chain). Keep them in a local-only profile or on the command line — not in shared
client config or the default test setup.

### Convenience wrappers

Thin — they add the cert flag and nothing else. Calling the tool directly is equally
fine:

- `just cluster local curl https://${base_domain}/myapp` — curl with `--insecure`.
- `just cluster local playwright test` — exports `BASE_URL`; set
  `baseURL: process.env.BASE_URL` and `ignoreHTTPSErrors: true` in your
  `playwright.config`, and pin `@playwright/test` to the flake's `playwright-driver`.

Env knobs: `PLAYWRIGHT`.

**Caveat — in-cluster callers.** The DNS record answers `127.0.0.1` for everyone,
including pods. A pod calling `https://${base_domain}/...` hits _its own_ loopback,
not the ingress. From inside the cluster, call the Service directly
(`http://<svc>.<ns>.svc.cluster.local`) rather than the public hostname.

## Logging

Automatic. Alloy tails every pod's stdout/stderr → local Loki (and Grafana Cloud when
`--grafana-cloud`). **Just log to stdout/stderr** — no per-app log shipping, no
sidecar. Logs are labelled by `cluster`/`env`; query them in Grafana Cloud (Loki).

## Metrics

Cluster/node/pod metrics are collected automatically. Expose **your app's** metrics one
of two ways (both auto-scraped by Alloy — do NOT deploy your own Prometheus):

- A **`ServiceMonitor`/`PodMonitor`** (the prometheus-operator CRDs are installed) — the
  richer path (per-target relabeling, auth, metric filtering); or
- **Annotation autodiscovery** on the pod:
  `k8s.grafana.com/scrape: "true"` + `k8s.grafana.com/metrics.portNumber: "<port>"`
  (path defaults to `/metrics`).

## Traces — REQUIRED

Every app **must** emit **OpenTelemetry traces**. Send **OTLP** to the in-cluster Alloy
receiver (the `applicationObservability` collector); it forwards traces → local Tempo
(and Grafana Cloud), while app OTLP metrics/logs fan out to Prometheus/Loki.

- Point your SDK at the alloy-receiver Service. Its name is
  `<HelmRelease name>-<collector name>` = `k8s-monitoring-alloy-receiver`, in the
  `monitoring` namespace, so you can write manifests without a cluster to query.
  Paste one of:

  ```
  # gRPC
  OTEL_EXPORTER_OTLP_PROTOCOL=grpc
  OTEL_EXPORTER_OTLP_ENDPOINT=http://k8s-monitoring-alloy-receiver.monitoring.svc.cluster.local:4317
  # HTTP/protobuf
  OTEL_EXPORTER_OTLP_PROTOCOL=http/protobuf
  OTEL_EXPORTER_OTLP_ENDPOINT=http://k8s-monitoring-alloy-receiver.monitoring.svc.cluster.local:4318
  ```

  Both are plaintext inside the cluster. The name comes from the `k8s-monitoring`
  HelmRelease and its `alloy-receiver` collector in
  `flux/cluster/k8s-monitoring/release.yaml`, so it only changes if one of those is
  renamed in the platform. (`kubectl -n monitoring get svc` confirms it on a live
  cluster.)
- For LLM/RAG/agent apps, follow the **OpenTelemetry GenAI semantic conventions** (model,
  provider, input/output tokens, etc.) — the platform's per-query cost/latency/accuracy
  analytics are built on those span attributes, so they are not optional.

## Governance (tenant namespaces)

Label your namespace `dantofa.dev/tenant: <app>` to opt into the platform's Kyverno
baseline. It then **enforces** on your Pods: **restricted Pod Security** (run non-root,
drop all capabilities, seccomp `RuntimeDefault`, no host namespaces/paths), **cpu +
memory requests and a memory limit** on every container, and **no `:latest`** image tag
(use a tag or digest). Non-compliant Pods are rejected at admission — design images and
manifests to comply.

## Postgres

The platform ships the **CloudNativePG operator** and its **barman-cloud plugin** — the
operators only. Do not install either yourself: both register cluster-scoped CRDs, so a
second copy collides with everyone else's on a shared cluster. Declare your own `Cluster`
CR in your own reconcile root, the same split as prometheus-operator (platform ships the
CRDs, you ship the `ServiceMonitor`).

**Declaring a `Cluster` means owning its image CVEs.** The platform's own image-scan gate
(`.trivyignore-cluster`) never pre-suppresses the postgres runtime image
(`ghcr.io/cloudnative-pg/postgresql`) or the barman-cloud plugin sidecar — it ships the
operator only and never pulls either image itself, so there is nothing to suppress until
your `Cluster` pulls them into your own cluster. The gate is inherited, so once it does,
`trivy-operator` scans them under your cluster's rules. Add any CRITICALs to your own
`.trivyignore-cluster` with a reason and tracking item, exactly as the gate's own failure
message instructs — do this before your first `Cluster` rollout, not after it fails cold.

The operator exposes its own controller-runtime metrics via a `PodMonitor` (Alloy
auto-discovers it; no action needed). Your `Cluster`'s own per-instance Postgres metrics
are a separate switch — set `monitoring.enablePodMonitor: true` on the `Cluster` spec to
get them.

The barman-cloud plugin is the supported path to PITR — CNPG 1.26+ moved backup support
out of the core operator into a CNPG-I plugin. The in-tree `backup.barmanObjectStore`
field is still present in the `Cluster` CRD and still works in 1.30, but it is deprecated
and slated for removal, so a database that relies on it is writing itself a migration. The
platform ships no `ObjectStore`, so you still point your database at a bucket yourself.

**Your database is not in the Velero backup, and that is enforced.** The
`cnpg-exclude-from-velero-backup` Kyverno policy labels your `Cluster` CR, its instance
pods and its PVCs `velero.io/exclude-from-backup`, so Velero skips them entirely. Two
reasons, both measured rather than assumed:

- Velero's file-system backup would otherwise copy a **live** data directory — a large,
  crash-inconsistent artifact that looks like a database backup and is not one.
- Restoring those objects is worse than not having them. Velero cannot capture the volume
  contents, but it *can* restore a PVC object with CNPG's `cnpg.io/pvcStatus: ready`
  annotation intact. The operator then reads an empty volume as an initialized PGDATA,
  starts an instance against it, and the pod crash-loops forever (`unable to move 'pg_wal'
  directory to the attached volume`) with the `Cluster` stuck in *Waiting for the instances
  to become active*. It never self-heals.

**What a namespace restore gives you** is everything around the database: your app, its
Services, and the CNPG-generated Secrets — the CA, the server certificate and the
application credentials — so connection strings and client trust survive unchanged. The
database itself is simply absent. Bring it back by letting Flux re-apply your `Cluster`
with a `bootstrap.recovery` stanza pointing at your own WAL archive; nothing needs to be
deleted or untangled first.

What that leaves you: **recovery is yours to run, but the destination is already
there.** Declare a `Cluster` with the plugin as WAL archiver and nothing else:

```yaml
spec:
  plugins:
    - name: barman-cloud.cloudnative-pg.io
      isWALArchiver: true
      parameters:
        barmanObjectName: db-backup
```

The platform generates the rest into your namespace the moment that `Cluster` appears:
an `ObjectStore` called **`db-backup`** pointing at a database-backup bucket separate
from Velero's, and the credential it needs, materialized by ESO and kept in step when
the platform rotates the key. No copying, no bucket coordinates to look up, and nothing
to redo after a rotation.

It is generated a few seconds *after* your `Cluster`, so the first WAL archive attempts
may fail and retry. That is expected; CNPG converges on its own. If
`ContinuousArchiving` never goes true, look at the `ExternalSecret` and `ObjectStore`
in your namespace — in that order.

Two properties to know. The bucket is **shared by every database on the cluster**, so
anything holding the credential can read and delete another database's backups — fine
for first-party consumers, not a tenancy boundary. And the archive lives under a prefix
per namespace, with your `Cluster`'s name below it, so two databases never write into
one server directory.

Never point a `Cluster` at Velero's `backup-credential` instead: it is a credentials
*file* the plugin cannot read, and it is ReadWrite on the cluster's disaster-recovery
bucket. Without any backup configured at all, a destroyed cluster means a lost
database, however green the Velero backups look.

The exclusion is by object, not by volume name, so it covers volumes you add later —
`walStorage`, `tablespaces:` (`tbs-<name>`) and anything a future CNPG version mounts. It
only adds the label when it is absent, so setting `velero.io/exclude-from-backup: "false"`
yourself (on the `Cluster`, or via its `inheritedMetadata`) still wins — at which point the
two failure modes above are yours to manage.

## Terraform (tofu-controller)

The platform ships **tofu-controller**, which applies Terraform/OpenTofu from a Flux
source. It is the controller only. Do not install it yourself: it registers cluster-scoped
CRDs, so a second copy collides. Declare your own `Terraform` objects
(`infra.contrib.fluxcd.io/v1alpha2`) in your own namespace and reconcile root, and add
`dependsOn: [{name: tofu-controller-policies, namespace: flux-system}]` so the policies
below are in place first.

**When to use it.** Only for resources that live in some API's own database rather than
in Kubernetes: an identity provider's projects/apps/clients, a SaaS account's settings.
Anything that is a Kubernetes object (Deployments, Secrets, CRs of an operator) stays a
plain manifest in your `flux/`. Terraform adds a runner pod and provider downloads to
every reconcile.

**Opt in per namespace.** Label the namespace `dantofa.dev/terraform: enabled`.
- Without it, a `Terraform` object is denied at admission
  (`terraform-namespace-opt-in`).
- The label also generates the runner's identity in that namespace: a `tf-runner`
  ServiceAccount and a RoleBinding to `tf-runner-role` (`terraform-runner-identity`).
  Runners use it by default. It reaches Secrets, ConfigMaps and Leases in that namespace
  only, never another's.

**Which source you may use.** Your `Terraform` object's `sourceRef` must be either a source
in its own namespace, or the `flux-system` source named after your namespace's
`dantofa.dev/tenant` label (`terraform-own-source-only`). Register your repo under that
name: `dctl local cluster push --name <tenant>` on kind, `dctl flux source create <tenant>`
on DOKS. Anything else is denied with a message saying so. This is a guard against
pointing at the wrong source, not a security boundary.

**Where the module lives.** Put it under `flux/` (e.g. `flux/terraform/<module>`) and
point the object's `path` there. On kind only `flux/` is pushed (see "Flux GitOps
conventions"), so a module elsewhere is missing. The object then fails with `path not
found` and **cannot be deleted** either: its finalizer needs the module to run
`destroy`.

**Applying and outputs.**
- Set `approvePlan: auto`, or nothing is applied.
- `writeOutputsToSecret: {name: <secret>}` publishes outputs as a Secret in your namespace
  (e.g. an OIDC client id/secret your app mounts).

**Runner pods** run in your namespace, under the tenant baseline when it carries
`dantofa.dev/tenant`:
- **Pod Security:** the upstream runner pod already meets restricted Pod Security.
- **Resources:** it sets none, so your `LimitRange` defaults apply. The template's
  256Mi memory limit can be too small for a real provider, so set
  `runnerPodTemplate.spec.resources` explicitly (the platform's e2e uses 128Mi request /
  512Mi limit). Every run is a pod counted against your `ResourceQuota`.
- **Network:** the tenant template's NetworkPolicy restricts ingress only.
  - Ingress: the controller in `tofu-system` dials the runner on port 30000. That is
    allowed because `tofu-system` carries no tenant label; keep it that way if you write
    your own policy.
  - Egress: if you restrict it, allow the Kubernetes API server (the state backend), the
    provider registry (`registry.opentofu.org`; runners run OpenTofu, and the registry
    redirects downloads to the provider's release host, e.g. `github.com`), and whatever
    APIs your Terraform targets. Runners need no access to `flux-system`: the controller
    downloads the source and streams it to the runner, and the platform's
    `allow-tofu-controller-artifacts` NetworkPolicy lets it past Flux's own.

**Providers** are downloaded from the registry on every run (runners use scratch space),
not once per cluster. Pin provider versions exactly in `required_providers`.

**State** is kept in Secrets in your namespace (the default Kubernetes backend). Two
things to know:
- **State Secrets contain your outputs and resource attributes in clear**, sensitive ones
  included. Treat the namespace's Secrets accordingly.
- **State and the system it describes can be restored to different points in time.** On a
  long-lived cluster Velero restores the state Secrets as of the backup, while a
  CNPG-backed target (e.g. an identity provider's database) comes back by point-in-time
  recovery from its own WAL archive. After a restore the next run may try to recreate or
  duplicate resources, and clients may get new ids/secrets. Suspend the object (`spec.suspend: true`),
  inspect a plan (`approvePlan` unset with `storeReadablePlan: human` plans without
  applying), and reconcile state (`terraform import`, state edits)
  before letting it apply.

**Deletion and teardown.**
- Deleting a `Terraform` object only runs `destroy` if it sets
  `destroyResourcesOnDeletion: true`. Without it the state is dropped and the resources
  stay.
- `cluster delete` (DOKS and kind) deletes every `Terraform` object first and waits for
  them to go, before the ingress teardown. So with `destroyResourcesOnDeletion: true`, a
  preview's external resources are destroyed instead of leaking with the state. A drain
  that does not finish in 10 minutes fails the delete; `--force` proceeds anyway.
- **If your Terraform manages anything outside the cluster, set
  `destroyResourcesOnDeletion: true`.**

`just cluster verify terraform` is the platform's own end-to-end check of all of the
above.

## Composite APIs (kro)

The platform ships **kro** (Kube Resource Orchestrator) in `kro-system`. It is the
controller only. Do not install it yourself: it registers cluster-scoped CRDs, so a
second copy collides. Declare your own `ResourceGraphDefinition`s (`kro.run/v1alpha1`)
in your reconcile root and add `dependsOn: [{name: kro, namespace: flux-system}]`. That
name is stable. Once `kro` is Ready, the controller is serving, the RGD CRD is
established, and the guard on aggregated ClusterRoles (below) is enforcing.

**When to use it.** To give your app a single higher-level API (e.g. a `WebApp` kind that
expands to a Deployment, Service, HTTPRoute and ExternalSecret) when the same bundle is
stamped out more than once. A one-off set of manifests stays plain manifests (or a
Kustomize base); an RGD adds a generated CRD and a controller in the loop.

**Grant kro what your RGDs manage.** kro runs in `aggregation` RBAC mode: out of the box
it can manage only its own resources. kro applies an RGD's resources under its own
ServiceAccount, so ship a ClusterRole labelled
`rbac.kro.run/aggregate-to-controller: "true"` alongside your RGDs, listing exactly the
kinds and verbs they use (`get`, `list`, `watch` for anything read, plus `create`,
`update`, `patch`, `delete` for anything written). Without it, instances stay unready
with `forbidden` errors in their status. Every RGD on the cluster shares kro's identity,
so whatever you grant there, every RGD gets.

**What that ClusterRole may not grant.** The `kro-aggregated-role-bounds` Kyverno policy
denies an aggregated ClusterRole that has any of:
- the verbs `escalate`, `bind`, `impersonate` or `*`;
- the `rbac.authorization.k8s.io` API group, or the `*` group (which includes it);
- a resource containing `*` (`*`, `*/scale`, `pods/*`);
- an `aggregationRule` of its own. Its rules would be filled in from other roles and
  bypass the checks above.

The denial names the offending entries. List verbs explicitly: full access is
`[get, list, watch, create, update, patch, delete]`, never `*`. The API server enforces the
policy itself (Kyverno generates a native ValidatingAdmissionPolicy from it), so there
is no role name or Kyverno outage that bypasses it. The policy cannot judge everything else, such as
Secrets cluster-wide, `serviceaccounts/token`, or pods, so keep the grant to what your RGDs
need.

**Who may create instances.** RGDs are cluster-scoped, so they come from your reconcile
root (Flux), not from namespace users. The CRD kro generates for an RGD is a new kind that
no built-in role covers; bind its verbs to whoever should create instances.

**Instances in tenant namespaces** are checked by the tenant baseline like any other
object: the resources your RGD templates must meet restricted Pod Security, set requests
and limits, and avoid `:latest`.

**Writing definitions.** Behaviour of kro 0.10 that is easy to trip over:
- **Typed expressions only.** kro type-checks every expression against the referenced
  kinds' OpenAPI schemas. Untyped fields, such as a HelmRelease's `.spec.values` or
  anything marked `x-kubernetes-preserve-unknown-fields`, can't be referenced. Read typed
  fields instead, like an Ingress host or a Kustomization's `postBuild.substitute`.
- **Writing Secrets.** Secret `data` read through an `externalRef` comes back as bytes. The
  type checker requires bytes in a template's `data`, but at runtime kro refuses to emit
  them. Write `stringData` with `${string(ref.data.key)}` instead.
- **Reserved ids.** `root` is reserved as a resource id; there may be others.
- **Failed definition updates are silent.** If an expression in an updated definition
  fails to compile, the definition's `Ready` goes `False`, but instances keep running the
  last good revision and their status keeps showing old errors. Gate on the
  definition's own `Ready` condition, not just the instances'.
- **Cross-namespace targets are fine.** Templates may set `metadata.namespace` to another
  namespace. kro tracks ownership with ApplySet labels rather than ownerReferences, and
  respects deletion order and finalizers. Derive names from the instance's namespace and
  name with a collision-proof scheme, such as a hash or a separator instance names can't
  contain. Otherwise the first instance to claim a name keeps it, and later instances
  that want the same name fail, because kro blocks the takeover.
- **The `Graph` kind isn't for this.** kro 0.10's namespaced `Graph` kind impersonates a
  ServiceAccount in its own namespace. It suits graphs that stay inside a single tenant
  namespace, but it can't write to other namespaces the way cross-namespace definitions
  need. (It is also feature-gated off on the platform.)

## Secrets

Source-of-truth secrets (API tokens, credentials) come from **Bitwarden via ESO**: an
`ExternalSecret` against the `bitwarden` ClusterSecretStore. Disposable, cluster-local
secrets (e.g. a generated password) use the ESO `Password` generator — no Bitwarden
entry. Never commit secrets; never place the DigitalOcean token in a cluster.
