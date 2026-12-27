#!/usr/bin/env bash
# Verify that a GitHub release contains every required artifact.
#
# Usage:
#   scripts/release-verify.sh --tag TAG --dir ASSET_DIR [--chart-version VERSION]
#                             [--octavia-version VERSION]
#                             [--manifest FILE] [--signature FILE] [--certificate FILE]
# The script exits nonzero if any required artifact is missing or the checksum
# manifest does not cover every required artifact.
set -euo pipefail

TAG=""
DIR=""
CHART_VERSION=""
OCTAVIA_VERSION=""
MANIFEST=""
SIGNATURE=""
CERTIFICATE=""
while [ $# -gt 0 ]; do
  case "$1" in
    --tag) TAG="${2:-}"; shift 2 ;;
    --dir) DIR="${2:-}"; shift 2 ;;
    --chart-version) CHART_VERSION="${2:-}"; shift 2 ;;
    --octavia-version) OCTAVIA_VERSION="${2:-}"; shift 2 ;;
    --manifest) MANIFEST="${2:-}"; shift 2 ;;
    --signature) SIGNATURE="${2:-}"; shift 2 ;;
    --certificate) CERTIFICATE="${2:-}"; shift 2 ;;
    -h|--help) sed -n '2,9p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
    *) echo "error: unknown argument $1" >&2; exit 1 ;;
  esac
done
[ -n "$TAG" ] || { echo "error: --tag is required" >&2; exit 1; }
[ -n "$DIR" ] || { echo "error: --dir is required" >&2; exit 1; }
[ -d "$DIR" ] || { echo "error: asset directory $DIR not found" >&2; exit 1; }
CHART_VERSION="${CHART_VERSION:-${TAG#v}}"
OCTAVIA_VERSION="${OCTAVIA_VERSION:-$(printf '%s' "$CHART_VERSION" | sed -E 's/-rc([0-9]+)$/rc\1/; s/-alpha([0-9]+)$/a\1/; s/-beta([0-9]+)$/b\1/')}"
VERSION="$TAG"

required=(
  "Dockerfile.operator"
  "Dockerfile.agent"
  "Dockerfile.controller"
  "arca-lb-operator-${VERSION}-linux-amd64-image.tar.gz"
  "arca-lb-operator-${VERSION}-linux-amd64-image.tar.gz.sha256"
  "arca-lb-operator-${VERSION}.cdx.json"
  "arca-lb-agent-${VERSION}-linux-amd64-image.tar.gz"
  "arca-lb-agent-${VERSION}-linux-amd64-image.tar.gz.sha256"
  "arca-lb-agent-${VERSION}.cdx.json"
  "arca-lb-controller-${VERSION}-linux-amd64-image.tar.gz"
  "arca-lb-controller-${VERSION}-linux-amd64-image.tar.gz.sha256"
  "arca-lb-controller-${VERSION}.cdx.json"
  "arcalb-${VERSION}-linux-amd64.tar.gz"
  "arcalb-${VERSION}-linux-amd64.tar.gz.sha256"
  "arcalb-controller-${VERSION}-linux-amd64.tar.gz"
  "arcalb-controller-${VERSION}-linux-amd64.tar.gz.sha256"
  "arcalb-agent-${VERSION}-linux-amd64.tar.gz"
  "arcalb-agent-${VERSION}-linux-amd64.tar.gz.sha256"
  "arca-lb-${CHART_VERSION}.tgz"
  "arca-lb-${CHART_VERSION}.tgz.sha256"
  "octavia_arca_driver-${OCTAVIA_VERSION}-py3-none-any.whl"
  "octavia_arca_driver-${OCTAVIA_VERSION}-py3-none-any.whl.sha256"
  "octavia_arca_driver-${OCTAVIA_VERSION}.tar.gz"
  "octavia_arca_driver-${OCTAVIA_VERSION}.tar.gz.sha256"
  "arcalb-${VERSION}-checksums.txt"
  "arcalb-${VERSION}-checksums.txt.sig"
  "arcalb-${VERSION}-checksums.txt.pem"
)
missing=()
for asset in "${required[@]}"; do
  if [ ! -s "$DIR/$asset" ]; then
    missing+=("$asset")
  fi
done
if [ "${#missing[@]}" -gt 0 ]; then
  echo "error: missing required release assets for $TAG:" >&2
  printf '  - %s\n' "${missing[@]}" >&2
  exit 1
fi
MANIFEST="${MANIFEST:-$DIR/arcalb-${VERSION}-checksums.txt}"
SIGNATURE="${SIGNATURE:-$DIR/arcalb-${VERSION}-checksums.txt.sig}"
CERTIFICATE="${CERTIFICATE:-$DIR/arcalb-${VERSION}-checksums.txt.pem}"
for asset in "${required[@]}"; do
  case "$asset" in
    arcalb-*-checksums.txt|*.sig|*.pem) continue ;;
  esac
  if ! grep -q "  $asset\$" "$MANIFEST"; then
    echo "error: checksum manifest does not include $asset" >&2
    exit 1
  fi
done
[ -s "$SIGNATURE" ] || { echo "error: signature $SIGNATURE is empty" >&2; exit 1; }
[ -s "$CERTIFICATE" ] || { echo "error: certificate $CERTIFICATE is empty" >&2; exit 1; }
echo "release $TAG asset verification passed (${#required[@]} required assets)"
