#!/usr/bin/env bash
set -euo pipefail

# Build (and optionally install) unfairD as a native Arch/CachyOS pacman package.
# Usage:
#   ./packaging/arch/install.sh              # Build package, install via pacman, add $USER to group, enable service
#   ./packaging/arch/install.sh --pkg-only   # Build .pkg.tar.* into dist/arch/ without installing
#   ./packaging/arch/install.sh --no-enable  # Build & install package via pacman, skip usermod/systemctl enable

SCRIPT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd -- "${SCRIPT_DIR}/../.." && pwd)"
STAGE_DIR="${REPO_ROOT}/dist/arch"

PKG_ONLY=false
NO_ENABLE=false
for arg in "$@"; do
  case "$arg" in
    --pkg-only)  PKG_ONLY=true ;;
    --no-enable) NO_ENABLE=true ;;
    -h|--help)
      sed -n '4,8p' "$0"
      exit 0
      ;;
    *)
      echo "Unknown option: $arg" >&2
      exit 2
      ;;
  esac
done

if [ "${EUID}" -eq 0 ]; then
  echo "error: do not run install.sh as root (makepkg must run as a regular user; sudo is invoked only for installation)" >&2
  exit 1
fi

PKGVER="$(awk -F= '/^pkgver=/{print $2; exit}' "${SCRIPT_DIR}/PKGBUILD")"
if [ -z "${PKGVER}" ]; then
  echo "error: failed to read pkgver from ${SCRIPT_DIR}/PKGBUILD" >&2
  exit 1
fi

TARBALL="${STAGE_DIR}/unfaird-${PKGVER}.tar.gz"
rm -rf "${STAGE_DIR}"
mkdir -p "${STAGE_DIR}"

echo "==> Staging source tarball unfaird-${PKGVER}.tar.gz"
tar -C "${REPO_ROOT}" \
  --exclude='./.git' \
  --exclude='./bin' \
  --exclude='./dist' \
  --transform="s,^\.,unfaird-${PKGVER}," \
  -czf "${TARBALL}" .

cp "${SCRIPT_DIR}/PKGBUILD" "${SCRIPT_DIR}/unfaird.install" "${STAGE_DIR}/"

echo "==> Building Arch package via makepkg"
(
  cd "${STAGE_DIR}"
  makepkg -sf --noconfirm
)

mapfile -t BUILT_PKGS < <(
  cd "${STAGE_DIR}"
  for p in $(makepkg --packagelist); do
    if [ -f "${p}" ]; then
      printf '%s\n' "${p}"
    fi
  done
)
if [ "${#BUILT_PKGS[@]}" -eq 0 ]; then
  echo "error: makepkg did not produce any package files in ${STAGE_DIR}" >&2
  exit 1
fi

if [ "${PKG_ONLY}" = true ]; then
  echo "==> Built package(s):"
  ls -lh "${BUILT_PKGS[@]}"
  exit 0
fi

WAS_ACTIVE=false
if systemctl is-active --quiet unfaird.service 2>/dev/null; then
  WAS_ACTIVE=true
fi

echo "==> Installing Arch package via pacman"
sudo pacman -U "${BUILT_PKGS[@]}"

if [ "${NO_ENABLE}" = true ]; then
  exit 0
fi

if ! id -nG "${USER}" | tr ' ' '\n' | grep -qx 'unfaird'; then
  echo "==> Adding ${USER} to group 'unfaird' (takes effect in new login sessions)"
  sudo usermod -aG unfaird "${USER}"
fi

if [ "${WAS_ACTIVE}" = true ] && systemctl is-active --quiet unfaird.service 2>/dev/null; then
  echo "==> unfaird.service already reloaded and restarted by package upgrade"
else
  echo "==> Enabling and starting unfaird.service (also syncs /etc/ananicy.d/ overrides if present)"
  sudo systemctl daemon-reload
  if systemctl is-active --quiet unfaird.service 2>/dev/null; then
    sudo systemctl restart unfaird.service
  else
    sudo systemctl enable --now unfaird.service
  fi
fi

echo "==> Waiting for /run/unfaird/control.sock..."
for _ in $(seq 1 30); do
  if [ -S /run/unfaird/control.sock ] && systemctl is-active --quiet unfaird.service; then
    break
  fi
  sleep 0.1
done

echo "==> Live unfairD status:"
if [ -r /run/unfaird/control.sock ] && [ -w /run/unfaird/control.sock ]; then
  unfaird status || { sleep 0.3; unfaird status; }
else
  sudo unfaird status || { sleep 0.3; sudo unfaird status; }
fi
