#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
TOOLS_DIR="${ROOT_DIR}/.tools"
GOLANGCI_LINT_VERSION="2.16.0"

mkdir -p "${TOOLS_DIR}"

detect_os() {
  case "$(uname -s)" in
    Linux)  echo "linux" ;;
    Darwin) echo "darwin" ;;
    *)      echo "unsupported OS: $(uname -s)" >&2; exit 1 ;;
  esac
}

detect_arch() {
  case "$(uname -m)" in
    x86_64|amd64)  echo "amd64" ;;
    arm64|aarch64) echo "arm64" ;;
    *)             echo "unsupported arch: $(uname -m)" >&2; exit 1 ;;
  esac
}

checksum_for() {
  case "$1" in
    darwin-amd64) echo "7710ab59de86192b35ec8426689c2f872a76ee4bd9bb32d1b5250a46bcdbe073" ;;
    darwin-arm64) echo "8f3104e0d219eab74e020263cc3b7a19f5b8868bbf4778ccce2eaaa86bfe5bcf" ;;
    linux-amd64)  echo "9bb2f6f4a1d527a30f4dbf185efcb6435e86578f3bef62eb0a476467ca15e758" ;;
    linux-arm64)  echo "528fd13315d32c624407cbd1f8e0193cbb469c3911ff5c998fbc5a40091e1066" ;;
    *)            echo "no checksum for $1" >&2; exit 1 ;;
  esac
}

verify_sha256() {
  local file="$1" expected="$2" actual
  if command -v sha256sum >/dev/null 2>&1; then
    actual="$(sha256sum "${file}" | awk '{print $1}')"
  else
    actual="$(shasum -a 256 "${file}" | awk '{print $1}')"
  fi
  if [[ "${actual}" != "${expected}" ]]; then
    echo "checksum mismatch for ${file}: got ${actual}, want ${expected}" >&2
    exit 1
  fi
}

install_golangci_lint() {
  local bin="${TOOLS_DIR}/golangci-lint"
  if [[ -x "${bin}" ]] && "${bin}" version --short 2>/dev/null | grep -qx "${GOLANGCI_LINT_VERSION}"; then
    return 0
  fi

  local os arch archive url expected tmp
  os="$(detect_os)"
  arch="$(detect_arch)"
  archive="golangci-lint-${GOLANGCI_LINT_VERSION}-${os}-${arch}.tar.gz"
  url="https://github.com/golangci/golangci-lint/releases/download/v${GOLANGCI_LINT_VERSION}/${archive}"
  expected="$(checksum_for "${os}-${arch}")"

  tmp="$(mktemp -d)"
  trap 'rm -rf "${tmp}"' RETURN

  echo "Installing golangci-lint v${GOLANGCI_LINT_VERSION} (${os}/${arch})..."
  curl -fsSL "${url}" -o "${tmp}/${archive}"
  verify_sha256 "${tmp}/${archive}" "${expected}"
  tar -xzf "${tmp}/${archive}" -C "${tmp}"
  mv "${tmp}/golangci-lint-${GOLANGCI_LINT_VERSION}-${os}-${arch}/golangci-lint" "${bin}"
  chmod +x "${bin}"
}

install_golangci_lint
