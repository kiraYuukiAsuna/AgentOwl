#!/usr/bin/env bash
# mediakit-cli's npm postinstall downloads its binary from GitHub Releases, which the
# build host may not reach. Run this where github.com is accessible: it verifies the
# release checksum and places the linux binary in deploy/vendor/mediakit-cli/, which
# deploy/backend.Dockerfile installs when present. Commit nothing from deploy/vendor/.
set -euo pipefail
repo=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd -P)
version=$(sed -nE 's/^# @volcengine\/mediakit-cli\|([0-9.]+)\|.*/\1/p' "$repo/deploy/clis.txt" | head -1)
[[ -n ${version:-} ]] || { echo 'Set the mediakit-cli version in deploy/clis.txt first.' >&2; exit 1; }
arch=${1:-amd64}
asset="mediakit-cli_${version}_linux_${arch}.tar.gz"
base="https://github.com/volcengine/mediakit-cli/releases/download/v${version}"
out="$repo/deploy/vendor/mediakit-cli"
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
curl -fsSL --proto '=https' --proto-redir '=https' "$base/checksums.txt" -o "$work/checksums.txt"
curl -fsSL --proto '=https' --proto-redir '=https' "$base/$asset" -o "$work/$asset"
(cd "$work" && grep -F " $asset" checksums.txt | sha256sum -c -)
mkdir -p "$out"
tar -xzf "$work/$asset" -C "$out" --strip-components=0
binary=$(find "$out" -type f -name mediakit-cli | head -1)
[[ -n ${binary:-} ]] || { echo 'mediakit-cli binary not found in release archive.' >&2; exit 1; }
mv -f "$binary" "$out/mediakit-cli"
chmod 0755 "$out/mediakit-cli"
find "$out" -type f ! -name mediakit-cli -delete
echo "mediakit-cli ${version} (${arch}) ready at deploy/vendor/mediakit-cli/mediakit-cli"
