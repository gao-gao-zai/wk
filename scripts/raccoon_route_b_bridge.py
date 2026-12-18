#!/usr/bin/env python3
"""wk <-> raccoon 注册桥（薄包装）。

正式逻辑在 `adapted/raccoon/src/raccoon/bridge.py`；本文件只负责把
wk 服务端 exec 的调用转给正式模块，保证 Go 侧路径稳定。

用法（由 wk 服务端 exec 调用）：
    python scripts/raccoon_route_b_bridge.py --ecode-keyword 商汤科技
"""
from __future__ import annotations

import os
import sys
from pathlib import Path

_DEFAULT_RACCOON_DIR = Path(__file__).resolve().parent.parent.parent / "adapted" / "raccoon"
RACCOON_DIR = Path(os.environ.get("RACCOON_DIR", str(_DEFAULT_RACCOON_DIR)))
if str(RACCOON_DIR / "src") not in sys.path:
    sys.path.insert(0, str(RACCOON_DIR / "src"))

from raccoon.bridge import main  # noqa: E402

if __name__ == "__main__":
    sys.exit(main())
