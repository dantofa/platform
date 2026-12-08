#!/usr/bin/env bash
# Copy the platform's generated files from the devbox profile into the project:
# the cluster.just module, the base accepted-CVE list, and the agent skill. The
# plugin's init_hook runs this on every `devbox shell`; run it by hand after
# `devbox update` inside an already-open shell, where devbox skips the init_hook
# (`devbox run` from a shell of the same project does too), so the copies would
# otherwise stay at the previous rev while dctl and the lock move on.
#
# These are build output (gitignored, overwritten every time), not scaffolds.
set -euo pipefail

src="${DEVBOX_PACKAGES_DIR:?run inside a devbox shell of a project using the platform plugin}"

mkdir -p .just .claude/skills/dantofa-platform
install -m 0644 "$src/cluster.just" .just/cluster.just
# A leading-dot filename does not survive the Nix profile merge, hence the rename.
install -m 0644 "$src/trivyignore-cluster" .just/.trivyignore-base
install -m 0644 "$src/SKILL.md" .claude/skills/dantofa-platform/SKILL.md
