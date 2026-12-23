#!/usr/bin/env bash
set -euo pipefail
cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.."
unset PYTHONOPTIMIZE
exec python3 scripts/run_tests.py "$@"
