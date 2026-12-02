#!/bin/sh
set -eu

# unfairD one-line installer (POSIX sh)
#
# Quick install (Arch/CachyOS builds a native pacman package; other distros install via systemd):
#   curl -fsSL https://raw.githubusercontent.com/totallynotzahar/unfairD/main/install.sh | sh
#
# Options (pass via `| sh -s -- <opts>` or `./install.sh <opts>`):
#   --ref <branch|tag>        Git branch, tag, or commit to fetch when run remotely (default: main)
#   --method <auto|arch|systemd>
#                             Install method (default: auto; uses pacman/makepkg on Arch-based distros)
#   --pkg-only                Arch only: build .pkg.tar.* without installing
#   --no-enable               Install files/package without modifying groups or starting unfaird.service
#   -h, --help                Show this help

UNFAIRD_REPO="${UNFAIRD_REPO:-totallynotzahar/unfairD}"
UNFAIRD_REF="${UNFAIRD_REF:-main}"
METHOD="auto"
PKG_ONLY=0
NO_ENABLE=0

usage() {
  cat <<'EOF'
Usage: install.sh [options]

Options:
  --ref <branch|tag>           Git branch, tag, or commit to fetch (default: main)
  --method <auto|arch|systemd> Install method (default: auto)
  --pkg-only                   Arch only: build .pkg.tar.* without installing
  --no-enable                  Install without adding user to group or enabling service
  -h, --help                   Show this help

Environment variables:
  UNFAIRD_REPO                 GitHub owner/repo (default: totallynotzahar/unfairD)
  UNFAIRD_REF                  Git ref to download (default: main)
  GITHUB_TOKEN                 Optional Bearer token for private repository access
EOF
}

while [ "$#" -gt 0 ]; do
  case "$1" in
    --ref)
      if [ "$#" -lt 2 ]; then
        echo "error: --ref requires an argument" >&2
        exit 2
      fi
      UNFAIRD_REF="$2"
      shift 2
      ;;
    --method)
      if [ "$#" -lt 2 ]; then
        echo "error: --method requires an argument (auto, arch, or systemd)" >&2
        exit 2
      fi
      METHOD="$2"
      shift 2
      ;;
    --pkg-only)
      PKG_ONLY=1
      shift
      ;;
    --no-enable)
      NO_ENABLE=1
      shift
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      echo "error: unknown option: $1" >&2
      usage >&2
      exit 2
      ;;
  esac
done

case "${METHOD}" in
  auto|arch|systemd) ;;
  *)
    echo "error: invalid --method '${METHOD}' (expected: auto, arch, or systemd)" >&2
    exit 2
    ;;
esac

if [ "$(id -u)" -eq 0 ]; then
  echo "error: do not run install.sh as root (build runs unprivileged; sudo is used only for install steps)" >&2
  exit 1
fi

run_tty() {
  if [ ! -t 0 ] && [ -r /dev/tty ]; then
    "$@" </dev/tty
  else
    "$@"
  fi
}

ORIG_PWD="$(pwd)"
TMP_DIR=""
IS_LOCAL=0
SRC_DIR=""

cleanup() {
  if [ -n "${TMP_DIR}" ] && [ -d "${TMP_DIR}" ]; then
    rm -rf "${TMP_DIR}"
  fi
}
trap cleanup EXIT INT TERM

# Use local checkout if executed directly as a file inside the repository.
if [ -f "$0" ]; then
  CANDIDATE_DIR="$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)"
  if [ -f "${CANDIDATE_DIR}/go.mod" ] && [ -f "${CANDIDATE_DIR}/packaging/arch/PKGBUILD" ]; then
    SRC_DIR="${CANDIDATE_DIR}"
    IS_LOCAL=1
  fi
fi

