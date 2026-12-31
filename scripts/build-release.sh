#!/usr/bin/env bash
set -euo pipefail

VERSION="${1:-}"
if [ -z "$VERSION" ]; then
  echo "usage: $0 <version>" >&2
  exit 2
fi

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
DIST_DIR="${ROOT_DIR}/dist"
MODULE="github.com/brian-nunez/gh-dispatch"
TARGETS=(
  "darwin/arm64"
  "darwin/amd64"
  "linux/amd64"
  "linux/arm64"
)

rm -rf "${DIST_DIR}"
mkdir -p "${DIST_DIR}"

for target in "${TARGETS[@]}"; do
  os="${target%/*}"
  arch="${target#*/}"
  stage="$(mktemp -d)"
  bin_path="${stage}/gh-dispatch"
  archive_name="gh-dispatch-${VERSION}-${os}-${arch}.tar.gz"

  echo "Building ${archive_name}..."
  CGO_ENABLED=0 GOOS="${os}" GOARCH="${arch}" \
    go build -trimpath \
      -ldflags "-s -w -X ${MODULE}/internal/cli.Version=${VERSION}" \
      -o "${bin_path}" \
      "${ROOT_DIR}"

  cp "${ROOT_DIR}/README.md" "${stage}/README.md"
  tar -czf "${DIST_DIR}/${archive_name}" -C "${stage}" gh-dispatch README.md
  rm -rf "${stage}"
done

(
  cd "${DIST_DIR}"
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum ./*.tar.gz | sed 's| \./| |' > checksums.txt
  else
    shasum -a 256 ./*.tar.gz | sed 's| \./| |' > checksums.txt
  fi
)

echo "Built release artifacts in ${DIST_DIR}:"
ls -lh "${DIST_DIR}"
