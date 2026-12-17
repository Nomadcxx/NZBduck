#!/bin/bash
set -euo pipefail

if (( EUID != 0 )); then
    echo 'Run as root: curl -fsSL https://raw.githubusercontent.com/Nomadcxx/NZBduck/main/install.sh | sudo bash' >&2
    exit 1
fi
if ! command -v go >/dev/null || ! [[ $(go env GOVERSION) =~ ^go([0-9]+)\.([0-9]+)(\.|$) ]] ||
    (( BASH_REMATCH[1] < 1 || (BASH_REMATCH[1] == 1 && BASH_REMATCH[2] < 26) )); then
    echo 'Install Go 1.26 or newer from https://go.dev/dl/' >&2
    exit 1
fi
command -v git >/dev/null || { echo 'Install git first.' >&2; exit 1; }

INSTALL_DIR=$(mktemp -d)
trap 'rm -rf -- "$INSTALL_DIR"' EXIT
git clone --depth 1 https://github.com/Nomadcxx/NZBduck.git "$INSTALL_DIR"
cd "$INSTALL_DIR"
go build -p 2 -o installer ./cmd/installer
./installer "$@" </dev/tty
