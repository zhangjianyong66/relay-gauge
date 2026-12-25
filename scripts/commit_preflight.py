"""Read-only security gate for each commit preparation."""
import os
from pathlib import Path
import sys


def main():
    sys.dont_write_bytecode = True
    sys.path.insert(0, str(Path(__file__).resolve().parent))
    from security_hooks import ROOT, git, main as run_diagnosis

    if Path.cwd() != ROOT or any(name in os.environ for name in (
            'GIT_DIR', 'GIT_COMMON_DIR', 'GIT_WORK_TREE', 'GIT_CONFIG')):
        print('请核对 Git 环境覆盖，从当前工作树根目录运行本工作树的预检入口。')
        return 2
    metadata = Path(git('rev-parse', '--absolute-git-dir'))
    if metadata != ROOT / '.git':
        backlink = os.fsdecode((metadata / 'gitdir').read_bytes()).removesuffix('\n')
        if (metadata / backlink).resolve(strict=True) != ROOT / '.git':
            print('Git 登记与当前工作树不一致，请核对工作树引用。')
            return 2
    return run_diagnosis()


if __name__ == '__main__':
    try:
        status = main()
    except Exception:
        print('诊断未完成；请核实当前 Git 工作树、配置可读性和诊断工具。')
        status = 2
    if status:
        print('暂停提交；请查阅 docs/deployment.md 的「敏感信息检查」，核实并处理后重新预检，禁止降级。')
    else:
        print('当前工作树预检通过；仍须检查暂存差异和提交说明。')
    sys.exit(status)
