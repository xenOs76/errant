#!/usr/bin/env bash
# Snapshot release. Source archives use git archive, which needs a commit.
# Disable that pipe until HEAD exists.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$root"

args=(release --snapshot --clean --skip=sign)

cfg=""
if ! git rev-parse --verify HEAD >/dev/null 2>&1; then
  echo "no commits yet; snapshot without source archive (git archive needs HEAD)" >&2
  cfg="$(mktemp)"
  trap 'rm -f "$cfg"' EXIT
  awk '
    $0 == "source:" { src = 1 }
    src && $1 == "enabled:" {
      print "  enabled: false"
      src = 0
      next
    }
    { print }
  ' .goreleaser.yaml >"$cfg"
  args+=(--config "$cfg")
fi

if [[ -n "$cfg" ]]; then
  goreleaser "${args[@]}"
  exit $?
fi

exec goreleaser "${args[@]}"
