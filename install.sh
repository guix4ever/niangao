#!/usr/bin/env bash
set -euo pipefail

REPO="${NIANGAO_GITHUB_REPO:-guix4ever/niangao}"
INSTALL_DIR="${HOME}/.niangao/bin"
LOCAL_BIN="${HOME}/.local/bin"

OS="$(uname -s | tr '[:upper:]' '[:lower:]')"
if [[ "${OS}" != "darwin" ]]; then
  echo "[niangao] install.sh currently targets macOS (darwin). On Windows run:" >&2
  echo "  irm https://raw.githubusercontent.com/${REPO}/main/install.ps1 | iex" >&2
  exit 1
fi

RAW_ARCH="$(uname -m)"
case "${RAW_ARCH}" in
  arm64|aarch64) ARCH="arm64" ;;
  x86_64|amd64)  ARCH="amd64" ;;
  *)
    echo "[niangao] unsupported architecture: ${RAW_ARCH}" >&2
    exit 1
    ;;
esac

ASSET="niangao-darwin-${ARCH}.tar.gz"
TAG="$(curl -fsSL "https://api.github.com/repos/${REPO}/releases/latest" 2>/dev/null | grep -m1 '"tag_name"' | sed -E 's/.*"tag_name":[[:space:]]*"([^"]+)".*/\1/' || true)"
if [[ -n "${TAG}" ]]; then
  BASE_URL="https://github.com/${REPO}/releases/download/${TAG}"
else
  BASE_URL="https://github.com/${REPO}/releases/latest/download"
fi
RAW_URL="https://raw.githubusercontent.com/${REPO}/main"
TMP_DIR="$(mktemp -d)"
trap 'rm -rf "${TMP_DIR}"' EXIT

echo "==> Downloading ${ASSET} from github.com/${REPO} ..."
curl -fsSL "${BASE_URL}/${ASSET}" -o "${TMP_DIR}/${ASSET}"

if curl -fsSL "${BASE_URL}/SHA256SUMS.txt" -o "${TMP_DIR}/SHA256SUMS.txt" 2>/dev/null; then
  EXPECTED="$(grep "  ${ASSET}\$" "${TMP_DIR}/SHA256SUMS.txt" | awk '{print $1}' || true)"
  if [[ -n "${EXPECTED}" ]]; then
    ACTUAL="$(shasum -a 256 "${TMP_DIR}/${ASSET}" | awk '{print $1}')"
    if [[ "${EXPECTED}" != "${ACTUAL}" ]]; then
      echo "[niangao] SHA256 verification failed for ${ASSET}" >&2
      exit 1
    fi
    echo "==> SHA256 verified (${ACTUAL:0:16}...)"
  fi
fi

mkdir -p "${INSTALL_DIR}" "${LOCAL_BIN}"
tar -xzf "${TMP_DIR}/${ASSET}" -C "${INSTALL_DIR}"
chmod +x "${INSTALL_DIR}/niangao"
if [[ -d "${INSTALL_DIR}/NiangaoDriver.app" ]]; then
  chmod +x "${INSTALL_DIR}/NiangaoDriver.app/Contents/MacOS/niangao-driver" || true
  xattr -dr com.apple.quarantine "${INSTALL_DIR}/NiangaoDriver.app" "${INSTALL_DIR}/niangao" 2>/dev/null || true
fi
ln -sf "${INSTALL_DIR}/niangao" "${LOCAL_BIN}/niangao"

# Download portable Skill files and install to ~/.agents/skills/niangao + Doubao Desktop (if present)
SKILL_STAGE="${TMP_DIR}/niangao-skill"
mkdir -p "${SKILL_STAGE}/scripts"
curl -fsSL "${RAW_URL}/skills/niangao/SKILL.md" -o "${SKILL_STAGE}/SKILL.md"
curl -fsSL "${RAW_URL}/skills/niangao/scripts/niangao.sh" -o "${SKILL_STAGE}/scripts/niangao.sh"
curl -fsSL "${RAW_URL}/skills/niangao/scripts/niangao.ps1" -o "${SKILL_STAGE}/scripts/niangao.ps1"
chmod +x "${SKILL_STAGE}/scripts/niangao.sh"

install_skill_to() {
  local dest="$1"
  mkdir -p "${dest}/scripts"
  cp "${SKILL_STAGE}/SKILL.md" "${dest}/SKILL.md"
  cp "${SKILL_STAGE}/scripts/niangao.sh" "${dest}/scripts/niangao.sh"
  cp "${SKILL_STAGE}/scripts/niangao.ps1" "${dest}/scripts/niangao.ps1"
  chmod +x "${dest}/scripts/niangao.sh"
}

install_skill_to "${HOME}/.agents/skills/niangao"
echo "==> Installed universal Skill to ~/.agents/skills/niangao"

DOUBAO_ROOT="${HOME}/Library/Application Support/Doubao"
if [[ -d "${DOUBAO_ROOT}" ]]; then
  for profile_dir in "${DOUBAO_ROOT}/Default" "${DOUBAO_ROOT}"/Profile\ *; do
    if [[ -d "${profile_dir}/.doubao/agent_mode/workspace" ]]; then
      install_skill_to "${profile_dir}/.doubao/agent_mode/workspace/.user_skills/niangao"
      echo "==> Installed Skill into Doubao Desktop (${profile_dir##*/})"
    fi
  done
fi

cat <<EOF

Niangao (年糕) installed!
  Binary : ${INSTALL_DIR}/niangao (symlinked to ${LOCAL_BIN}/niangao)
  Skill  : ~/.agents/skills/niangao

MCP Config (Claude Desktop / Cursor / Trae / Antigravity):
{
  "mcpServers": {
    "niangao": {
      "command": "${INSTALL_DIR}/niangao",
      "args": ["mcp"]
    }
  }
}
EOF
