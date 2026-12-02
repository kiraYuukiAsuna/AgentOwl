#!/usr/bin/env bash
set -euo pipefail
repo=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd -P)
version=1.36.1
kiota=${KIOTA_BINARY:-$repo/.cache/tools/kiota}
if [[ ! -x $kiota ]] && command -v kiota >/dev/null 2>&1; then
  kiota=$(command -v kiota)
fi
mode=${1:-generate}
[[ $mode == generate || $mode == --check ]] || { echo 'Usage: gen-client.sh [--check]' >&2; exit 2; }
[[ -x $kiota ]] || { echo "Install Kiota $version in .cache/tools or set KIOTA_BINARY." >&2; exit 1; }
export DOTNET_CLI_TELEMETRY_OPTOUT=1 DOTNET_CLI_HOME="$repo/.cache/dotnet" NUGET_PACKAGES="$repo/.cache/nuget" KIOTA_TUTORIAL_ENABLED=false
mkdir -p "$DOTNET_CLI_HOME" "$NUGET_PACKAGES"
actual=$("$kiota" --version | tr -d '\r' | cut -d'+' -f1)
[[ $actual == "$version" ]] || { echo "Kiota $version is required (installed: $actual)." >&2; exit 1; }
output="$repo/Frontend/lib/api/generated"
if [[ $mode == --check ]]; then
  output=$(mktemp -d "$repo/Frontend/lib/api/.kiota-check.XXXXXX")
  trap 'rm -rf -- "$output"' EXIT
fi
cd "$repo"
"$kiota" generate -l TypeScript -d backend/api/openapi.yaml \
  -c AgentOwlClient -n AgentOwl -o "$output" \
  --exclude-backward-compatible --clean-output
if [[ $mode == --check ]]; then
  diff -qr -x .kiota.log "$repo/Frontend/lib/api/generated" "$output"
  echo 'Kiota generated client has no drift.'
fi
