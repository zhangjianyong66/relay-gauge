#!/usr/bin/env bash
# 仅使用临时目录和模拟命令。用 sleep 进程验证真实的 /proc/PID/exe 检查。
set -euo pipefail
cd "$(dirname "$0")/.."
export fixture
fixture=$(mktemp -d)
cleanup() {
  if [[ -s $fixture/pid ]]; then kill "$(cat "$fixture/pid")" 2>/dev/null || true; fi
  rm -rf "$fixture"
}
trap cleanup EXIT
export PATH="$fixture:$PATH"
export RELAYGAUGE_DEPLOY_CONFIG="$fixture/deploy.env"
cat >"$RELAYGAUGE_DEPLOY_CONFIG" <<'CONFIG'
RELAYGAUGE_LOCAL_TUNNEL_SERVICE=fixture-db-tunnel.service
RELAYGAUGE_LOCAL_PORT=29100
CONFIG
touch "$fixture"/{mysql.json,master-key}
cat >"$fixture/systemctl" <<'MOCK'
#!/usr/bin/env bash
set -eu
cd "$fixture"
case "$*" in
  *ExecStart*)
    if [[ -e $fixture/missing-secure-cookie ]]; then
      echo "path=$fixture/relaygauge ; argv[]=relaygauge -config-dir $fixture ;"
    else
      echo "path=$fixture/relaygauge ; argv[]=relaygauge -config-dir $fixture -secure-cookie ;"
    fi ;;
  *ActiveState*) cat state ;;
  *MainPID*) if [[ -s pid ]]; then cat pid; else echo 0; fi ;;
  *is-active*fixture-db-tunnel.service*) exit 0 ;;
  *is-active*) [[ $(cat state) == active ]] ;;
  *' stop '*)
    if [[ -s pid ]]; then kill "$(cat pid)"; rm pid; fi
    echo inactive >state ;;
  *' start '*)
    if [[ -f reject ]] && cmp -s relaygauge candidate; then exit 1; fi
    ./relaygauge 60 9>&- </dev/null >/dev/null 2>&1 &
    echo $! >pid
    echo active >state ;;
  *) exit 2 ;;
esac
MOCK
cat >"$fixture/go" <<'MOCK'
#!/usr/bin/env bash
while [[ $1 != -o ]]; do shift; done
cat >"$2" <<'CHECK'
#!/usr/bin/env bash
[[ $3 == -check-db ]] || exit 1
exec cp "$fixture/candidate" "$0"
CHECK
chmod +x "$2"
MOCK
printf '#!/bin/bash\necho 200\n' >"$fixture/curl"
printf '#!/bin/bash\ncat "$fixture/port"\n' >"$fixture/ss"
printf '#!/bin/bash\nexit 1\n' >"$fixture/pgrep"
chmod +x "$fixture"/{systemctl,go,curl,ss,pgrep}
cp /bin/sleep "$fixture/candidate"
target="$fixture/relaygauge"
cp /bin/true "$target"
releases="$fixture/.relaygauge-releases"
previous="$releases/previous-good"
touch "$fixture/port"
run() {
  local status=0
  ./deploy/deploy-local.sh "$2" >"$fixture/log" 2>&1 || status=$?
  if [[ $status != "$1" ]]; then cat "$fixture/log"; exit 1; fi
}
echo inactive >"$fixture/state"
touch "$fixture/missing-secure-cookie"
run 1 --check
grep -Fq -- '-secure-cookie' "$fixture/log"
rm "$fixture/missing-secure-cookie"
run 1 --check
echo active >"$fixture/state"
run 1 --deploy
cmp /bin/true "$target"
echo inactive >"$fixture/state"
touch "$fixture/reject"
run 1 --deploy
cmp /bin/true "$target"
[[ ! -e $previous && $(cat "$fixture/state") == inactive ]]
rm "$fixture/reject"
run 0 --deploy
[[ ! -e $previous ]]
run 0 --check
run 0 --deploy
digest=$(sha256sum "$fixture/candidate" | awk '{print $1}')
[[ $(cat "$previous") == "$digest" ]]
systemctl --user stop relaygauge.service
cp /bin/true "$target"
echo failed >"$fixture/state"
echo occupied >"$fixture/port"
run 1 --deploy
cmp /bin/true "$target"
: >"$fixture/port"
echo invalid >"$previous"
run 1 --deploy
cmp /bin/true "$target"
echo "$digest" >"$previous"
printf new >>"$fixture/candidate"
touch "$fixture/reject"
run 1 --deploy
cmp /bin/sleep "$target"
run 0 --check
systemctl --user stop relaygauge.service
cp /bin/true "$target"
rm "$fixture/reject"
run 0 --deploy
cmp "$fixture/candidate" "$target"
[[ $(cat "$previous") == "$digest" ]]
run 0 --rollback
cmp /bin/sleep "$target"
echo '本机部署回归通过'
