#!/usr/bin/env bash
set -euo pipefail
cd -- "$(dirname -- "$0")/.."
version=8.30.1
fail() { printf '%s\n' "$1" >&2; exit 2; }
install_tool() {
  if command -v gitleaks >/dev/null; then
    [[ $(gitleaks version) == "$version" ]] || fail '已有其他版本的 Gitleaks，请先手动处理。'
    return
  fi
  local platform checksum archive hash
  case $(uname -sm) in
    'Linux x86_64') platform=linux_x64; checksum=551f6fc83ea457d62a0d98237cbad105af8d557003051f41f3e7ca7b3f2470eb ;;
    'Linux aarch64') platform=linux_arm64; checksum=e4a487ee7ccd7d3a7f7ec08657610aa3606637dab924210b3aee62570fb4b080 ;;
    'Darwin arm64') platform=darwin_arm64; checksum=b40ab0ae55c505963e365f271a8d3846efbc170aa17f2607f13df610a9aeb6a5 ;;
    'Darwin x86_64') platform=darwin_x64; checksum=dfe101a4db2255fc85120ac7f3d25e4342c3c20cf749f2c20a18081af1952709 ;;
    *) fail '请手动安装 Gitleaks 8.30.1。' ;;
  esac
  archive="gitleaks_${version}_${platform}.tar.gz"
  tmp=$(mktemp -d)
  trap 'rm -rf -- "$tmp"' EXIT
  curl --proto '=https' --proto-redir '=https' --retry 2 -fsSL \
    "https://github.com/gitleaks/gitleaks/releases/download/v${version}/${archive}" -o "$tmp/release"
  hash=$(python3 -I -c 'import hashlib,sys; print(hashlib.sha256(open(sys.argv[1],"rb").read()).hexdigest())' "$tmp/release")
  [[ $hash == "$checksum" ]] || fail 'Gitleaks 发布包摘要不符。'
  tar -xzf "$tmp/release" -C "$tmp" gitleaks
  mkdir -p "$HOME/.local/bin"
  [[ ! -e $HOME/.local/bin/gitleaks && ! -L $HOME/.local/bin/gitleaks ]] || fail '拒绝覆盖已有工具。'
  install -m 755 "$tmp/gitleaks" "$HOME/.local/bin/gitleaks"
  [[ $(gitleaks version) == "$version" ]] || fail 'Gitleaks 版本不符。'
}

export PATH="$PATH:$HOME/.local/bin"
mode=${1:-install}
case "$mode" in
  --tool-only) install_tool; exit 0 ;;
  install|--private|--uninstall) ;;
  *) fail '用法：install-security-hooks.sh [--private | --tool-only | --uninstall]' ;;
esac
[[ $(git rev-parse --show-toplevel) == "$PWD" ]] || fail '请在项目 Git 仓库内安装。'
# core.hooksPath without a condition would change every linked worktree.
gitdir=$(git rev-parse --absolute-git-dir)
[[ $gitdir != *['*?[]']* && $gitdir != *$'\n'* ]] || fail 'Git 元数据目录含模式字符。'
key="includeIf.gitdir:$gitdir.path"
settings="$gitdir/modelcheck-security.config"
if [[ $mode == --uninstall ]]; then
  [[ $(git config --local --get-all "$key") == "$settings" ]] || fail '未找到独立的本项目 Hooks 配置，拒绝更改。'
  git config --local --fixed-value --unset-all "$key" "$settings"
  rm -f -- "$settings"
  echo '已移除当前工作树的安全钩子，保留用户工具和私有规则。'
  exit 0
fi
if git config --get core.hooksPath >/dev/null || git config --get modelcheck.sensitivePatterns >/dev/null ||
    [[ -e $settings || -L $settings ]] || git config --local --get-all "$key" >/dev/null; then
  fail '已配置 Hooks 或私有规则，请先核对；不会覆盖现有设置。'
fi
for hook in "$(git rev-parse --git-path hooks)"/*; do
  [[ ! -e $hook || $hook == *.sample ]] || fail '已有 Git 钩子，拒绝覆盖。'
done
[[ -x .githooks/pre-commit && -x .githooks/commit-msg && -x scripts/check-sensitive.sh ]] || fail '钩子缺失或不可执行。'
install_tool
umask 077
git config --file "$settings" core.hooksPath .githooks
rollback() {
  git config --local --fixed-value --unset-all "$key" "$settings" 2>/dev/null || true
  rm -f -- "$settings"
}
trap rollback ERR
if [[ $mode == --private ]]; then
  git config --file "$settings" modelcheck.sensitivePatterns "${XDG_CONFIG_HOME:-$HOME/.config}/modelcheck/sensitive-patterns.json"
fi
git config --local --add "$key" "$settings"
if [[ $(git config --get core.hooksPath) != .githooks ]] || ! ./scripts/check-sensitive.sh working; then
  rollback
  fail '自检未通过，已撤销钩子设置。'
fi
trap - ERR
echo '当前工作树已启用 pre-commit 和 commit-msg 检查。'
