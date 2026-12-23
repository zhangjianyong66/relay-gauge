# 计时只写 stderr。由调用方在 EXIT 清理和自动回滚时传入原始状态。
timing_start() {
  timing_scope=$1
  timing_started=$(date +%s%3N)
  phase_started=$timing_started
  phase_name=$2
  printf '[%s] 开始%s\n' "$timing_scope" "$phase_name" >&2 || true
}

timing_phase() {
  local now result=完成
  now=$(date +%s%3N)
  if [[ ${2:-0} != 0 ]]; then result=失败; fi
  printf '[%s] %s%s，耗时 %d ms\n' "$timing_scope" "$phase_name" "$result" "$((now-phase_started))" >&2 || true
  phase_started=$now
  phase_name=$1
  if [[ -n $phase_name ]]; then
    printf '[%s] 开始%s\n' "$timing_scope" "$phase_name" >&2 || true
  fi
}

timing_finish() {
  timing_phase "" "$1"
  printf '[%s] 总耗时 %d ms\n' "$timing_scope" "$((phase_started-timing_started))" >&2 || true
}
