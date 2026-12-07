#!/bin/bash
# Double-click (macOS Finder) or run (Linux) to start the Aico Link SMT test
# station. The first start creates .venv and installs requirements.txt; later
# starts reinstall only when requirements.txt changes.
set -uo pipefail
cd "$(dirname "$0")" || exit 1

finish() {
    status=$?
    if [ "$status" -ne 0 ]; then
        echo
        echo "测试程序异常退出（${status}）。按回车键关闭窗口。"
        read -r _
    fi
}
trap finish EXIT

pick_python() {
    for candidate in python3.13 python3.12 python3.11 python3.10 python3; do
        if command -v "$candidate" >/dev/null 2>&1 &&
            "$candidate" -c 'import sys; sys.exit(0 if sys.version_info >= (3, 10) else 1)' 2>/dev/null; then
            echo "$candidate"
            return 0
        fi
    done
    return 1
}

if [ ! -x .venv/bin/python ]; then
    python=$(pick_python) || { echo "需要 Python 3.10 或更新版本（python3）。"; exit 1; }
    echo "创建 Python 环境（${python}）…"
    "$python" -m venv .venv || exit 1
fi
wanted=$(.venv/bin/python -c 'import hashlib; print(hashlib.sha256(open("requirements.txt", "rb").read()).hexdigest())')
if [ "$(cat .venv/.deps-installed 2>/dev/null)" != "$wanted" ]; then
    echo "安装依赖（首次启动需要联网）…"
    .venv/bin/python -m pip install --disable-pip-version-check -q -r requirements.txt || exit 1
    echo "$wanted" >.venv/.deps-installed
fi
.venv/bin/python -m smt_test "$@"
