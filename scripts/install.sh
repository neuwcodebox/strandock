#!/usr/bin/env sh
# Published release installers pin the release version, public key and binary digests.
set -eu
if [ "${1:-}" = '--help' ] || [ "${1:-}" = '-h' ]; then
 echo 'Usage: install.sh [--server URL] [--name NAME] [--description DESCRIPTION] [--workspace-root PATH] [worker registration options]'
 echo 'Without options, prompts for server, name, description, workspace root and registration code.'
 exit 0
fi
# The bootstrap chooses the trust key and installs the service; do not override either.
for arg in "$@"; do
 case "$arg" in --|-release-key|--release-key|-release-key=*|--release-key=*|-service|--service|-service=*|--service=*)
  echo "Installer-managed argument is not supported: $arg" >&2; exit 2;; esac
done
version='@RELEASE_VERSION@'
key='@RELEASE_PUBLIC_KEY@'
case "$version" in v[0-9]*.[0-9]*.[0-9]*) ;; *) echo 'Use the installer attached to a Strandock release.' >&2; exit 2 ;; esac
case "$(uname -s)/$(uname -m)" in
 Linux/x86_64) binary='strandock-linux-amd64'; digest='@LINUX_AMD64_SHA256@' ;;
 Linux/aarch64|Linux/arm64) binary='strandock-linux-arm64'; digest='@LINUX_ARM64_SHA256@' ;;
 *) echo 'Unsupported platform. Linux amd64 and arm64 are supported.' >&2; exit 2 ;;
esac
for command in curl sha256sum install; do
 command -v "$command" >/dev/null || { echo "Required command not found: $command" >&2; exit 2; }
done
base="https://github.com/neuwcodebox/strandock/releases/download/$version"
dest="$HOME/.local/bin/strandock"
# A registered Worker is updated by its supervisor, not by running the installer again.
if [ -e "$dest" ] || [ -L "$dest" ]; then
 echo "Strandock is already installed at $dest. Use its worker commands to finish registration or inspect the existing installation." >&2
 exit 1
fi
mkdir -p "$(dirname "$dest")"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
trap 'exit 1' HUP INT TERM
curl --fail --silent --show-error --location --proto '=https' --proto-redir '=https' "$base/$binary" -o "$tmp/$binary"
printf '%s  %s\n' "$digest" "$tmp/$binary" | sha256sum -c -
# Refuse a concurrent installation rather than replacing a running executable.
(umask 077; set -C; : > "$dest") 2>/dev/null || { echo "Installation destination already exists: $dest" >&2; exit 1; }
if ! install -m 0755 "$tmp/$binary" "$dest"; then rm -f "$dest"; exit 1; fi
"$dest" worker register "$@" --release-key "$key" --service
"$dest" worker doctor || echo 'Worker installed; diagnostics reported an error.' >&2
printf 'Installed %s\n' "$dest"
case ":$PATH:" in *":$HOME/.local/bin:"*) ;; *) echo 'Add ~/.local/bin to PATH to run strandock directly.' ;; esac
