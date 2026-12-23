#!/usr/bin/env bash
# Load private deployment settings without storing them in the repository.

MODELCHECK_DEPLOY_CONFIG=${MODELCHECK_DEPLOY_CONFIG:-${XDG_CONFIG_HOME:-${HOME:-}/.config}/modelcheck/deploy.env}
load_deploy_config() {
  # Scope allexport to this function, including when sourced in an interactive shell.
  local -
  set -a
  # shellcheck disable=SC1090
  source "$MODELCHECK_DEPLOY_CONFIG"
}
if [[ -f $MODELCHECK_DEPLOY_CONFIG ]]; then
  load_deploy_config
fi

require_deploy_vars() {
  local name
  for name in "$@"; do
    [[ -n ${!name:-} ]] || {
      echo "缺少部署配置 $name。请复制 deploy/config.example.env 到私有配置文件后填写，或直接导出该环境变量。" >&2
      return 1
    }
  done
}

prepare_remote_work_root() {
  MODELCHECK_REMOTE_WORK_ROOT=${MODELCHECK_REMOTE_WORK_ROOT%/}
  # This path is interpolated into an SSH command before the settings file arrives.
  [[ $MODELCHECK_REMOTE_WORK_ROOT =~ ^(/[a-zA-Z0-9._+-]+)+$ &&
     /${MODELCHECK_REMOTE_WORK_ROOT#/}/ != */../* && /${MODELCHECK_REMOTE_WORK_ROOT#/}/ != */./* ]] || {
    echo "MODELCHECK_REMOTE_WORK_ROOT 必须是无空格、无相对路径段的绝对目录。" >&2
    return 1
  }
}

render_deploy_template() {
  # Substitute template tokens literally, preserving nginx variables and path characters.
  awk '
    {
      line = $0
      while (match(line, /__MODELCHECK_[A-Z0-9_]+__/)) {
        name = substr(line, RSTART + 2, RLENGTH - 4)
        if (ENVIRON[name] == "") {
          print "缺少部署配置 " name > "/dev/stderr"
          exit 1
        }
        printf "%s%s", substr(line, 1, RSTART - 1), ENVIRON[name]
        line = substr(line, RSTART + RLENGTH)
      }
      print line
    }
  ' "$1" >"$2"
}
