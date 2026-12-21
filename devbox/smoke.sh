#!/usr/bin/env bash
# Assertions for the devbox-plugin smoke test (see .github/workflows/devbox.yml).
# Runs inside the synthetic consumer's devbox environment, CWD = the harness dir,
# after `devbox install` has applied the plugin (packages + init_hook + env).
set -euo pipefail

echo "--- toolchain on PATH (from the plugin's packages) ---"
for t in dctl kubectl velero jq just; do
  command -v "$t" >/dev/null || { echo "MISSING: $t"; exit 1; }
  echo "  ok $t"
done

echo "--- files materialized into ./.just (init_hook) ---"
test -f .just/cluster.just || { echo "cluster.just not materialized"; exit 1; }
test -f .just/.trivyignore-base || { echo ".trivyignore-base not materialized"; exit 1; }

echo "--- skill materialized for Claude Code (init_hook) ---"
test -f .claude/skills/dantofa-platform/SKILL.md || { echo "SKILL.md not materialized"; exit 1; }

echo "--- a stale .just/cluster.just warns, and platform-sync refreshes it ---"
# Simulates `devbox update` in an open shell: the profile moved, the copy did not.
# An appended comment keeps the module valid, so the dispatcher still runs. The
# area does not exist, so the dispatch itself fails: capture the output first --
# under pipefail, piping it straight into grep would take just's exit status.
echo '# stale rev' >> .just/cluster.just
out="$(just cluster no-such-area 2>&1 || true)"
grep -qF "platform-sync.sh" <<<"$out" \
  || { echo "no drift warning for a stale cluster.just:"; echo "$out"; exit 1; }
bash "$DEVBOX_PACKAGES_DIR/platform-sync.sh"
cmp -s .just/cluster.just "$DEVBOX_PACKAGES_DIR/cluster.just" \
  || { echo "platform-sync did not refresh cluster.just"; exit 1; }
out="$(just cluster no-such-area 2>&1 || true)"
if grep -qF "platform-sync.sh" <<<"$out"; then
  echo "drift warning shown for an up-to-date cluster.just:"; echo "$out"; exit 1
fi
echo "  ok warned when stale, refreshed, quiet after"

echo "--- generated + local paths ignored, idempotently (init_hook) ---"
for p in '.kubeconfig' '.local.pem' '.just/' '.devbox/' '.claude/skills/dantofa-platform/'; do
  grep -qxF "$p" .gitignore || { echo ".gitignore missing entry: $p"; exit 1; }
  test "$(grep -cxF "$p" .gitignore)" -eq 1 || { echo ".gitignore duplicated entry: $p"; exit 1; }
  echo "  ok $p"
done

echo "--- env set + base ignore resolves to a real, non-empty file ---"
echo "DCTL=${DCTL:?DCTL not set by plugin}  TRIVYIGNORE_BASE=${TRIVYIGNORE_BASE:?TRIVYIGNORE_BASE not set}"
test -s "$TRIVYIGNORE_BASE"

echo "--- consumer justfile gained the cluster.just import (init_hook) ---"
# The harness seeded a justfile with its own recipe and no trailing newline, so
# this covers the append path AND that appending did not splice onto that line.
test -f justfile || { echo "justfile missing"; exit 1; }
test "$(grep -cF ".just/cluster.just" justfile)" -eq 1 \
  || { echo "import missing or duplicated in justfile"; exit 1; }
just --summary | tr ' ' '\n' | grep -qx 'app-build' \
  || { echo "the consumer's own recipe did not survive"; exit 1; }
echo "  ok import present once, app-build intact"

echo "--- ensure-justfile creates a justfile when the project has none ---"
probe="$(mktemp -d)"
( cd "$probe" && bash "$DEVBOX_PACKAGES_DIR/ensure-justfile.sh" >/dev/null )
test -f "$probe/justfile" || { echo "no justfile created"; exit 1; }
grep -qF ".just/cluster.just" "$probe/justfile" || { echo "created justfile lacks the import"; exit 1; }
# Idempotent: a second run must not add a second import.
( cd "$probe" && bash "$DEVBOX_PACKAGES_DIR/ensure-justfile.sh" >/dev/null )
test "$(grep -cF ".just/cluster.just" "$probe/justfile")" -eq 1 \
  || { echo "import duplicated on re-run"; exit 1; }
rm -rf "$probe"
echo "  ok created once, idempotent"

echo "--- consumer gained a Renovate config extending the platform preset (init_hook) ---"
test -f renovate.json5 || { echo "renovate.json5 not scaffolded"; exit 1; }
grep -qF "dantofa/platform//.github/renovate/preset" renovate.json5 \
  || { echo "scaffolded renovate.json5 lacks the preset"; exit 1; }
echo "  ok scaffolded"

echo "--- ensure-renovate creates once, never edits an existing config ---"
probe="$(mktemp -d)"
( cd "$probe" && bash "$DEVBOX_PACKAGES_DIR/ensure-renovate.sh" >/dev/null )
test -f "$probe/renovate.json5" || { echo "no renovate.json5 created"; exit 1; }
rm -rf "$probe"
probe="$(mktemp -d)"
mkdir -p "$probe/.github"
printf '{ "extends": ["config:recommended"] }\n' > "$probe/.github/renovate.json"
before="$(cat "$probe/.github/renovate.json")"
( cd "$probe" && bash "$DEVBOX_PACKAGES_DIR/ensure-renovate.sh" | grep -q 'does not extend' ) \
  || { echo "no hint for an existing config lacking the preset"; exit 1; }
