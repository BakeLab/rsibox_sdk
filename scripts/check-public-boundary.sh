#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

# Collect tracked files (or all non-ignored files before initial commit), excluding this script.
if git rev-parse --is-inside-work-tree >/dev/null 2>&1 && [ -n "$(git ls-files)" ]; then
  FILES=()
  while IFS= read -r f; do
    FILES+=("$f")
  done < <(git ls-files -- . ':!scripts/check-public-boundary.sh' ':!.gitleaks.toml')
else
  FILES=()
  while IFS= read -r f; do
    f="${f#./}"
    case "$f" in
      scripts/check-public-boundary.sh|.gitleaks.toml|.git/*|typescript/node_modules/*|typescript/dist/*|python/.pytest_cache/*|python/.ruff_cache/*)
        continue
        ;;
    esac
    FILES+=("$f")
  done < <(find . -type f -not -path './.git/*' -not -path './typescript/node_modules/*' -not -path './typescript/dist/*' -not -path '*/__pycache__/*' | sort)
fi

if [ "${#FILES[@]}" -eq 0 ]; then
  echo "check-public-boundary: no files to scan"
  exit 0
fi

FAIL=0

check_pattern() {
  local label="$1"
  local pattern="$2"
  local matches
  matches="$(grep -nHE "$pattern" "${FILES[@]}" 2>/dev/null || true)"
  if [ -n "$matches" ]; then
    echo "FAIL [$label]:" >&2
    echo "$matches" >&2
    FAIL=1
  fi
}

# 1. Private keys and well-known cloud/VCS token prefixes
check_pattern "private-key" 'BEGIN ([A-Z0-9 ]+ )?PRIVATE KEY'
check_pattern "github-token" '\b(ghp_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,})\b'
check_pattern "aws-access-key" '\bAKIA[0-9A-Z]{16}\b'

# 2. RFC1918 private IPv4 literals and .internal/.local domains
check_pattern "rfc1918-ipv4" '(^|[^0-9.])(10\.[0-9]{1,3}\.[0-9]{1,3}\.[0-9]{1,3}|172\.(1[6-9]|2[0-9]|3[0-1])\.[0-9]{1,3}\.[0-9]{1,3}|192\.168\.[0-9]{1,3}\.[0-9]{1,3})([^0-9.]|$)'
check_pattern "internal-domain" '\b[a-z0-9-]+\.(internal|local)\b'

# 3. Internal repository/domain identifiers and RFC 6598 CGNAT IPv4 literals
check_pattern "internal-repo-name" 'inf_rsibox_sdk'
check_pattern "internal-bb-domain" '\.int\.bb\.pub'
check_pattern "cgnat-ipv4" '(^|[^0-9.])100\.(6[4-9]|[7-9][0-9]|1[0-1][0-9]|12[0-7])\.[0-9]{1,3}\.[0-9]{1,3}([^0-9.]|$)'

if [ "$FAIL" -ne 0 ]; then
  echo "check-public-boundary: FAILED" >&2
  exit 1
fi

echo "check-public-boundary: OK (${#FILES[@]} files scanned)"
