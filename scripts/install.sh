#!/bin/sh
set -eu

REPO="Binary-Adventure/agent-net"
VERSION="${VERSION:-}"
INSTALL_DIR="${INSTALL_DIR:-$HOME/.local/bin}"
BASE_URL="${AGENTNET_BASE_URL:-}"

for arg in "$@"; do
    case "$arg" in
        --version=*) VERSION="${arg#*=}" ;;
        --dir=*) INSTALL_DIR="${arg#*=}" ;;
        *)
            echo "usage: install.sh [--version=vX.Y.Z] [--dir=DIR]" >&2
            exit 2
            ;;
    esac
done

case "$(uname -s)" in
    Linux) os=linux ;;
    Darwin) os=darwin ;;
    *) echo "unsupported OS: $(uname -s) (release has linux and darwin)" >&2; exit 1 ;;
esac

case "$(uname -m)" in
    x86_64|amd64) arch=amd64 ;;
    aarch64|arm64) arch=arm64 ;;
    *) echo "unsupported architecture: $(uname -m) (release has amd64 and arm64)" >&2; exit 1 ;;
esac

asset="agentnet-$os-$arch.tar.gz"
if [ -z "$BASE_URL" ]; then
    if [ -n "$VERSION" ]; then
        BASE_URL="https://github.com/$REPO/releases/download/$VERSION"
    else
        BASE_URL="https://github.com/$REPO/releases/latest/download"
    fi
fi

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

echo "downloading $BASE_URL/$asset"
curl -fsSL "$BASE_URL/$asset" -o "$tmp/$asset"
curl -fsSL "$BASE_URL/SHA256SUMS" -o "$tmp/SHA256SUMS"
line="$(grep "  $asset\$" "$tmp/SHA256SUMS" || true)"
if [ -z "$line" ]; then
    echo "SHA256SUMS has no entry for $asset" >&2
    exit 1
fi
printf '%s\n' "$line" > "$tmp/asset.SHA256SUMS"
if command -v sha256sum >/dev/null 2>&1; then
    (cd "$tmp" && sha256sum -c asset.SHA256SUMS)
else
    (cd "$tmp" && shasum -a 256 -c asset.SHA256SUMS)
fi
tar -C "$tmp" -xzf "$tmp/$asset"
mkdir -p "$INSTALL_DIR"
install -m 0755 "$tmp/agentnet" "$INSTALL_DIR/agentnet"
[ -f "$tmp/LICENSE" ] && install -m 0644 "$tmp/LICENSE" "$INSTALL_DIR/LICENSE.agentnet"
[ -f "$tmp/GO-LICENSE" ] && install -m 0644 "$tmp/GO-LICENSE" "$INSTALL_DIR/GO-LICENSE"
echo "installed $("$INSTALL_DIR/agentnet" version) to $INSTALL_DIR"
echo "next: agentnet join <invite> (creates a network config)"
case ":$PATH:" in
    *":$INSTALL_DIR:"*) ;;
    *) echo "add $INSTALL_DIR to PATH to run agentnet from anywhere" ;;
esac
