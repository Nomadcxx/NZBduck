#!/bin/sh
set -eu

if command -v systemd-sysusers >/dev/null 2>&1; then
    systemd-sysusers /usr/lib/sysusers.d/nzbduck.conf || true
elif ! id nzbduck >/dev/null 2>&1; then
    useradd --system --home-dir /var/lib/nzbduck --shell /usr/sbin/nologin --user-group nzbduck || true
fi

if command -v systemd-tmpfiles >/dev/null 2>&1; then
    systemd-tmpfiles --create /usr/lib/tmpfiles.d/nzbduck.conf || true
else
    mkdir -p /var/lib/nzbduck
    chown nzbduck:nzbduck /var/lib/nzbduck
    chmod 0700 /var/lib/nzbduck
fi

if command -v systemctl >/dev/null 2>&1 && [ -d /run/systemd/system ]; then
    systemctl daemon-reload || true
fi
