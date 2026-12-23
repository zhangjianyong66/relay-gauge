#!/usr/bin/env bash
set -euo pipefail
cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.."
unset MODELCHECK_ACCEPTANCE_SOCKET MODELCHECK_TEST_PARALLEL_DB
unset PELICAN_TEST_MYSQL_SOCKET PELICAN_TEST_MYSQL_USER PELICAN_TEST_MYSQL_PASSWORD
if [[ ${1:-} == disk ]]; then
  source "${XDG_CONFIG_HOME:-$HOME/.config}/modelcheck/mysql-test.env"
fi
exec python3 scripts/run_tests.py "$@"
