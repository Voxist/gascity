#!/usr/bin/env bash
set -euo pipefail

# Installs the bd the v1.5.0-rc1 gc shipped with, off PATH, for the rc1 phase of
# TestSplitStorageMigratedFormulaCompletes/MigratedByV150RC1, and exports
# GC_ACCEPTANCE_SPLIT_RC1_BD_BIN to later steps.
#
# That phase must run a bd whose schema rc1's linked beads library opens. The
# bd rc1 was released with is the tag's own deps.env BD_VERSION: reading it
# from the tag keeps the two in step whatever this tree's bd pins become. It is
# a release, so install-bd-archive.sh downloads it and verifies its pinned
# SHA-256; BD_SOURCE_REF is blanked because the job env sets it for the bd
# under test.
#
# Usage: install-split-rc1-bd.sh [TAG]   (default v1.5.0-rc1; the tag must be
# fetched already)

tag="${1:-v1.5.0-rc1}"
pins="$(git show "${tag}:deps.env")"
version="$(printf '%s\n' "$pins" | sed -n 's/^BD_VERSION=//p' | tr -d "\"' ")"
if [[ -z "$version" ]]; then
  echo "::error::${tag}:deps.env has no BD_VERSION" >&2
  exit 1
fi
if printf '%s\n' "$pins" | grep -qE '^BD_SOURCE_REF=.+'; then
  echo "::error::${tag}:deps.env pins a source-built bd; only a release is supported here" >&2
  exit 1
fi

dir="${RUNNER_TEMP:?RUNNER_TEMP is unset}/split-rc1-bd"
BD_SOURCE_REF="" BD_INSTALL_BIN_DIR="$dir" \
  "$(dirname "${BASH_SOURCE[0]}")/install-bd-archive.sh" "$version"

reported="$("${dir}/bd" version)"
if [[ "$reported" != *"${version#v}"* ]]; then
  echo "::error::${dir}/bd reports \"${reported}\", not ${tag}'s bd ${version}" >&2
  exit 1
fi
echo "GC_ACCEPTANCE_SPLIT_RC1_BD_BIN=${dir}/bd" >> "${GITHUB_ENV:?GITHUB_ENV is unset}"
