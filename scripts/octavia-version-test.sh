#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")"

while read -r input expected; do
  actual="$(bash octavia-version.sh "$input")"
  if [[ "$actual" != "$expected" ]]; then
    echo "$input: expected $expected, got $actual" >&2
    exit 1
  fi
done <<'CASES'
v1.0.0-rc.1 1.0.0rc1
v1.0.0-rc1 1.0.0rc1
1.0.0-rc.12 1.0.0rc12
v0.27.0-rc1 0.27.0rc1
v1.0.0-alpha.1 1.0.0a1
v1.0.0-alpha1 1.0.0a1
v1.0.0-beta.2 1.0.0b2
v1.0.0-beta2 1.0.0b2
v1.0.0 1.0.0
1.0.0 1.0.0
CASES

# Exercise the standalone verifier's default conversion without a CI override.
assets="$(mktemp -d)"
trap 'rm -rf "$assets"' EXIT
if errors="$(bash release-verify.sh --tag v1.0.0-rc.1 --dir "$assets" 2>&1)"; then
  echo "verification accepted an empty release" >&2
  exit 1
fi
for file in arca-lb-1.0.0-rc.1.tgz octavia_arca_driver-1.0.0rc1{.tar.gz,-py3-none-any.whl}; do
  grep -Fx "  - $file" <<< "$errors"
done
