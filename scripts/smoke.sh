#!/usr/bin/env bash
set -euo pipefail
umask 077

if (( $# < 2 )); then
    echo "Usage: bash scripts/smoke.sh CPA PLUGIN.so [--fork [--usd]] [--baseline OLD.so]" >&2
    exit 2
fi

# Never run a host with inherited credentials, proxy settings or external networking.
script="$(cd -- "$(dirname -- "$0")" && pwd -P)/smoke.py"
exec env -i PATH=/usr/sbin:/usr/bin:/sbin:/bin unshare -Urn sh -ec '
    ip link set lo up
    exec python3 -I -B -u "$@"
' smoke "$script" "$@"
