#!/usr/bin/env bash
# Convert release tags or Helm versions to the PEP 440 spelling used in filenames.
set -euo pipefail

version="${1:?expected a release tag or chart version}"
printf '%s\n' "${version#v}" | sed -E \
  's/-rc\.?([0-9]+)$/rc\1/; s/-alpha\.?([0-9]+)$/a\1/; s/-beta\.?([0-9]+)$/b\1/'
