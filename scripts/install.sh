#!/usr/bin/env sh
# Verify an independently trusted release checksum before executing the downloaded binary.
set -eu
if [ "$#" -lt 2 ]; then echo "Usage: install.sh RELEASE_URL EXPECTED_SHA256 [worker register flags...]" >&2; exit 2; fi
url=$1; digest=$2; shift 2
case "$url" in https://*) ;; *) echo "HTTPS required" >&2; exit 2 ;; esac
dest="${HOME}/.local/bin/strandock"
mkdir -p "$(dirname "$dest")"
tmp="$(mktemp)"
trap 'rm -f "$tmp"' EXIT HUP INT TERM
curl --fail --silent --show-error --location --proto '=https' "$url" -o "$tmp"
printf '%s  %s\n' "$digest" "$tmp" | sha256sum -c -
install -m 0755 "$tmp" "$dest"
"$dest" worker register --service "$@"
echo "Installed $dest; add ~/.local/bin to PATH if necessary."
