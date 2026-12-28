# cluster.just -- reusable cluster-ops recipes for the dantofa platform and its
# downstream projects, under one namespace: `just cluster <area> <action>`.
#
#   just cluster debug                              # snapshot cluster + Flux state
#   just cluster verify backup|restore|db-backup|kro|image-scan  # verify platform infra
#   just cluster local  create|verify|delete|test   # kind cluster lifecycle
#   just cluster component install --all|list|uninstall <name>  # intermediate components
#   just cluster local  ca                          # export the local TLS trust anchor
#   just cluster doks   create|bootstrap|connect|delete|list  # DOKS cluster lifecycle
#   just cluster doks   edge-cert request|verify|delete --base-domain D   # edge certificate
#   just cluster doks   audit [--zone Z]                # audit for orphaned Volumes/Snapshots/LBs/edge certs
#
# Distributed via the platform Nix flake (`packages.cluster-just`): the platform
# imports it directly; a downstream repo materializes it (flake output / the devbox
# plugin, which also ensures the justfile imports it). These are
# PRIMITIVES -- compose your own e2e (create -> deploy+test your app -> delete) in
# your OWN recipe; the module deliberately does not call back into project recipes.
#
# Config is read from the environment with sane defaults (set in your dev shell /
# devbox / direnv; no just-variable overrides needed):
#   DCTL              how to invoke dctl (default: `nix run github:dantofa/platform#default --`)
#   BASE_DOMAIN       ingress FQDN for `cluster local` (default: local.dantofa.dev)
#   DOKS_CLUSTER      cluster name the `cluster doks` recipes act on (default: doks)
#   DOKS_BASE_DOMAIN  ingress FQDN for `cluster doks bootstrap` (default: doks.dantofa.dev);
#                     when set, `cluster verify health` also asserts the base domain's
#                     Cloudflare edge certificate is active (needs CLOUDFLARE_CERT_TOKEN)
#   DOKS_EDGE_CERT    set to `false` to skip that assertion, for a cluster bootstrapped
#                     with --edge-cert=false
#   KUBECONFIG        kubeconfig path (default: ./.kubeconfig)
#   LOCAL_CA_FILE     where `cluster local ca` writes the trust anchor (default: ./.local.pem)
#   CA_TIMEOUT        how long `cluster local ca` waits for the CA to be minted:
#                     whole seconds or minutes, e.g. 90s or 15m (default: 15m)
#   TRIVYIGNORE_BASE  mandatory accepted-CVE file (default: ./.trivyignore-cluster)
#   TRIVYIGNORE_LOCAL optional extra accepted-CVE file (default: ./.trivyignore-cluster)
#   DB_DRILL_NS       throwaway namespace for `cluster verify db-backup`
#                     (default: cnpg-pitr-drill-<epoch>, unique per run)
#   DB_DRILL_STORAGE_CLASS  storage class for the drill's volumes (default: the
#                     cluster's own, from cluster-vars)
#   DB_DRILL_SKIP_ROTATION  skip the credential-rotation half, which briefly breaks
#                     WAL archiving for every database on the cluster
#   DIAG_DIR          where `cluster debug` writes its snapshot (default: preview-diagnostics)
#   IMAGE_SCAN_TIMEOUT  seconds `cluster verify image-scan` waits for trivy-operator
#                     to finish scanning (default: 1200)

# Dispatchers: `just cluster <area> <action>` -> `just cluster-<area>-<action>`,
# extending the platform's existing `local {{action}}` / `github {{action}}` pattern.
# The top one also warns when this module has drifted from the devbox profile's
# copy: `devbox update` inside an open shell refreshes the profile (and dctl) but
# not this copy, since devbox skips the init_hook there. Outside devbox it is a no-op.
cluster area *args:
  @if [ -n "${DEVBOX_PACKAGES_DIR:-}" ] && [ -f "$DEVBOX_PACKAGES_DIR/cluster.just" ] && ! cmp -s "$DEVBOX_PACKAGES_DIR/cluster.just" {{quote(source_file())}}; then echo "warning: {{source_file()}} is out of date with the platform pin (devbox update in an open shell?); refresh it with: bash \"\$DEVBOX_PACKAGES_DIR/platform-sync.sh\"" >&2; fi
  {{quote(just_executable())}} --justfile {{quote(justfile())}} cluster-{{area}} {{args}}

cluster-verify action *args:
  {{quote(just_executable())}} --justfile {{quote(justfile())}} cluster-verify-{{action}} {{args}}

cluster-local action *args:
  {{quote(just_executable())}} --justfile {{quote(justfile())}} cluster-local-{{action}} {{args}}

cluster-doks action *args:
  {{quote(just_executable())}} --justfile {{quote(justfile())}} cluster-doks-{{action}} {{args}}

