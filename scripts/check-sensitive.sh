#!/usr/bin/env bash
set -euo pipefail
export PATH="$PATH:$HOME/.local/bin"
exec python3 -I "$(dirname -- "$0")/check_sensitive.py" "$@"
