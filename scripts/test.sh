#!/usr/bin/env bash
set -euo pipefail
cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.."
unset PYTHONOPTIMIZE
if ! command -v python3 >/dev/null; then
  echo '测试入口需要 Python 3.9+，请核对 PATH 或激活项目虚拟环境。' >&2
  exit 1
fi
exec python3 -B scripts/run_tests.py "$@"