# Intermediate components (e.g. dantofa/auth) on the current cluster: a pass-through
# to `dctl component`, so `just cluster component install --all --wait` installs
# every component bundle in the devbox profile in dependency order, and `list` /
# `uninstall <name> --yes` manage them. Reads ${KUBECONFIG:-.kubeconfig}. Uses $DCTL.
cluster-component *args:
  #!/usr/bin/env bash
  set -euo pipefail
  export KUBECONFIG="${KUBECONFIG:-.kubeconfig}"
  # shellcheck disable=SC2206
  dctl=(${DCTL:-nix run github:dantofa/platform#default --})
  "${dctl[@]}" component {{args}}

# Generic cluster health gate, independent of how the cluster was provisioned:
# every node Ready, then the whole GitOps tree reconciled. This is the part of a
# cluster verification that is NOT cluster-type-specific -- `cluster local verify`
# composes it after connecting to kind, and a DOKS/preview flow composes it after
# `cluster doks connect`, so both gate on exactly the same conditions. Acts on
# whatever ${KUBECONFIG:-.kubeconfig} points at. When ${DOKS_BASE_DOMAIN} is set (a
# DOKS/preview flow; kind has no Cloudflare edge) it also asserts the base domain's
# edge certificate is active, so a certificate problem fails here as a platform
# failure instead of as a downstream TLS timeout; DOKS_EDGE_CERT=false skips that
# for a cluster bootstrapped with --edge-cert=false.
cluster-verify-health:
  #!/usr/bin/env bash
  set -euo pipefail
  export KUBECONFIG="${KUBECONFIG:-.kubeconfig}"
  # shellcheck disable=SC2206
  dctl=(${DCTL:-nix run github:dantofa/platform#default --})
  kubectl wait --for=condition=Ready nodes --all --timeout="${NODE_TIMEOUT:-180s}"
  # Generous default: a cold cluster pulls every image before a root reports Ready.
  "${dctl[@]}" flux kustomization verify --wait --timeout "${FLUX_TIMEOUT:-600s}" \
    --kubeconfig "$KUBECONFIG"
  if [[ -n "${DOKS_BASE_DOMAIN:-}" && "${DOKS_EDGE_CERT:-true}" != "false" ]]; then
    "${dctl[@]}" digitalocean cluster edge-cert verify --base-domain "$DOKS_BASE_DOMAIN"
  fi

# Integration check (CI): assert Flux installed Velero and a backup completes.
# Targets the cluster in $KUBECONFIG; run after bootstrapping the backup stack.
cluster-verify-backup:
  #!/usr/bin/env bash
  set -euo pipefail
  ns=velero
  echo "Waiting for Flux to install the Velero HelmRelease..."
  for _ in $(seq 1 90); do
    if kubectl -n "$ns" get helmrelease velero >/dev/null 2>&1; then break; fi
    sleep 10
  done
  kubectl -n "$ns" wait --for=condition=Ready --timeout=600s helmrelease/velero
  echo "Waiting for the BackupStorageLocation to become Available..."
  kubectl -n "$ns" wait --for=jsonpath='{.status.phase}'=Available \
    backupstoragelocation/default --timeout=300s
  echo "Issuing a test backup..."
  kubectl -n default create configmap velero-ci-probe \
    --from-literal=ok=1 --dry-run=client -o yaml | kubectl apply -f -
  backup="ci-verify-$(date +%s)"
  velero backup create "$backup" --namespace "$ns" --include-namespaces default --wait || true
  # Fully-qualified resource.group (backups.velero.io) so the short `backup` name
  # can never resolve to a different group's Backup CRD if one is later installed.
  phase="$(kubectl -n "$ns" get backups.velero.io "$backup" -o jsonpath='{.status.phase}')"
  echo "Backup $backup phase: $phase"
  if [ "$phase" != "Completed" ]; then
    velero backup describe "$backup" --namespace "$ns" --details || true
    # `velero backup logs` streams from object storage, which a CI runner can't
    # reach; the velero server pod logs carry the same backup errors and are
    # always reachable, so dump them for the actual failure reason.
    kubectl -n "$ns" logs deploy/velero --tail=200 || true
    velero backup logs "$backup" --namespace "$ns" || true
    # Capacity signals: node pressure, pod restarts/placement, last-terminated
    # reasons (OOMKilled), and recent Warning events (evictions, scheduling).
    echo "--- nodes ---"; kubectl get nodes -o wide || true
    echo "--- $ns pods ---"; kubectl -n "$ns" get pods -o wide || true
    echo "--- last terminated reasons ($ns) ---"
    kubectl -n "$ns" get pods -o jsonpath='{range .items[*]}{.metadata.name}{" -> "}{.status.containerStatuses[*].lastState.terminated.reason}{"\n"}{end}' || true
    echo "--- recent Warning events ---"
    kubectl get events -A --field-selector type=Warning --sort-by=.lastTimestamp | tail -30 || true
    exit 1
  fi

# Backup + restore drill: prove a backup can actually be RESTORED, not just taken
# (an untested backup is not a backup). Seeds a throwaway namespace, backs it up,
# deletes it to simulate loss, restores from the backup, and asserts the seeded
# marker returns. Run after `cluster verify backup` (which waits for Velero + an
# Available BackupStorageLocation). Fully-qualified resource.group on
# `backups`/`restores` (backups.velero.io / restores.velero.io) so the short names
# can never resolve to a different group's CRD if one is later installed.
cluster-verify-restore:
  #!/usr/bin/env bash
  set -euo pipefail
  ns=velero
  drill=velero-restore-drill
  kubectl -n "$ns" wait --for=jsonpath='{.status.phase}'=Available \
    backupstoragelocation/default --timeout=300s
  # Seed a throwaway namespace with a marker to back up and later assert on.
  kubectl create namespace "$drill" --dry-run=client -o yaml | kubectl apply -f -
  canary="restored-$(date +%s)"
  kubectl -n "$drill" create configmap restore-marker \
    --from-literal=canary="$canary" --dry-run=client -o yaml | kubectl apply -f -
  # Back up the drill namespace.
  backup="restore-drill-$(date +%s)"
  echo "Backing up namespace $drill as $backup..."
  velero backup create "$backup" --namespace "$ns" --include-namespaces "$drill" --wait || true
  bphase="$(kubectl -n "$ns" get backups.velero.io "$backup" -o jsonpath='{.status.phase}')"
  echo "Backup $backup phase: $bphase"
  if [ "$bphase" != "Completed" ]; then
    velero backup describe "$backup" --namespace "$ns" --details || true
    kubectl -n "$ns" logs deploy/velero --tail=200 || true
    kubectl delete namespace "$drill" --ignore-not-found >/dev/null 2>&1 || true
    exit 1
  fi
  # Simulate loss, then restore from the backup.
  echo "Deleting namespace $drill to simulate loss..."
  kubectl delete namespace "$drill" --wait --timeout=180s
  restore="restore-drill-$(date +%s)"
  echo "Restoring from $backup as $restore..."
  velero restore create "$restore" --namespace "$ns" --from-backup "$backup" --wait || true
  rphase="$(kubectl -n "$ns" get restores.velero.io "$restore" -o jsonpath='{.status.phase}')"
  echo "Restore $restore phase: $rphase"
  if [ "$rphase" != "Completed" ]; then
    velero restore describe "$restore" --namespace "$ns" --details || true
    kubectl -n "$ns" logs deploy/velero --tail=200 || true
    kubectl delete namespace "$drill" --ignore-not-found >/dev/null 2>&1 || true
    exit 1
  fi
  # Assert the seeded resource came back with its value.
  got="$(kubectl -n "$drill" get configmap restore-marker -o jsonpath='{.data.canary}' 2>/dev/null || true)"
  kubectl delete namespace "$drill" --ignore-not-found >/dev/null 2>&1 || true
  if [ "$got" != "$canary" ]; then
    echo "restore drill FAILED: marker not restored (got '$got', want '$canary')"; exit 1
  fi
  echo "restore drill OK: $drill restored from $backup with marker intact"

# CNPG point-in-time-recovery drill: prove the barman-cloud plugin can archive a
# database and bring it BACK, not merely that its controller is Running. Same
# principle as `cluster verify restore` one layer down -- seed a marker, destroy
# the database, recover it, assert the marker returns -- applied to the half of
# recovery Velero deliberately does not cover: Velero owns the objects around a
# database, CNPG owns the database itself (see the cnpg-exclude-from-velero-backup
# policy).
#
# What it would catch that nothing else does: a chart bump that breaks CNPG-I
# registration or the ObjectStore API. "Kustomization Ready" only means the plugin
# Deployment rolled out, which is true of a plugin that archives nothing.
#
# Creates only throwaway resources in $DB_DRILL_NS and deletes them on the way out
# -- the platform ships no `Cluster` CRs and this does not change that.
#
# It declares nothing but a `Cluster`, which is the whole point: the backup
# destination -- an ExternalSecret for the credential and an ObjectStore for the
# bucket -- is generated by the platform (cnpg-provide-backup-destination), and ESO
# materializes the credential. So this exercises the entire downstream path on both
# cluster types: a dedicated Spaces bucket and bucket-scoped key on DOKS, the
# in-cluster SeaweedFS store on kind, with nothing configured here.
cluster-verify-db-backup:
  #!/usr/bin/env bash
  set -euo pipefail
  export KUBECONFIG="${KUBECONFIG:-.kubeconfig}"
  # A namespace per run. The generated ObjectStore's destinationPath is per
  # namespace, and barman-cloud's archive check refuses a server directory that
  # already holds another run's data -- so the namespace carries the uniqueness the
  # drill used to get from a timestamped prefix of its own.
  ns="${DB_DRILL_NS:-cnpg-pitr-drill-$(date +%s)}"
  store=db-backup
  src=drill
  restored=drill-restored
  marker="pitr-$(date +%s)"
  # Storage class follows the cluster (standard on kind, do-block-storage on DOKS);
  # cluster-vars carries it already, so the drill does not need its own knob.
  sc="${DB_DRILL_STORAGE_CLASS:-$(kubectl -n flux-system get configmap cluster-vars -o jsonpath='{.data.storage_class}')}"
  echo "PITR drill in ${ns} (storageClass ${sc}), against the platform's generated destination"

  # The namespace is deleted on the way out either way, so a failing run has to
  # print its post-mortem first. What breaks here is almost never visible in the
  # kubectl error: a wrong key, an unreachable endpoint or a prefix that already
  # holds another run's archive all surface as a Cluster condition or a line in the
  # plugin log, while the drill just reports a timeout.
  cleanup() {
    status=$?
    if [ "$status" -ne 0 ]; then
      echo "--- drill resources ---"
      kubectl -n "$ns" get cluster.postgresql.cnpg.io,objectstore,externalsecret,secret,backup.postgresql.cnpg.io,pods 2>&1 || true
      echo "--- generated destination ---"
      kubectl -n "$ns" get externalsecret db-backup-credential -o jsonpath='{range .status.conditions[*]}  {.type}={.status} {.reason} {.message}{"\n"}{end}' 2>&1 || true
      kubectl -n "$ns" get objectstore "$store" -o jsonpath='{.spec.configuration}{"\n"}' 2>&1 || true
      echo "--- cluster conditions ---"
      kubectl -n "$ns" get cluster.postgresql.cnpg.io -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{range .status.conditions[*]}  {.type}={.status} {.reason} {.message}{"\n"}{end}{end}' 2>&1 || true
      echo "--- recent events ---"
      kubectl -n "$ns" get events --sort-by=.lastTimestamp 2>&1 | tail -20 || true
      echo "--- barman plugin log ---"
      kubectl -n cnpg-system logs deploy/plugin-barman-cloud --tail=50 2>&1 || true
      echo "--- instance logs ---"
      kubectl -n "$ns" logs -l cnpg.io/podRole=instance --all-containers --tail=50 2>&1 || true
    fi
    kubectl delete namespace "$ns" --wait=false >/dev/null 2>&1 || true
  }
  trap cleanup EXIT

  # The plugin and the operator must be up before anything below means anything.
  kubectl -n cnpg-system wait --for=condition=Ready --timeout=600s helmrelease/cloudnative-pg
  kubectl -n cnpg-system wait --for=condition=Ready --timeout=600s helmrelease/plugin-barman-cloud

  kubectl create namespace "$ns" --dry-run=client -o yaml | kubectl apply -f -

  # A Cluster and nothing else -- no credential, no ObjectStore. Everything this
  # database needs to reach object storage is what the platform generates for it,
  # which is the thing under test.
  source_cluster="
  apiVersion: postgresql.cnpg.io/v1
  kind: Cluster
  metadata:
    name: ${src}
    namespace: ${ns}
  spec:
    instances: 1
    storage:
      size: 1Gi
      storageClass: ${sc}
    plugins:
      - name: barman-cloud.cloudnative-pg.io
        isWALArchiver: true
        parameters:
          barmanObjectName: ${store}"
  printf '%s\n' "$source_cluster" | kubectl apply -f -

  # The destination is generated in response to that Cluster: Kyverno writes the
  # ExternalSecret and the ObjectStore, ESO materializes the credential. Waiting on
  # them here is what turns "the policy exists" into "the policy works" -- and it is
  # a real wait, since the database is created before its destination exists.
  echo "Waiting for the generated backup destination..."
  kubectl -n "$ns" wait --for=create "objectstore.barmancloud.cnpg.io/$store" --timeout=120s
  kubectl -n "$ns" wait --for=condition=Ready "externalsecret.external-secrets.io/db-backup-credential" --timeout=180s
  kubectl -n "$ns" get objectstore "$store" \
    -o jsonpath='{"  destination: "}{.spec.configuration.destinationPath}{"\n"}'

  echo "Waiting for the source cluster to come up..."
  kubectl -n "$ns" wait --for=jsonpath='{.status.phase}'='Cluster in healthy state' \
    cluster.postgresql.cnpg.io/"$src" --timeout=600s
  echo "Waiting for continuous archiving..."
  kubectl -n "$ns" wait --for=condition=ContinuousArchiving \
    cluster.postgresql.cnpg.io/"$src" --timeout=300s

  # Seed, checkpoint, and force a WAL switch so a segment is actually archived
  # rather than sitting half-written in pg_wal.
  kubectl -n "$ns" exec "${src}-1" -c postgres -- psql -U postgres -d app -c \
    "CREATE TABLE drill(marker text); INSERT INTO drill VALUES ('${marker}'); CHECKPOINT; SELECT pg_switch_wal();" >/dev/null
  echo "Seeded marker ${marker}"

  # A base backup through the plugin (method: plugin) -- the other half of a PITR
  # set; WAL alone cannot restore without one.
  base_backup="
  apiVersion: postgresql.cnpg.io/v1
  kind: Backup
  metadata:
    name: drill-base
    namespace: ${ns}
  spec:
    cluster:
      name: ${src}
    method: plugin
    pluginConfiguration:
      name: barman-cloud.cloudnative-pg.io"
  printf '%s\n' "$base_backup" | kubectl apply -f -
  echo "Waiting for the base backup to complete..."
  kubectl -n "$ns" wait --for=jsonpath='{.status.phase}'=completed \
    backup.postgresql.cnpg.io/drill-base --timeout=600s

  # Destroy the database: the Cluster and its volumes, the way a lost namespace
  # would. Everything that survives from here comes out of object storage.
  echo "Destroying the source cluster..."
  kubectl -n "$ns" delete cluster.postgresql.cnpg.io "$src" --timeout=300s
  kubectl -n "$ns" delete pvc --all --timeout=300s

  recovered_cluster="
  apiVersion: postgresql.cnpg.io/v1
  kind: Cluster
  metadata:
    name: ${restored}
    namespace: ${ns}
  spec:
    instances: 1
    storage:
      size: 1Gi
      storageClass: ${sc}
    bootstrap:
      recovery:
        source: ${src}
    # The recovered database resumes archiving, to its own serverName under the same
    # ObjectStore. Both because a restored database with no ongoing backup is only
    # half recovered, and because the rotation check below watches this cluster's
    # archiving condition -- which would not exist without an archiver.
    plugins:
      - name: barman-cloud.cloudnative-pg.io
        isWALArchiver: true
        parameters:
          barmanObjectName: ${store}
    externalClusters:
      - name: ${src}
        plugin:
          name: barman-cloud.cloudnative-pg.io
          parameters:
            barmanObjectName: ${store}
            serverName: ${src}"
  printf '%s\n' "$recovered_cluster" | kubectl apply -f -

  echo "Waiting for the recovered cluster..."
  kubectl -n "$ns" wait --for=jsonpath='{.status.phase}'='Cluster in healthy state' \
    cluster.postgresql.cnpg.io/"$restored" --timeout=600s

  got="$(kubectl -n "$ns" exec "${restored}-1" -c postgres -- \
    psql -U postgres -d app -tAc "SELECT marker FROM drill;" | tr -d '[:space:]')"
  if [ "$got" != "$marker" ]; then
    echo "PITR drill FAILED: recovered database has marker '${got}', want '${marker}'" >&2
    exit 1
  fi
  echo "Recovery OK: ${marker} came back through the barman-cloud plugin"

  # Rotation check. Materializing the credential through ESO instead of copying it
  # by hand only pays off if a rotated key actually reaches a RUNNING database --
  # and that is not obvious: if the instance read the credential once at startup, a
  # rotation would leave it archiving with a revoked key and nothing would say so.
  #
  # Rather than prove propagation with a second valid key (which needs a DO token on
  # DOKS and would not exist on kind), rotate to a deliberately wrong one and watch
  # the database BREAK, then rotate back and watch it recover. Breaking is the
  # assertion: it can only happen if the instance picked up the new value.
  #
  # NOTE THE BLAST RADIUS: this rewrites the credential every database on the cluster
  # shares, so for the ~30s it is wrong, WAL archiving fails cluster-wide. Nothing is
  # lost (WAL queues on the instances and retries), but it will trip alerts. Set
  # DB_DRILL_SKIP_ROTATION=1 to skip it when running against a cluster with databases
  # you are not allowed to disturb.
  if [ -n "${DB_DRILL_SKIP_ROTATION:-}" ]; then
    echo "Rotation check skipped (DB_DRILL_SKIP_ROTATION set)"
    echo "PITR drill OK: ${marker} survived a destroy/recover cycle through the barman-cloud plugin"
    exit 0
  fi
  echo "Rotation check: swapping the source credential for a wrong one..."
  orig_id="$(kubectl -n cnpg-system get secret db-backup-credential -o jsonpath='{.data.ACCESS_KEY_ID}')"
  orig_secret="$(kubectl -n cnpg-system get secret db-backup-credential -o jsonpath='{.data.ACCESS_SECRET_KEY}')"
  : "${orig_id:?could not read the source credential to rotate}"
  wrong_id="$(printf 'rotated-wrong' | base64 | tr -d '\n')"

  # Restoring the source credential matters more than the drill's own cleanup: a
  # cluster left holding a bogus key has a broken backup path for every database on
  # it, so put it back even if an assertion below fails.
  restore_credential() {
    kubectl -n cnpg-system patch secret db-backup-credential --type=json \
      -p "[{\"op\":\"replace\",\"path\":\"/data/ACCESS_KEY_ID\",\"value\":\"${orig_id}\"},{\"op\":\"replace\",\"path\":\"/data/ACCESS_SECRET_KEY\",\"value\":\"${orig_secret}\"}]" \
      >/dev/null 2>&1 || true
  }
  trap 'restore_credential; cleanup' EXIT

  # ESO refreshes on its own interval; force it so the check takes seconds rather
  # than minutes. The interval itself is asserted separately below.
  force_sync() {
    kubectl -n "$ns" annotate externalsecret db-backup-credential \
      "force-sync=$(date +%s%N)" --overwrite >/dev/null
  }
  # Wait for the materialized copy to carry $1 as its ACCESS_KEY_ID.
  await_copy() {
    for _ in $(seq 1 30); do
      if [ "$(kubectl -n "$ns" get secret db-backup-credential -o jsonpath='{.data.ACCESS_KEY_ID}')" = "$1" ]; then
        return 0
      fi
      sleep 4
    done
    echo "rotation FAILED: the materialized credential never changed" >&2
    return 1
  }
  # Wait for the running instance's archiving condition to reach $1, forcing a WAL
  # switch each round so it has something to archive and a verdict to report.
  await_archiving() {
    seen=""
    for _ in $(seq 1 45); do
      kubectl -n "$ns" exec "${restored}-1" -c postgres -- \
        psql -U postgres -d app -tAc "SELECT pg_switch_wal();" >/dev/null 2>&1 || true
      seen="$(kubectl -n "$ns" get cluster.postgresql.cnpg.io "$restored" -o jsonpath='{range .status.conditions[?(@.type=="ContinuousArchiving")]}{.status}{end}')"
      if [ "$seen" = "$1" ]; then
        return 0
      fi
      sleep 4
    done
    # Report what was actually there. An EMPTY value means the condition does not
    # exist at all -- the cluster has no WAL archiver -- which is a different fault
    # from a credential the instance ignored, and reads identically in a bare
    # timeout.
    echo "rotation FAILED: archiving is '${seen:-<no such condition>}', waited for ${1}" >&2
    return 1
  }

  kubectl -n cnpg-system patch secret db-backup-credential --type=json \
    -p "[{\"op\":\"replace\",\"path\":\"/data/ACCESS_KEY_ID\",\"value\":\"${wrong_id}\"}]" >/dev/null
  force_sync
  await_copy "$wrong_id"
  echo "  wrong credential reached the database's namespace"
  await_archiving False
  echo "  archiving broke, so the running instance is using the rotated value"

  echo "Rotation check: restoring the real credential..."
  restore_credential
  force_sync
  await_copy "$orig_id"
  await_archiving True
  echo "  archiving recovered without touching the database"

  # The interval is what makes this automatic in production, where nothing forces a
  # sync. Assert it is bounded: a long one means a long archiving outage after every
  # rotation (the old key is revoked once the new one is stored).
  interval="$(kubectl -n "$ns" get externalsecret db-backup-credential -o jsonpath='{.spec.refreshInterval}')"
  case "$interval" in
    1m|2m|3m|4m|5m|6m|7m|8m|9m|10m) echo "  refreshInterval ${interval} bounds the rotation window" ;;
    *) echo "rotation FAILED: refreshInterval is ${interval}; a rotation would leave databases on a revoked key for that long" >&2; exit 1 ;;
  esac

  echo "PITR drill OK: ${marker} survived a destroy/recover cycle, and a credential rotation reached the running database"

# Integration check for the tofu-controller layer (issue #107). In a throwaway
# tenant namespace opted in with dantofa.dev/terraform=enabled, it asserts:
#   - the opt-in generates the tf-runner ServiceAccount
#   - a Terraform object is denied in a namespace without the opt-in, and when it
#     references a source that is not its tenant's
#   - flux/test/terraform-e2e (one real provider) applies from the platform
#     source, reaches Ready, and writes its output to a Secret
#   - deleting the object runs destroy and removes it and its outputs Secret
# TF_E2E_KEEP=true then leaves a second Terraform object in place, so a following
# `cluster local delete` can assert its teardown drains it (local-e2e and the
# `local` workflow do). Config: ${KUBECONFIG:-.kubeconfig}, ${TF_TIMEOUT:-600s},
# ${TF_E2E_KEEP:-false}.
cluster-verify-terraform:
  #!/usr/bin/env bash
  set -euo pipefail
  export KUBECONFIG="${KUBECONFIG:-.kubeconfig}"
  keep="${TF_E2E_KEEP:-false}"
  timeout="${TF_TIMEOUT:-600s}"
  vars() { kubectl -n flux-system get configmap cluster-vars -o jsonpath="{.data.$1}"; }
  source_kind="$(vars source_kind)"
  source_name="$(vars source_name)"
  ns="terraform-e2e-$(date +%s)"
  cleanup() {
    if [ "$keep" != true ]; then
      kubectl delete namespace "$ns" --wait=false --ignore-not-found >/dev/null || true
    fi
  }
  trap cleanup EXIT

  # The tenant label names the platform source, so the own-source rule admits it.
  printf '%s\n' \
    "apiVersion: v1" \
    "kind: Namespace" \
    "metadata:" \
    "  name: ${ns}" \
    "  labels:" \
    "    dantofa.dev/tenant: ${source_name}" \
    "    dantofa.dev/terraform: enabled" \
    | kubectl apply -f -

  # terraform <name> <namespace> <source-namespace> <source-name>
  terraform() {
    printf '%s\n' \
      "apiVersion: infra.contrib.fluxcd.io/v1alpha2" \
      "kind: Terraform" \
      "metadata:" \
      "  name: $1" \
      "  namespace: $2" \
      "spec:" \
      "  interval: 1h" \
      "  approvePlan: auto" \
      "  destroyResourcesOnDeletion: true" \
      "  path: ./flux/test/terraform-e2e" \
      "  sourceRef:" \
      "    kind: ${source_kind}" \
      "    name: $4" \
      "    namespace: $3" \
      "  writeOutputsToSecret:" \
      "    name: $1-outputs" \
      "  runnerPodTemplate:" \
      "    spec:" \
      "      resources:" \
      "        requests:" \
      "          cpu: 100m" \
      "          memory: 128Mi" \
      "        limits:" \
      "          memory: 512Mi"
  }

  echo "Waiting for the generated tf-runner ServiceAccount..."
  for _ in $(seq 1 60); do
    kubectl -n "$ns" get serviceaccount tf-runner >/dev/null 2>&1 && break
    sleep 2
  done
  kubectl -n "$ns" get serviceaccount tf-runner >/dev/null
  kubectl -n "$ns" get rolebinding tf-runner-rolebinding >/dev/null

  # expect_denied <description> <message fragment> -- reads a manifest on stdin
  expect_denied() {
    local out
    if out="$(kubectl apply --dry-run=server -f - 2>&1)"; then
      echo "TERRAFORM GATE FAILED: $1 was admitted" >&2
      exit 1
    fi
    if ! grep -q "$2" <<<"$out"; then
      echo "TERRAFORM GATE FAILED: $1 was rejected, but not by the platform policy:" >&2
      echo "$out" >&2
      exit 1
    fi
    echo "ok: $1 denied"
  }
  terraform e2e default flux-system "$source_name" \
    | expect_denied "a Terraform object outside an opted-in namespace" "dantofa.dev/terraform=enabled"
  terraform e2e "$ns" flux-system not-my-source \
    | expect_denied "a reference to another tenant's source" "may only reference a source"

  terraform e2e "$ns" flux-system "$source_name" | kubectl apply -f -
  echo "Waiting for terraform/e2e to apply (timeout ${timeout})..."
  if ! kubectl -n "$ns" wait --for=condition=Ready "terraform/e2e" --timeout="$timeout"; then
    kubectl -n "$ns" get terraform e2e -o yaml >&2 || true
    kubectl -n "$ns" get events --sort-by=.lastTimestamp >&2 || true
    echo "TERRAFORM GATE FAILED: terraform/e2e did not become Ready" >&2
    exit 1
  fi
  pet="$(kubectl -n "$ns" get secret e2e-outputs -o jsonpath='{.data.pet}' | base64 -d)"
  if [ -z "$pet" ]; then
    echo "TERRAFORM GATE FAILED: output 'pet' missing from secret e2e-outputs" >&2
    exit 1
  fi
  echo "ok: applied, output pet=${pet} written to secret e2e-outputs"

  # Deleting waits on the finalizer, which runs destroy first.
  kubectl -n "$ns" delete terraform e2e --timeout="$timeout"
  if kubectl -n "$ns" get secret e2e-outputs >/dev/null 2>&1; then
    echo "TERRAFORM GATE FAILED: secret e2e-outputs survived the object's deletion" >&2
    exit 1
  fi
  echo "ok: destroyed and removed, outputs secret gone"

  if [ "$keep" = true ]; then
    terraform e2e-keep "$ns" flux-system "$source_name" | kubectl apply -f -
    kubectl -n "$ns" wait --for=condition=Ready "terraform/e2e-keep" --timeout="$timeout"
    echo "ok: left terraform ${ns}/e2e-keep for the teardown drain"
  fi
  echo "TERRAFORM GATE PASSED"

# Integration check for the kro layer: the guard on what may be aggregated into
# kro's controller is ENFORCING, not merely applied (`kyverno test` covers the
# policy's logic offline; this covers its deployment). Asserts:
#   - the kro-policies and kro Kustomizations are Ready, i.e. the ordering a
#     downstream's `dependsOn: kro` relies on held
#   - the chart's own aggregated role (kro:controller:static) was admitted
#   - the ValidatingAdmissionPolicy Kyverno generates from the policy exists, with
#     its binding: the API server enforces it, outside Kyverno's resourceFilters
#   - an aggregated ClusterRole shaped like a real consumer's is admitted, and one
#     per denied class (verb, RBAC group, wildcard resource, own aggregationRule)
#     is rejected by the platform policy -- plus one named after a Kyverno
#     controller role, which Kyverno's own webhook would skip
# Server-side dry-runs only: nothing is created. Config: ${KUBECONFIG:-.kubeconfig},
# ${KRO_TIMEOUT:-300s}.
cluster-verify-kro:
  #!/usr/bin/env bash
  set -euo pipefail
  export KUBECONFIG="${KUBECONFIG:-.kubeconfig}"
  timeout="${KRO_TIMEOUT:-300s}"
  kubectl -n flux-system wait --for=condition=Ready \
    kustomization/kro-policies kustomization/kro --timeout="$timeout"
  kubectl get clusterrole kro:controller:static >/dev/null
  echo "ok: kro-policies and kro Ready, chart role kro:controller:static admitted"
  kubectl get validatingadmissionpolicy vpol-kro-aggregated-role-bounds >/dev/null
  kubectl get validatingadmissionpolicybinding vpol-kro-aggregated-role-bounds-binding >/dev/null
  echo "ok: generated ValidatingAdmissionPolicy and binding present"

  # role <name> <rule line>... -- an aggregated ClusterRole on stdout, named
  # kro-verify-<name> unless <name> contains a colon (then used as is); each further
  # argument is one line under `rules:` (or, for `aggregationRule`, the whole tail).
  role() {
    local name="$1"; shift
    [[ "$name" == *:* ]] || name="kro-verify-${name}"
    printf '%s\n' \
      "apiVersion: rbac.authorization.k8s.io/v1" \
      "kind: ClusterRole" \
      "metadata:" \
      "  name: ${name}" \
      "  labels:" \
      "    rbac.kro.run/aggregate-to-controller: \"true\"" \
      "$@"
  }
  # expect_denied <description> -- reads a manifest on stdin
  expect_denied() {
    local out
    if out="$(kubectl apply --dry-run=server -f - 2>&1)"; then
      echo "KRO GATE FAILED: $1 was admitted" >&2
      exit 1
    fi
    if ! grep -q "is aggregated into kro" <<<"$out"; then
      echo "KRO GATE FAILED: $1 was rejected, but not by the platform policy:" >&2
      echo "$out" >&2
      exit 1
    fi
    echo "ok: $1 denied"
  }

  role allowed \
    "rules:" \
    "  - apiGroups: [infra.contrib.fluxcd.io]" \
    "    resources: [terraforms]" \
    "    verbs: [get, list, watch, create, update, patch, delete]" \
    "  - apiGroups: ['']" \
    "    resources: [secrets]" \
    "    verbs: [get, list, watch, create, update, patch, delete]" \
    "  - apiGroups: [networking.k8s.io]" \
    "    resources: [ingresses]" \
    "    verbs: [get, list, watch]" \
    | kubectl apply --dry-run=server -f - >/dev/null
  echo "ok: a consumer-shaped aggregated role admitted"

  role escalate \
    "rules:" \
    "  - apiGroups: ['']" \
    "    resources: [secrets]" \
    "    verbs: [get, escalate]" \
    | expect_denied "the escalate verb"
  role rbac \
    "rules:" \
    "  - apiGroups: [rbac.authorization.k8s.io]" \
    "    resources: [clusterrolebindings]" \
    "    verbs: [create]" \
    | expect_denied "the RBAC API group"
  role wildcard \
    "rules:" \
    "  - apiGroups: [apps]" \
    "    resources: ['*']" \
    "    verbs: [get]" \
    | expect_denied "a wildcard resource"
  # Kyverno's webhook skips this name (its resourceFilters); the generated
  # ValidatingAdmissionPolicy must not.
  role kyverno:reports-controller:additional \
    "rules:" \
    "  - apiGroups: ['']" \
    "    resources: [configmaps]" \
    "    verbs: ['*']" \
    | expect_denied "a role named after a Kyverno controller role"
  role aggregating \
    "aggregationRule:" \
    "  clusterRoleSelectors:" \
    "    - matchLabels:" \
    "        rbac.authorization.k8s.io/aggregate-to-admin: \"true\"" \
    | expect_denied "an aggregationRule of its own"
  echo "KRO GATE PASSED"

# Image security gate: fail if a PLATFORM image (one we deploy) carries a CRITICAL
# vulnerability not accepted in the merged ignore list. DOKS-managed namespaces
# (kube-system) are excluded -- those images are DigitalOcean's to patch. Gated on
# CRITICAL only; HIGH is visibility-only (trivy-operator dashboards + Renovate
# bumps) and reported here but does not fail the build, since platform images are
# third-party charts we can only fix by bumping. Reads the trivy-operator
# VulnerabilityReports (kubectl+jq, no runner-side image pulls); run after the
# stack has reconciled. Reads KUBECONFIG (falls back to ./.kubeconfig). Accepted
# CVEs are the union of a mandatory base file (TRIVYIGNORE_BASE -- the platform's
# suppressions every downstream inherits) and an optional local file
# (TRIVYIGNORE_LOCAL -- the downstream's own app-image CVEs); suppression is
# applied here so trivy-operator's own reports stay complete.
cluster-verify-image-scan:
  #!/usr/bin/env bash
  set -euo pipefail
  export KUBECONFIG="${KUBECONFIG:-.kubeconfig}"
  crd=vulnerabilityreports.aquasecurity.github.io
  base_ignore="${TRIVYIGNORE_BASE:-.trivyignore-cluster}"
  extra_ignore="${TRIVYIGNORE_LOCAL:-.trivyignore-cluster}"
  # trivy-operator scans asynchronously (a fresh cluster's first scans include a
  # trivy-DB download), so wait until the report count is non-zero and stops
  # growing with no scan job in flight, across three polls (60s, longer than the
  # operator's 30s requeue between queued scans), before evaluating. A count alone
  # can sit still for a minute while a long scan holds every slot -- kind runs only
  # a couple at once -- and the gate would then judge a partial set. Fail closed if
  # no report ever appears -- a gate that silently passes an unscanned cluster is
  # worthless.
  timeout="${IMAGE_SCAN_TIMEOUT:-1200}"
  echo "Waiting for trivy-operator VulnerabilityReports to stabilize (up to ${timeout}s)..."
  deadline=$((SECONDS + timeout))
  prev=-1
  stable=0
  while :; do
    n="$( { kubectl get "$crd" -A --no-headers 2>/dev/null || true; } | wc -l | tr -d ' ')"
    jobs="$( { kubectl get jobs -A -l app.kubernetes.io/managed-by=trivy-operator --no-headers 2>/dev/null || true; } | wc -l | tr -d ' ')"
    echo "  reports: $n, scan jobs: $jobs"
    if [ "$n" -gt 0 ] && [ "$n" = "$prev" ] && [ "$jobs" -eq 0 ]; then
      stable=$((stable + 1))
      [ "$stable" -ge 3 ] && break
    else
      stable=0
    fi
    if [ "$SECONDS" -ge "$deadline" ]; then
      [ "$n" -eq 0 ] && { echo "no VulnerabilityReports after ${timeout}s (trivy-operator did not scan); failing closed"; exit 1; }
      echo "scans still running after ${timeout}s; evaluating the $n reports present"
      break
    fi
    prev="$n"
    sleep 20
  done
  # DOKS-managed namespaces, excluded from the gate (images we cannot patch).
  ex='["kube-system"]'
  # Accepted CVE IDs = union of the base + optional local ignore files (deduped;
  # missing files skipped, same file listed twice collapses via unique).
  acc="$( { for f in "$base_ignore" "$extra_ignore"; do [ -f "$f" ] && cat "$f"; done; } \
    | jq -Rn '[inputs | select(test("^[[:space:]]*(#|$)") | not)] | unique')"
  reports="$(kubectl get "$crd" -A -o json)"
  # Informational (non-gating): distinct HIGH CVEs in platform images.
  high="$(jq --argjson ex "$ex" '[ .items[]
    | select((.metadata.namespace) as $ns | $ex | index($ns) | not)
    | (.report.vulnerabilities // [])[] | select(.severity=="HIGH") | .vulnerabilityID
  ] | unique | length' <<<"$reports")"
  echo "Suppressed CVEs: $(jq 'length' <<<"$acc"); HIGH CVEs in platform images (not gated): $high"
  # Gate: unsuppressed CRITICAL in platform images. One TSV row each: CVE PACKAGE NS IMAGE.
  findings="$(jq -r --argjson acc "$acc" --argjson ex "$ex" '
    .items[]
    | .metadata.namespace as $ns
    | select($ex | index($ns) | not)
    | ((.report.artifact.repository // "?") + ":" + (.report.artifact.tag // "")) as $img
    | (.report.vulnerabilities // [])[]
    | select(.severity == "CRITICAL")
    | select(.vulnerabilityID as $id | ($acc | index($id)) | not)
    | [.vulnerabilityID, (.resource // "?"), $ns, $img] | @tsv
  ' <<<"$reports" | sort -u)"
  if [ -n "$findings" ]; then
    echo "IMAGE SCAN GATE FAILED -- unsuppressed CRITICAL vulnerabilities in platform images:"
    printf 'CVE\tPACKAGE\tNAMESPACE\tIMAGE\n'
    printf '%s\n' "$findings"
    echo
    echo "Bump the offending chart to a fixed image; if no fix exists yet, add the CVE ID to your .trivyignore-cluster with a reason."
    exit 1
  fi
  echo "IMAGE SCAN GATE PASSED -- no unsuppressed CRITICAL vulnerabilities in platform images."

# Create the kind cluster (1 control-plane + 2 workers), then bootstrap the platform
# onto it. dctl writes the cluster's credentials to ${KUBECONFIG:-.kubeconfig} (never
# ~/.kube/config) and `cluster local delete` removes that file again. Bootstrap runs
# as a subsequent dependency, so only once create has succeeded; `*args` pass
# through to it (e.g. --grafana-cloud), not to create. Uses $DCTL (default:
# `nix run github:dantofa/platform#default --`; the platform overrides it to
# `go run ./cmd/dctl`).
cluster-local-create *args: && (cluster-local-bootstrap args)
  #!/usr/bin/env bash
  set -euo pipefail
  # shellcheck disable=SC2206
  dctl=(${DCTL:-nix run github:dantofa/platform#default --})
  "${dctl[@]}" local cluster create --control-planes 1 --workers 2

# Bootstrap the platform (Flux + ingress + the shared stacks) onto an already-created
# cluster — split from create so you can (re-)bootstrap without recreating, e.g. to
# add --grafana-cloud. Reads BWS_* for the ESO secret-zero (local needs no DO/Spaces
# creds); uses $DCTL and $BASE_DOMAIN.
cluster-local-bootstrap *args:
  #!/usr/bin/env bash
  set -euo pipefail
  : "${BWS_ACCESS_TOKEN:?set BWS_ACCESS_TOKEN (dev shell + bws login)}"
  : "${BWS_PROJECT_ID:?set BWS_PROJECT_ID}"
  : "${BWS_ORGANIZATION_ID:?set BWS_ORGANIZATION_ID}"
  base_domain="${BASE_DOMAIN:-local.dantofa.dev}"
  # shellcheck disable=SC2206
  dctl=(${DCTL:-nix run github:dantofa/platform#default --})
  "${dctl[@]}" local cluster bootstrap --base-domain "$base_domain" {{args}}

# Generic health verification of the running cluster: kubeconfig fetched, all
# nodes Ready, the whole GitOps tree reconciled, then the platform-infra checks
# (Velero backup + the image-security gate). App-level verification is the
# consumer's own compose recipe. The gates run as nested `just` calls rather than
# dependencies so they inherit the forced KUBECONFIG; like the dispatchers, they
# re-enter this `just` binary and justfile, handed in via [env] so the body stays
# free of interpolations and is still shellchecked.
[env('CLUSTER_JUST', just_executable())]
[env('CLUSTER_JUSTFILE', justfile())]
cluster-local-verify:
  #!/usr/bin/env bash
  set -euo pipefail
  export KUBECONFIG=.kubeconfig
  # shellcheck disable=SC2206
  dctl=(${DCTL:-nix run github:dantofa/platform#default --})
  # create already wrote .kubeconfig; refresh it anyway (harmless) so a cluster made
  # by an older dctl, or one whose file was removed, still verifies.
  "${dctl[@]}" local cluster connect
  # Everything past `connect` is cluster-type-agnostic -- same gates as any other
  # cluster type runs.
  just=("$CLUSTER_JUST" --justfile "$CLUSTER_JUSTFILE")
  "${just[@]}" cluster-verify-health
  "${just[@]}" cluster-verify-backup
  "${just[@]}" cluster-verify-image-scan

# Delete the cluster via the graceful teardown (drains DNS records, stops the
# ingress controller, reaps any tunnel). Uses $DCTL.
cluster-local-delete *args:
  #!/usr/bin/env bash
  set -euo pipefail
  # shellcheck disable=SC2206
  dctl=(${DCTL:-nix run github:dantofa/platform#default --})
  "${dctl[@]}" local cluster delete {{args}}

# List the local (kind) clusters on this machine. A thin pass-through to dctl, kept
# for verb-completeness alongside create/delete so the namespace reads the same on
# both cluster types. Uses $DCTL.
cluster-local-list:
  #!/usr/bin/env bash
  set -euo pipefail
  # shellcheck disable=SC2206
  dctl=(${DCTL:-nix run github:dantofa/platform#default --})
  "${dctl[@]}" local cluster list

# Generic smoke: create -> verify -> delete (delete runs after, on success only).
# Consumers wanting an app-inclusive e2e write their own recipe composing these.
cluster-local-test: cluster-local-create cluster-local-verify && cluster-local-delete

# Export the local cluster's CA (the trust anchor cert-manager mints, from which
# Traefik's default cert is issued) to a file, and print how to point tools at it.
# This is what replaces per-tool skip-verify flags: one anchor, understood by every
# OpenSSL/Go/Python/Node HTTP stack via the standard CA-bundle env vars. Re-run it
# after recreating the cluster -- the CA is minted per cluster, so a fresh cluster
# means a fresh anchor. Config: ${KUBECONFIG:-.kubeconfig}, ${LOCAL_CA_FILE:-.local.pem},
# ${CA_TIMEOUT:-15m}.
cluster-local-ca:
  #!/usr/bin/env bash
  set -euo pipefail
  export KUBECONFIG="${KUBECONFIG:-.kubeconfig}"
  out="${LOCAL_CA_FILE:-.local.pem}"
  # Same duration shape as kubectl's --timeout (and what downstreams already set
  # CA_TIMEOUT to), limited to the units a shared seconds budget needs.
  ca_timeout="${CA_TIMEOUT:-15m}"
  if [[ ! "$ca_timeout" =~ ^([0-9]+)([sm])$ ]]; then
    echo "CA_TIMEOUT must be whole seconds or minutes (e.g. 90s, 15m), got '$ca_timeout'" >&2
    exit 1
  fi
  budget=$((10#${BASH_REMATCH[1]}))
  [ "${BASH_REMATCH[2]}" = s ] || budget=$((budget * 60))
  # The CA Certificate is minted asynchronously once Flux has reconciled
  # cert-manager -- several minutes after bootstrap returns -- so wait for it
  # rather than failing hard. Wait for the CRD first: `kubectl wait certificate/...`
  # errors out at once (rather than waiting) while the resource type is still
  # unknown. All four waits share one ${CA_TIMEOUT} budget, so the worst case is
  # that, not a multiple of it.
  deadline=$((SECONDS + budget))
  wait_for() {
    local left=$((deadline - SECONDS))
    [ "$left" -gt 0 ] || left=1
    kubectl wait "$@" --timeout="${left}s" >/dev/null
  }
  if ! { wait_for --for=create crd/certificates.cert-manager.io \
      && wait_for --for=condition=Established crd/certificates.cert-manager.io \
      && wait_for -n cert-manager --for=create certificate/local-ca \
      && wait_for -n cert-manager --for=condition=Ready certificate/local-ca; }; then
    echo "local-ca Certificate not Ready within ${ca_timeout} -- is ${KUBECONFIG} a bootstrapped kind cluster?" >&2
    exit 1
  fi
  # Ready means cert-manager has written the local-ca Secret.
  kubectl -n cert-manager get secret local-ca -o jsonpath='{.data.tls\.crt}' | base64 -d > "$out"
  if [ ! -s "$out" ]; then
    echo "local-ca secret held no certificate" >&2
    exit 1
  fi
  abs="$(cd "$(dirname "$out")" && pwd)/$(basename "$out")"
  echo "local CA written to $abs"
  echo
  echo "Trust it for every tool in this shell:"
  echo "  export SSL_CERT_FILE=$abs CURL_CA_BUNDLE=$abs REQUESTS_CA_BUNDLE=$abs NODE_EXTRA_CA_CERTS=$abs GIT_SSL_CAINFO=$abs"
  echo
  echo "Browsers use their own store; trust it there with: just cluster local trust"

# Trust the local cluster's CA in the browsers on this machine, so the real
# https://${BASE_DOMAIN} URL opens in your everyday Chrome / Chromium / Firefox with
# no certificate flag and the browser's sandbox intact. `.dev` is on the HSTS preload
# list, so a certificate error there cannot be clicked through and http:// is
# upgraded: a trusted CA is the only way to browse the local cluster normally. The
# CA is name-constrained to ${BASE_DOMAIN} (flux/local/ca/certificate.yaml), so
# trusting it vouches for no other site. Exports the CA first (`cluster local ca`),
# then installs it into every NSS database found; re-run after recreating the
# cluster -- the new CA replaces the old one. Config: as `cluster local ca`, plus
# ${BASE_DOMAIN:-local.dantofa.dev}.
cluster-local-trust: cluster-local-ca
  @{{quote(just_executable())}} --justfile {{quote(justfile())}} cluster-local-nssdb add

# Remove what `cluster local trust` installed (and the unconstrained `dantofa-local`
# entry older docs had you import by hand). Needs no cluster.
cluster-local-untrust:
  @{{quote(just_executable())}} --justfile {{quote(justfile())}} cluster-local-nssdb remove

# The shared body of `cluster local trust` / `untrust` -- call those instead. Edits
# the NSS databases browsers on Linux keep their trusted CAs in (they ignore the
# system store that update-ca-certificates writes): Chrome/Chromium's per-user
# ~/.pki/nssdb (created when missing), the snap Chromium's, and every Firefox profile
# listed in profiles.ini for the plain, snap and flatpak installs. Each entry is
# named `dantofa-local <base domain>` and replaced, never added beside, so clusters
# for different base domains coexist while a recreated one replaces its
# predecessor. On macOS it only prints the keychain command. Needs certutil (NSS
# tools: in the cluster toolchain, or `apt install libnss3-tools`).
[positional-arguments]
cluster-local-nssdb action:
  #!/usr/bin/env bash
  set -euo pipefail
  action="$1"
  case "$action" in
    add | remove) ;;
    *) echo "usage: cluster-local-nssdb add|remove" >&2; exit 2 ;;
  esac
  ca="${LOCAL_CA_FILE:-.local.pem}"
  base="${BASE_DOMAIN:-local.dantofa.dev}"
  nick="dantofa-local ${base}"
  legacy="dantofa-local"
  if [ "$action" = add ] && [ ! -s "$ca" ]; then
    echo "no CA at $ca -- run: just cluster local ca" >&2
    exit 1
  fi
  if [ "$(uname -s)" = Darwin ]; then
    echo "macOS keeps browser trust in the keychain, which this recipe does not edit." >&2
    if [ "$action" = add ]; then
      echo "Trust the CA in your login keychain (Safari and Chrome read it) with:" >&2
      echo "  security add-trusted-cert -r trustRoot -p ssl -k \"\$HOME/Library/Keychains/login.keychain-db\" $ca" >&2
    else
      echo "Remove it with:" >&2
      echo "  security delete-certificate -c 'dantofa local development CA' \"\$HOME/Library/Keychains/login.keychain-db\"" >&2
    fi
    exit 0
  fi
  if ! command -v certutil >/dev/null; then
    echo "certutil not found: it ships with NSS tools (nixpkgs#nssTools, or apt install libnss3-tools)" >&2
    exit 1
  fi
  dbs=()
  chrome="$HOME/.pki/nssdb"
  if [ "$action" = add ] && [ ! -f "$chrome/cert9.db" ]; then
    mkdir -p "$chrome"
    certutil -N -d "sql:$chrome" --empty-password
  fi
  for d in "$chrome" "$HOME/snap/chromium/current/.pki/nssdb"; do
    if [ -f "$d/cert9.db" ]; then dbs+=("$d"); fi
  done
  for root in "$HOME/.mozilla/firefox" "$HOME/snap/firefox/common/.mozilla/firefox" \
      "$HOME/.var/app/org.mozilla.firefox/.mozilla/firefox"; do
    [ -f "$root/profiles.ini" ] || continue
    # Path= of each [ProfileN] section; relative to the root unless absolute.
    while IFS= read -r path; do
      case "$path" in /*) d="$path" ;; *) d="$root/$path" ;; esac
      if [ -f "$d/cert9.db" ]; then
        dbs+=("$d")
      else
        echo "skipping Firefox profile $d: no cert9.db (start Firefox with it once)" >&2
      fi
    done < <(awk '
      { sub(/\r$/, "") }
      /^\[/ { if (prof && path != "") print path; prof = ($0 ~ /^\[Profile[0-9]+\]$/); path = ""; next }
      prof && /^Path=/ { path = substr($0, 6) }
      END { if (prof && path != "") print path }' "$root/profiles.ini")
  done
  if [ "${#dbs[@]}" -eq 0 ]; then
    echo "no browser certificate databases found; nothing to $action"
    exit 0
  fi
  if pgrep -x firefox >/dev/null 2>&1 || pgrep -x firefox-bin >/dev/null 2>&1; then
    echo "warning: Firefox is running and may write its certificate database back on exit;" >&2
    echo "         quit it and re-run if the change does not stick." >&2
  fi
  changed=()
  for d in "${dbs[@]}"; do
    removed=0
    for n in "$legacy" "$nick"; do
      while certutil -d "sql:$d" -L -n "$n" >/dev/null 2>&1; do
        certutil -d "sql:$d" -D -n "$n"
        removed=1
      done
    done
    if [ "$action" = add ]; then
      certutil -d "sql:$d" -A -t 'C,,' -n "$nick" -i "$ca"
      changed+=("$d")
    elif [ "$removed" = 1 ]; then
      changed+=("$d")
    fi
  done
  if [ "${#changed[@]}" -eq 0 ]; then
    echo "no '$nick' entry found; nothing removed"
    exit 0
  fi
  if [ "$action" = add ]; then
    echo "trusted '$nick' (TLS servers only) in:"
  else
    echo "removed '$nick' from:"
  fi
  printf '  %s\n' "${changed[@]}"
  if [ "$action" = add ]; then
    echo "Restart the browser, then open https://${base}/"
  fi

# --- DOKS (DigitalOcean) cluster lifecycle -------------------------------------
#
# The `cluster doks` namespace mirrors `cluster local` for the verbs where a DOKS
# analogue is meaningful. Two deliberate differences from the local namespace:
#
#   * There is no `cluster doks test`. The local one is create -> verify -> delete;
#     on DOKS that provisions and destroys BILLED infrastructure behind one word.
#     Compose it yourself in a workflow where the intent is explicit.
#   * `cluster doks create` does NOT bootstrap (the local one does). A DOKS cluster
#     takes minutes to come up and is usually bootstrapped more than once with
#     different flags per environment (--dolb / --tls-issuer / --env), so the two
#     stay separate steps.
#
# Every recipe acts on ${DOKS_CLUSTER:-doks} -- a scratch-cluster default, never a
# production name -- so a mistyped or forgotten override cannot touch a real
# cluster. Point them elsewhere by exporting DOKS_CLUSTER. Needs
# DIGITALOCEAN_ACCESS_TOKEN in the environment (dctl reads it directly).

# List the DOKS clusters on the account. Uses $DCTL.
cluster-doks-list:
  #!/usr/bin/env bash
  set -euo pipefail
  # shellcheck disable=SC2206
  dctl=(${DCTL:-nix run github:dantofa/platform#default --})
  "${dctl[@]}" digitalocean cluster list

# Audit the account for Volumes, Volume Snapshots, and LoadBalancers that belong
# to no currently-live cluster -- account-wide like `cluster doks list`, not
# scoped to ${DOKS_CLUSTER}. `cluster doks delete` already reaps a cluster's own
# associated resources on teardown; this catches what that invariant can't (a
# process killed between create and a later delete, a resource created outside
# dctl entirely). `--zone <zone>` (repeatable) also reports per-cluster Cloudflare
# edge certificates whose cluster is gone; add --prune-edge-certs to delete those (and
# only those: never a shared or live cluster's, never one younger than --prune-grace).
# Exits non-zero when anything is left over.
# Uses $DCTL.
cluster-doks-audit *args:
  #!/usr/bin/env bash
  set -euo pipefail
  # shellcheck disable=SC2206
  dctl=(${DCTL:-nix run github:dantofa/platform#default --})
  "${dctl[@]}" digitalocean cluster audit {{args}}

# The base domain's Cloudflare edge certificate: `request` (order and wait until
# active), `verify` (fail unless active) or `delete`, e.g.
# `just cluster doks edge-cert verify --base-domain "$DOKS_BASE_DOMAIN"`. Bootstrap
# and `cluster doks delete` already do this; the recipe is for checking it directly.
# Needs $CLOUDFLARE_CERT_TOKEN. Uses $DCTL.
cluster-doks-edge-cert *args:
  #!/usr/bin/env bash
  set -euo pipefail
  # shellcheck disable=SC2206
  dctl=(${DCTL:-nix run github:dantofa/platform#default --})
  "${dctl[@]}" digitalocean cluster edge-cert {{args}}

# Fetch the cluster's kubeconfig so the cluster-type-agnostic recipes
# (`cluster verify health|backup|restore|image-scan`, `cluster debug`) can run
# against it -- the DOKS counterpart of `dctl local cluster connect`. `*args` pass
# through. Config: ${DOKS_CLUSTER:-doks}, ${KUBECONFIG:-.kubeconfig}.
cluster-doks-connect *args:
  #!/usr/bin/env bash
  set -euo pipefail
  cluster="${DOKS_CLUSTER:-doks}"
  kubeconfig="${KUBECONFIG:-.kubeconfig}"
  # shellcheck disable=SC2206
  dctl=(${DCTL:-nix run github:dantofa/platform#default --})
  "${dctl[@]}" digitalocean cluster connect "$cluster" --output "$kubeconfig" {{args}}

# Create the DOKS cluster. --wait so it is actually running when the recipe
# returns, since `cluster doks bootstrap` needs a reachable API server. `*args`
# pass through to create (--ha, --node-pool-size, --region, --node-pool-min/max,
# --version, --tag). Config: ${DOKS_CLUSTER:-doks}.
cluster-doks-create *args:
  #!/usr/bin/env bash
  set -euo pipefail
  cluster="${DOKS_CLUSTER:-doks}"
  # shellcheck disable=SC2206
  dctl=(${DCTL:-nix run github:dantofa/platform#default --})
  echo "Creating DOKS cluster '${cluster}' (billed infrastructure)..."
  "${dctl[@]}" digitalocean cluster create --name "$cluster" --wait {{args}}

# Bootstrap the platform onto an already-created DOKS cluster. `*args` pass through
# and carry the per-environment decisions (--dolb, --tls-issuer, --env,
# --grafana-cloud); dctl reads the bws secret-zero and the Spaces region from the
# environment itself. Config: ${DOKS_CLUSTER:-doks},
# ${DOKS_BASE_DOMAIN:-doks.dantofa.dev}.
cluster-doks-bootstrap *args:
  #!/usr/bin/env bash
  set -euo pipefail
  cluster="${DOKS_CLUSTER:-doks}"
  base_domain="${DOKS_BASE_DOMAIN:-doks.dantofa.dev}"
  # shellcheck disable=SC2206
  dctl=(${DCTL:-nix run github:dantofa/platform#default --})
  "${dctl[@]}" digitalocean cluster bootstrap "$cluster" --base-domain "$base_domain" {{args}}

# Delete the DOKS cluster via the graceful teardown (drains DNS records, stops the
# ingress controller, reaps any tunnel). Destroys billed infrastructure, so the
# target is echoed before acting -- read it. `*args` pass through (--force,
# --no-teardown). Config: ${DOKS_CLUSTER:-doks}.
cluster-doks-delete *args:
  #!/usr/bin/env bash
  set -euo pipefail
  cluster="${DOKS_CLUSTER:-doks}"
  # shellcheck disable=SC2206
  dctl=(${DCTL:-nix run github:dantofa/platform#default --})
  echo "Deleting DOKS cluster '${cluster}' and its ingress DNS records..."
  "${dctl[@]}" digitalocean cluster delete "$cluster" {{args}}

# Run Playwright against the local cluster. Nothing has to be injected into the
# browser any more (the real URL resolves and connects on its own) — set
# `baseURL: https://${BASE_DOMAIN}` and `ignoreHTTPSErrors: true` in your
# playwright.config and run Playwright directly; this recipe just exports BASE_URL
# for a config that reads it. Pin @playwright/test to the flake's playwright-driver.
# `*args` pass through (e.g. `test`). Config: ${PLAYWRIGHT:-npx playwright}.
cluster-local-playwright *args:
  #!/usr/bin/env bash
  set -euo pipefail
  BASE_URL="https://${BASE_DOMAIN:-local.dantofa.dev}"
  export BASE_URL
  # shellcheck disable=SC2206
  playwright=(${PLAYWRIGHT:-npx playwright})
  "${playwright[@]}" {{args}}

# curl the local cluster ingress at its real URL. Only --insecure is still needed
# (Traefik serves a self-signed cert locally); resolution and routing need nothing.
# `*args` pass through (the URL + any flags). Assumes a bootstrapped local cluster.
cluster-local-curl *args:
  #!/usr/bin/env bash
  set -euo pipefail
  curl --insecure {{args}}

# Snapshot cluster + Flux state into ${DIAG_DIR:-preview-diagnostics} for CI to
# upload as artifacts on a failed run (the cluster is destroyed afterwards, so this is the
# only surviving record). Everything is best-effort: a partial capture from a
# half-provisioned or unreachable cluster is still worth keeping, so this recipe
# never fails the run. Reads KUBECONFIG (falls back to ./.kubeconfig).
cluster-debug:
  #!/usr/bin/env bash
  set -uo pipefail
  out="${DIAG_DIR:-preview-diagnostics}"
  mkdir -p "$out"
  export KUBECONFIG="${KUBECONFIG:-.kubeconfig}"
  if [ ! -s "$KUBECONFIG" ] || ! kubectl cluster-info >"$out/cluster-info.txt" 2>&1; then
    echo "cluster API unreachable via '$KUBECONFIG' (never provisioned or still coming up); in-cluster state not captured" \
      | tee "$out/README.txt"
    exit 0
  fi
  # Flux reconciliation state + failure reasons.
  # Every Flux kind, by group-qualified name (bare `providers`/`alerts` can collide
  # with other operators' CRDs). kubectl rather than `flux get all`, so the module
  # needs no flux CLI.
  kubectl get kustomizations.kustomize.toolkit.fluxcd.io,helmreleases.helm.toolkit.fluxcd.io,gitrepositories.source.toolkit.fluxcd.io,ocirepositories.source.toolkit.fluxcd.io,helmrepositories.source.toolkit.fluxcd.io,helmcharts.source.toolkit.fluxcd.io,buckets.source.toolkit.fluxcd.io,imagerepositories.image.toolkit.fluxcd.io,imagepolicies.image.toolkit.fluxcd.io,imageupdateautomations.image.toolkit.fluxcd.io,alerts.notification.toolkit.fluxcd.io,providers.notification.toolkit.fluxcd.io,receivers.notification.toolkit.fluxcd.io \
    -A -o wide >"$out/flux-resources.txt" 2>&1 || true
  kubectl describe kustomizations,helmreleases -A >"$out/flux-describe.txt" 2>&1 || true
  # The Flux install itself: the operator's FluxInstance (version, components, Ready).
  kubectl get fluxinstances -A -o yaml >"$out/flux-instance.yaml" 2>&1 || true
  # Secrets plumbing (ESO / cert-manager) - a common bootstrap failure point.
  kubectl get externalsecrets,clustersecretstores,clusterissuers,certificates \
    -A -o wide >"$out/secrets-resources.txt" 2>&1 || true
  kubectl describe externalsecrets,clustersecretstores -A >"$out/secrets-describe.txt" 2>&1 || true
  # cert-manager issuance chain: ClusterIssuer readiness, and the ACME
  # Certificate -> CertificateRequest -> Order -> Challenge chain that stalls
  # when DNS-01 (or the solver token secret) is not right. Plus the controller
  # log (a Running pod, so not covered by the not-settled loop below).
  kubectl get certificaterequests,orders,challenges -A -o wide \
    >"$out/cert-manager-chain.txt" 2>&1 || true
  kubectl describe clusterissuers,certificates,certificaterequests,orders,challenges -A \
    >"$out/cert-manager-describe.txt" 2>&1 || true
  kubectl -n cert-manager logs deploy/cert-manager --tail=400 \
    >"$out/logs_cert-manager.txt" 2>&1 || true
  # Workloads, scheduling, events.
  kubectl get pods -A -o wide >"$out/pods.txt" 2>&1 || true
  kubectl get nodes -o wide >"$out/nodes.txt" 2>&1 || true
  kubectl get events -A --sort-by=.lastTimestamp >"$out/events.txt" 2>&1 || true
  # Logs (current + previous container) for every pod not settled Running/Completed.
  kubectl get pods -A --no-headers 2>/dev/null \
    | awk '$4!="Running" && $4!="Completed"{print $1" "$2}' \
    | while read -r ns pod; do
        kubectl -n "$ns" logs "$pod" --all-containers --tail=200 \
          >"$out/logs_${ns}_${pod}.txt" 2>&1 || true
        kubectl -n "$ns" logs "$pod" --all-containers --previous --tail=200 \
          >"$out/logs_${ns}_${pod}_previous.txt" 2>&1 || true
      done
  # Flux reconciler logs (carry the reconcile errors themselves).
  for c in source-controller kustomize-controller helm-controller; do
    kubectl -n flux-system logs "deploy/$c" --tail=300 \
      >"$out/logs_flux-system_${c}.txt" 2>&1 || true
  done
  # Kyverno generates objects platform features rely on (e.g. a CNPG database's
  # backup destination) in its background controller, which records why it could
  # not in its log and in the UpdateRequest it worked from -- a missing generated
  # object otherwise shows up only as a downstream timeout. The admission
  # controller's log covers policies rejecting or mutating a request.
  for c in background-controller admission-controller; do
    kubectl -n kyverno-system logs "deploy/kyverno-$c" --all-containers --tail=600 \
      >"$out/logs_kyverno-system_${c}.txt" 2>&1 || true
  done
  kubectl get updaterequests.kyverno.io -A -o yaml >"$out/kyverno-updaterequests.yaml" 2>&1 || true
  kubectl get validatingpolicies,mutatingpolicies,generatingpolicies -o wide \
    >"$out/kyverno-policies.txt" 2>&1 || true
  # Ingress + DNS path: the Ingress status carries the LoadBalancer address
  # external-dns reads, and external-dns' own log says whether it found the zone
  # and created/updated the record (a Running pod, so not covered by the loop
  # above). The cloudflare-tunnel controller is the local-cluster equivalent.
  kubectl get ingress -A -o wide >"$out/ingresses.txt" 2>&1 || true
  kubectl describe ingress -A >"$out/ingress-describe.txt" 2>&1 || true
  kubectl -n external-dns logs deploy/external-dns --tail=400 \
    >"$out/logs_external-dns.txt" 2>&1 || true
  kubectl -n tunnel logs deploy/cloudflare-tunnel-ingress-controller --tail=400 \
    >"$out/logs_tunnel-controller.txt" 2>&1 || true
  echo "diagnostics captured to $out/"
