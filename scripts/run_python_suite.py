"""在独立进程中运行一个已登记的 unittest 专项，不允许空跑或跳过。"""

from pathlib import Path
import sys
import unittest


if __name__ == "__main__":
    suite = Path(sys.argv[1]).resolve()
    sys.path.insert(0, str(suite.parent))
    try:
        tests = unittest.defaultTestLoader.loadTestsFromName(suite.stem)
    except SystemExit:
        sys.exit("Python 专项加载时提前退出")
    result = unittest.TextTestRunner(verbosity=2).run(tests)
    if result.skipped or not result.testsRun:
        sys.exit("Python 专项不允许跳过或空跑")
    if not result.wasSuccessful():
        sys.exit(1)
    print(f"\nsuite_passed={result.testsRun}")
