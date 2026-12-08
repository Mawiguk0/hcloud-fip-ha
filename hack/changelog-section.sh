#!/usr/bin/env bash
# Prints the section of CHANGELOG.md for one version, without its heading. Fails if there is none, so that a
# release cannot be cut without an entry.
#
# Usage: hack/changelog-section.sh 0.1.0-beta.1
set -euo pipefail

version="${1:?usage: $0 <version>}"
file="$(dirname "$0")/../CHANGELOG.md"

section="$(awk -v heading="## [$version]" '
  index($0, heading) == 1 { found = 1; next }
  found && /^## \[/ { exit }
  found && /^\[[^]]+\]: / { exit }
  found { print }
' "$file")"

if [[ -z "${section//[[:space:]]/}" ]]; then
  echo "CHANGELOG.md has no section for $version" >&2
  exit 1
fi

# Headings one level up: the release notes have no version heading above them.
sed -e 's/^### /## /' -e '1{/^$/d}' <<<"$section"
