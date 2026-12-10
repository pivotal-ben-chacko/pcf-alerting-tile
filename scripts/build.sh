#!/usr/bin/env bash
# Builds build/pcf-alerting-<version>.pivotal:
#   1. cross-compiles the Go health monitor for the stemcell (linux/amd64)
#   2. `bosh create-release` packs it into a BOSH release tarball
#   3. `kiln bake` assembles tile/ and the release into a .pivotal
#
# Usage: scripts/build.sh [version]        (default: contents of ./VERSION)
# Env:   SKIP_TESTS=1                      skip `go test`
# The stemcell the tile asks for is set in tile/Kilnfile.lock.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
VERSION="${1:-$(tr -d '[:space:]' < "${ROOT}/VERSION")}"

for tool in go bosh kiln ruby; do
  command -v "${tool}" >/dev/null || {
    echo "${tool} not found. Install: brew install cloudfoundry/tap/bosh-cli; brew tap pivotal-cf/kiln https://github.com/pivotal-cf/kiln && brew install kiln" >&2
    exit 1
  }
done
# kiln stamps the tile with the git revision and refuses to bake without one.
git -C "${ROOT}" rev-parse --verify --quiet HEAD >/dev/null || {
  echo "kiln needs a git repository with at least one commit; commit the project first." >&2
  exit 1
}

"${ROOT}/scripts/check-metadata.rb"

BUILD="${ROOT}/build"
RELEASES="${BUILD}/releases"
OUT="${BUILD}/pcf-alerting-${VERSION}.pivotal"
rm -rf "${RELEASES}" "${OUT}"
mkdir -p "${RELEASES}"

echo "==> Building health-monitor ${VERSION} (linux/amd64)"
(
  cd "${ROOT}/src/health-monitor"
  [ -n "${SKIP_TESTS:-}" ] || go test -mod=vendor ./...
  CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -mod=vendor -trimpath -ldflags "-s -w" \
    -o "${ROOT}/release/src/health-monitor/health-monitor" .
)

echo "==> Creating BOSH release"
# bosh records every dev release it creates and refuses to reuse a version.
# The index is a gitignored build byproduct, so start clean each time.
rm -rf "${ROOT}/release/dev_releases" "${ROOT}/release/.dev_builds"
bosh create-release --dir "${ROOT}/release" --force \
  --version "${VERSION}" --tarball "${RELEASES}/pcf-alerting-${VERSION}.tgz"

echo "==> Baking tile"
(
  cd "${ROOT}/tile"
  # --skip-fetch: the only release is the one built above, nothing to download.
  kiln bake --skip-fetch --version "${VERSION}" \
    --releases-directory "${RELEASES}" --output-file "${OUT}"
)
echo "Built ${OUT}"