if [ "${IS_LOCAL}" -eq 0 ]; then
  TMP_DIR="$(mktemp -d)"
  TARBALL="${TMP_DIR}/unfaird.tar.gz"
  TARBALL_URL="https://github.com/${UNFAIRD_REPO}/archive/${UNFAIRD_REF}.tar.gz"

  echo "==> Downloading unfairD (${UNFAIRD_REPO}@${UNFAIRD_REF})"
  DOWNLOADED=0

  if command -v curl >/dev/null 2>&1; then
    if [ -n "${GITHUB_TOKEN:-}" ]; then
      if curl -fsSL -H "Authorization: Bearer ${GITHUB_TOKEN}" "${TARBALL_URL}" -o "${TARBALL}"; then
        DOWNLOADED=1
      fi
    else
      if curl -fsSL "${TARBALL_URL}" -o "${TARBALL}"; then
        DOWNLOADED=1
      fi
    fi
  elif command -v wget >/dev/null 2>&1; then
    if [ -n "${GITHUB_TOKEN:-}" ]; then
      if wget -q --header="Authorization: Bearer ${GITHUB_TOKEN}" -O "${TARBALL}" "${TARBALL_URL}"; then
        DOWNLOADED=1
      fi
    else
      if wget -q -O "${TARBALL}" "${TARBALL_URL}"; then
        DOWNLOADED=1
      fi
    fi
  fi

  if [ "${DOWNLOADED}" -eq 1 ]; then
    tar -xzf "${TARBALL}" -C "${TMP_DIR}"
    for entry in "${TMP_DIR}"/*; do
      if [ -d "${entry}" ] && [ -f "${entry}/go.mod" ]; then
        SRC_DIR="${entry}"
        break
      fi
    done
  elif command -v git >/dev/null 2>&1; then
    echo "==> Tarball download failed; trying git clone"
    if git clone --depth 1 --branch "${UNFAIRD_REF}" "https://github.com/${UNFAIRD_REPO}.git" "${TMP_DIR}/src"; then
      SRC_DIR="${TMP_DIR}/src"
    fi
  fi

  if [ -z "${SRC_DIR}" ] || [ ! -f "${SRC_DIR}/go.mod" ]; then
    echo "error: failed to fetch ${UNFAIRD_REPO}@${UNFAIRD_REF}." >&2
    echo "       If the repository is private, clone it first and run ./install.sh, or export GITHUB_TOKEN." >&2
    exit 1
  fi
fi

if [ "${METHOD}" = "auto" ]; then
  if command -v pacman >/dev/null 2>&1 && command -v makepkg >/dev/null 2>&1; then
    METHOD="arch"
  else
    METHOD="systemd"
  fi
fi

if [ "${METHOD}" = "arch" ]; then
  if ! command -v bash >/dev/null 2>&1; then
    echo "error: bash is required for Arch package installation" >&2
    exit 1
  fi

  set -- "${SRC_DIR}/packaging/arch/install.sh"
  if [ "${PKG_ONLY}" -eq 1 ]; then
    set -- "$@" --pkg-only
  fi
  if [ "${NO_ENABLE}" -eq 1 ]; then
    set -- "$@" --no-enable
  fi

  run_tty bash "$@"

  if [ "${PKG_ONLY}" -eq 1 ] && [ "${IS_LOCAL}" -eq 0 ]; then
    mkdir -p "${ORIG_PWD}/dist/arch"
    cp "${SRC_DIR}/dist/arch/"*.pkg.tar.* "${ORIG_PWD}/dist/arch/"
    echo "==> Copied package(s) to ${ORIG_PWD}/dist/arch/"
  fi
  exit 0
fi

# Generic systemd installation (non-Arch distros)
if [ "${PKG_ONLY}" -eq 1 ]; then
  echo "error: --pkg-only is only supported with --method arch" >&2
  exit 2
fi

if ! command -v go >/dev/null 2>&1; then
  echo "error: Go toolchain ('go') is required to build unfaird" >&2
  exit 1
fi
if ! command -v systemctl >/dev/null 2>&1; then
  echo "error: systemd ('systemctl') is required for systemd installation" >&2
  exit 1
fi

echo "==> Building static unfaird binary (CGO_ENABLED=0)"
(
  cd "${SRC_DIR}"
  CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o ./bin/unfaird ./cmd/unfaird
)

echo "==> Installing binary and systemd unit files"
run_tty sudo install -Dm755 "${SRC_DIR}/bin/unfaird" /usr/bin/unfaird
run_tty sudo install -Dm644 "${SRC_DIR}/packaging/systemd/unfaird.sysusers" /usr/lib/sysusers.d/unfaird.conf
run_tty sudo install -Dm644 "${SRC_DIR}/packaging/systemd/unfaird.tmpfiles" /usr/lib/tmpfiles.d/unfaird.conf
run_tty sudo install -Dm644 "${SRC_DIR}/packaging/systemd/unfaird.service" /etc/systemd/system/unfaird.service

echo "==> Provisioning system user/group 'unfaird' and /run/unfaird"
run_tty sudo systemd-sysusers
run_tty sudo systemd-tmpfiles --create

echo "==> Installing default HJSON configuration (preserving existing files)"
run_tty sudo install -d -m755 /etc/unfaird /etc/unfaird/profiles.d
if [ ! -f /etc/unfaird/config.hjson ]; then
  run_tty sudo install -Dm644 "${SRC_DIR}/configs/config.hjson" /etc/unfaird/config.hjson
else
  echo "    keeping existing /etc/unfaird/config.hjson"
fi
for prof in "${SRC_DIR}/configs/profiles.d/"*.hjson; do
  base="$(basename -- "${prof}")"
  if [ ! -f "/etc/unfaird/profiles.d/${base}" ]; then
    run_tty sudo install -Dm644 "${prof}" "/etc/unfaird/profiles.d/${base}"
  else
    echo "    keeping existing /etc/unfaird/profiles.d/${base}"
  fi
done

if [ "${NO_ENABLE}" -eq 1 ]; then
  echo "==> Installation complete (--no-enable set)."
  exit 0
fi

TARGET_USER="${USER:-$(id -un)}"
if ! id -nG "${TARGET_USER}" | tr ' ' '\n' | grep -qx 'unfaird'; then
  echo "==> Adding ${TARGET_USER} to group 'unfaird' (takes effect in new login sessions)"
  run_tty sudo usermod -aG unfaird "${TARGET_USER}"
fi

echo "==> Enabling and starting unfaird.service (also syncs /etc/ananicy.d/ overrides if present)"
run_tty sudo systemctl daemon-reload
if systemctl is-active --quiet unfaird.service 2>/dev/null; then
  run_tty sudo systemctl restart unfaird.service
else
  run_tty sudo systemctl enable --now unfaird.service
fi

echo "==> Waiting for /run/unfaird/control.sock..."
i=0
while [ "${i}" -lt 30 ]; do
  if [ -S /run/unfaird/control.sock ] && systemctl is-active --quiet unfaird.service; then
    break
  fi
  i=$((i + 1))
  sleep 0.1
done

echo "==> Live unfairD status:"
run_tty sudo unfaird status || { sleep 0.3; run_tty sudo unfaird status; }
