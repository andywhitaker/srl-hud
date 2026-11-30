#!/bin/sh
set -e

# Create shared schema cache directory (sticky bit so any interactive user can cache safely).
mkdir -p /var/cache/srl-hud
chmod 1777 /var/cache/srl-hud

# Best-effort pre-warm of the YANG schema cache when SR Linux models are present.
if [ -d /opt/srlinux/models/srl_nokia/models ] && [ -x /usr/local/bin/srl-hud ]; then
    /usr/local/bin/srl-hud --build-cache-only --cache-path /var/cache/srl-hud/schema.gob >/dev/null 2>&1 || true
    if [ -f /var/cache/srl-hud/schema.gob ]; then
        chmod 0644 /var/cache/srl-hud/schema.gob || true
    fi
fi

exit 0
