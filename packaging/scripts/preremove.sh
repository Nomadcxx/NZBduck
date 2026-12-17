#!/bin/sh
set -eu

# Preserve /var/lib/nzbduck state database and user media roots on removal.
if [ "${1:-}" = "remove" ] || [ "${1:-0}" = "0" ]; then
    if command -v systemctl >/dev/null 2>&1 && [ -d /run/systemd/system ]; then
        systemctl stop nzbduck.service || true
        systemctl disable nzbduck.service || true
    fi
fi
