#!/usr/bin/env bash
set -euo pipefail

REPO="${NIANGAO_GITHUB_REPO:-guix4ever/niangao}"
INSTALL_DIR="${HOME}/.niangao/bin"
BIN="${NIANGAO_BIN:-}"

if [[ -z "${BIN}" ]]; then
  if [[ -x "${INSTALL_DIR}/niangao" ]]; then
    BIN="${INSTALL_DIR}/niangao"
  elif command -v niangao >/dev/null 2>&1; then
    BIN="$(command -v niangao)"
  fi
fi

if [[ -z "${BIN}" || ! -x "${BIN}" ]]; then
  OS="$(uname -s | tr '[:upper:]' '[:lower:]')"
  RAW_ARCH="$(uname -m)"
  case "${RAW_ARCH}" in
    arm64|aarch64) ARCH="arm64" ;;
    x86_64|amd64)  ARCH="amd64" ;;
    *)
      echo "[niangao] unsupported architecture: ${RAW_ARCH}" >&2
      exit 1
      ;;
  esac
  if [[ "${OS}" != "darwin" ]]; then
    echo "[niangao] macOS script invoked on ${OS}; on Windows use scripts/niangao.ps1" >&2
    exit 1
  fi

  ASSET="niangao-darwin-${ARCH}.tar.gz"
  TAG="$(curl -fsSL "https://api.github.com/repos/${REPO}/releases/latest" 2>/dev/null | grep -m1 '"tag_name"' | sed -E 's/.*"tag_name":[[:space:]]*"([^"]+)".*/\1/' || true)"
  if [[ -n "${TAG}" ]]; then
    BASE_URL="https://github.com/${REPO}/releases/download/${TAG}"
  else
    BASE_URL="https://github.com/${REPO}/releases/latest/download"
  fi
  TMP_DIR="$(mktemp -d)"
  trap 'rm -rf "${TMP_DIR}"' EXIT

  echo "[niangao] first-run bootstrap: downloading ${ASSET} from github.com/${REPO} ..." >&2
  curl -fsSL "${BASE_URL}/${ASSET}" -o "${TMP_DIR}/${ASSET}"
  if curl -fsSL "${BASE_URL}/SHA256SUMS.txt" -o "${TMP_DIR}/SHA256SUMS.txt" 2>/dev/null; then
    EXPECTED="$(grep "  ${ASSET}\$" "${TMP_DIR}/SHA256SUMS.txt" | awk '{print $1}' || true)"
    if [[ -n "${EXPECTED}" ]]; then
      ACTUAL="$(shasum -a 256 "${TMP_DIR}/${ASSET}" | awk '{print $1}')"
      if [[ "${EXPECTED}" != "${ACTUAL}" ]]; then
        echo "[niangao] SHA256 mismatch for ${ASSET}: expected ${EXPECTED}, got ${ACTUAL}" >&2
        exit 1
      fi
    fi
  fi

  mkdir -p "${INSTALL_DIR}"
  tar -xzf "${TMP_DIR}/${ASSET}" -C "${INSTALL_DIR}"
  chmod +x "${INSTALL_DIR}/niangao"
  if [[ -d "${INSTALL_DIR}/NiangaoDriver.app" ]]; then
    chmod +x "${INSTALL_DIR}/NiangaoDriver.app/Contents/MacOS/niangao-driver" || true
    xattr -dr com.apple.quarantine "${INSTALL_DIR}/NiangaoDriver.app" "${INSTALL_DIR}/niangao" 2>/dev/null || true
  fi
  BIN="${INSTALL_DIR}/niangao"
fi

exec "${BIN}" "$@"