test ! -e "$probe/renovate.json5" || { echo "created a second config next to an existing one"; exit 1; }
test "$(cat "$probe/.github/renovate.json")" = "$before" || { echo "existing config was modified"; exit 1; }
rm -rf "$probe"
echo "  ok created once, existing config untouched"

echo "--- consumer gained the devbox-update caller workflow (init_hook) ---"
test -f .github/workflows/devbox-update.yml || { echo "devbox-update.yml not scaffolded"; exit 1; }
grep -qF "dantofa/platform/.github/workflows/devbox-update.yml" .github/workflows/devbox-update.yml \
  || { echo "scaffolded workflow does not call the reusable workflow"; exit 1; }
echo "  ok scaffolded"

echo "--- ensure-devbox-update creates once, never edits an existing file ---"
probe="$(mktemp -d)"
( cd "$probe" && bash "$DEVBOX_PACKAGES_DIR/ensure-devbox-update.sh" >/dev/null )
test -f "$probe/.github/workflows/devbox-update.yml" || { echo "no workflow created"; exit 1; }
rm -rf "$probe"
probe="$(mktemp -d)"
mkdir -p "$probe/.github/workflows"
printf 'name: mine\n' > "$probe/.github/workflows/devbox-update.yml"
( cd "$probe" && bash "$DEVBOX_PACKAGES_DIR/ensure-devbox-update.sh" >/dev/null )
test "$(cat "$probe/.github/workflows/devbox-update.yml")" = "name: mine" \
  || { echo "existing workflow was modified"; exit 1; }
rm -rf "$probe"
echo "  ok created once, existing file untouched"

echo "--- consumer gained the preview caller workflow, disabled until opt-in (init_hook) ---"
test -f .github/workflows/preview.yml || { echo "preview.yml not scaffolded"; exit 1; }
grep -qF "dantofa/platform/.github/workflows/preview.yml" .github/workflows/preview.yml \
  || { echo "scaffolded workflow does not call the reusable workflow"; exit 1; }
grep -qF "vars.PR_PREVIEW_DOMAIN_SUFFIX != ''" .github/workflows/preview.yml \
  || { echo "scaffolded preview is not opt-in (billed clusters per PR)"; exit 1; }
echo "  ok scaffolded, opt-in guard present"

echo "--- ensure-preview creates once, never edits an existing file ---"
probe="$(mktemp -d)"
( cd "$probe" && bash "$DEVBOX_PACKAGES_DIR/ensure-preview.sh" >/dev/null )
test -f "$probe/.github/workflows/preview.yml" || { echo "no workflow created"; exit 1; }
rm -rf "$probe"
probe="$(mktemp -d)"
mkdir -p "$probe/.github/workflows"
printf 'name: mine\n' > "$probe/.github/workflows/preview.yml"
( cd "$probe" && bash "$DEVBOX_PACKAGES_DIR/ensure-preview.sh" >/dev/null )
test "$(cat "$probe/.github/workflows/preview.yml")" = "name: mine" \
  || { echo "existing workflow was modified"; exit 1; }
rm -rf "$probe"
echo "  ok created once, existing file untouched"

echo "--- ensure-preview leaves a project that already has preview.yaml alone ---"
probe="$(mktemp -d)"
mkdir -p "$probe/.github/workflows"
printf 'name: mine\n' > "$probe/.github/workflows/preview.yaml"
( cd "$probe" && bash "$DEVBOX_PACKAGES_DIR/ensure-preview.sh" >/dev/null )
test ! -e "$probe/.github/workflows/preview.yml" || { echo "scaffolded next to an existing preview.yaml"; exit 1; }
rm -rf "$probe"
echo "  ok no second preview workflow"

echo "--- a component package shares the profile without clashing ---"
# The harness adds the fixture components the way a component plugin ships one:
# everything under its own <name>/ directory. The platform's top-level files must
# still be the platform's, and dctl must find the bundles through the profile's
# symlinks, valid and in dependency order (no cluster needed for --dry-run).
for f in cluster.just SKILL.md platform-sync.sh; do
  test -e "$DEVBOX_PACKAGES_DIR/$f" || { echo "platform file $f missing from the profile"; exit 1; }
done
cmp -s .just/cluster.just "$DEVBOX_PACKAGES_DIR/cluster.just" \
  || { echo "cluster.just in the profile is not the platform's"; exit 1; }
for c in component-fixture-a component-fixture-b; do
  test -f "$DEVBOX_PACKAGES_DIR/$c/component.yaml" || { echo "$c missing from the profile"; exit 1; }
done
plan="$(dctl component install --all --dry-run)"
order="$(jq -r '[.install[].component] | join(",")' <<<"$plan")"
test "$order" = "fixture-a,fixture-b" || { echo "unexpected plan: $plan"; exit 1; }
echo "  ok platform files intact, bundles discovered in order ($order)"

echo "--- just cluster … dispatch routes to the flat recipes ---"
just --dry-run cluster verify backup 2>&1 | grep -q 'cluster-verify'
just --dry-run cluster verify image-scan 2>&1 | grep -q 'cluster-verify'
just --dry-run cluster debug 2>&1 | grep -q 'cluster-debug'

echo "DEVBOX PLUGIN SMOKE OK"
