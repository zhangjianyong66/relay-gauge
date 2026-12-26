# Guard against accidentally reinstalling a pre-cutover build. Do not execute
# old programs to probe them. The marker is not a substitute for provenance.
estimate_only() {
  [[ -f $1 && -x $1 && ! -L $1 ]] && LC_ALL=C grep -aFq 'relaygauge:estimate-only:v1' -- "$1"
}

safe_release() {
  [[ $2 =~ ^[0-9a-f]{64}$ ]] && estimate_only "$1" && [[ $(hash_file "$1") == "$2" ]]
}

# Bootstrap with a separately rehearsed, pre-positioned build, never the
# currently installed file if it still runs the billing worker.
load_safe_previous() {
  if [[ -n ${RELAYGAUGE_SAFE_ROLLBACK_SHA256:-} ]]; then
    previous=$RELAYGAUGE_SAFE_ROLLBACK_SHA256
  else
    [[ -f $previous_file && ! -L $previous_file ]] || fail "缺少已演练的仅估算回滚版本。"
    previous=$(<"$previous_file")
  fi
  [[ $previous =~ ^[0-9a-f]{64}$ ]] || fail "回滚版本记录格式无效。"
  rollback_binary=$(release_path "$previous")
  safe_release "$rollback_binary" "$previous" || fail "回滚文件缺失、校验失败或不支持仅估算。"
}
