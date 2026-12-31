#!/usr/bin/env python3
"""按账号生成合成设备画像的 X-Device-Token，并喂给本仓网关。

本仓已原生支持按号目录（upstream.device_token_file 指向 <dir>/<uid>.txt）
与按号推送 API（PUT /panel/api/accounts/<uid>/device_token）。本脚本只负责
调用 turing_token.py 为每个 uid 生成稳定绑定的令牌并原子落地/推送，
不改写账号 auth JSON，也不触碰网关核心的指纹头逻辑。

来源：对接逻辑为本仓新增；令牌生成器改编自 workbuddy-manager（MIT，见 README.md）。
"""
from __future__ import annotations

import argparse
import json
import os
import re
import subprocess
import sys
import tempfile
import urllib.error
import urllib.request
from pathlib import Path
from typing import Any

HERE = Path(__file__).resolve().parent
TOKEN_TOOL = HERE / "turing_token.py"
AUTH_GLOB = re.compile(r"^workbuddy[0-9A-Za-z_-]{0,80}\.json$")


def parse_args() -> argparse.Namespace:
    p = argparse.ArgumentParser(description="按号生成合成设备画像令牌并写入本仓按号目录 / 推送面板")
    p.add_argument("--accounts-dir", required=True, help="本仓 auths 目录（workbuddy*.json）")
    p.add_argument("--out-dir", default="", help="按号目录：<out-dir>/<uid>.txt，配合 upstream.device_token_file")
    p.add_argument("--push", default="", help="面板地址，如 http://127.0.0.1:7863；走按号推送 API")
    p.add_argument("--api-key", default=os.environ.get("WB2A_API_KEY", ""), help="面板 api_key（或环境变量 WB2A_API_KEY）")
    p.add_argument("--realm", choices=("all", "cn", "global"), default="all", help="只处理指定版本账号（默认全部）")
    p.add_argument("--dry-run", action="store_true", help="只生成并校验，不写文件、不推送")
    p.add_argument("--limit", type=int, default=0, help="最多处理多少个账号（0=全部）")
    # 以下参数透传 turing_token.py
    p.add_argument("--sdk", default="", help="官方 Windows 版 turing-sdk 目录")
    p.add_argument("--wine", default="", help="wine64 可执行文件")
    p.add_argument("--node-win", default="", help="Windows 版 node.exe")
    p.add_argument("--wineprefix", default="", help="WINEPREFIX 目录")
    p.add_argument("--timeout", type=float, default=20.0, help="单账号 fetchDeviceToken 超时秒数")
    p.add_argument("--start-delay-ms", type=int, default=0, help="Frida hook 安装等待毫秒")
    p.add_argument("--verbose", action="store_true")
    return p.parse_args()


def _acquire_lock() -> Any:
    try:
        import fcntl
    except Exception:
        return None
    handle = (Path(tempfile.gettempdir()) / "wb2a-token-profiles.lock").open("a+")
    try:
        fcntl.flock(handle.fileno(), fcntl.LOCK_EX | fcntl.LOCK_NB)
    except Exception:
        handle.close()
        raise SystemExit("已有 sync_to_panel.py 在运行，跳过本轮")
    return handle


def account_info(path: Path) -> tuple[str, str]:
    """兼容本仓 auth 文件的嵌套与平铺两种形态，返回 (uid, realm)。"""
    try:
        data = json.loads(path.read_text(encoding="utf-8"))
    except Exception:
        return "", ""
    if not isinstance(data, dict):
        return "", ""
    nested_auth = data.get("auth") if isinstance(data.get("auth"), dict) else {}
    nested_account = data.get("account") if isinstance(data.get("account"), dict) else {}
    uid = ""
    for src in (nested_account, nested_auth, data):
        v = str(src.get("uid") or "").strip()
        if v:
            uid = v
            break
    realm = ""
    for src in (nested_auth, data):
        v = str(src.get("realm") or "").strip().lower()
        if v in ("cn", "global"):
            realm = v
            break
    if not realm:
        domain = ""
        for src in (nested_auth, data):
            domain = str(src.get("domain") or "").strip().lower()
            if domain:
                break
        realm = "global" if domain.endswith("workbuddy.ai") else "cn"
    return uid or path.stem, realm


def generate_token(args: argparse.Namespace, uid: str) -> str:
    cmd = [sys.executable, str(TOKEN_TOOL), "--account", uid, "--print-token", "--require-verified",
           "--timeout", str(args.timeout)]
    for flag, val in (("--sdk", args.sdk), ("--wine", args.wine), ("--node-win", args.node_win),
                      ("--wineprefix", args.wineprefix)):
        if val:
            cmd += [flag, val]
    if args.start_delay_ms:
        cmd += ["--start-delay-ms", str(args.start_delay_ms)]
    if args.verbose:
        cmd.append("--verbose")
    proc = subprocess.run(cmd, cwd=str(HERE), capture_output=True, text=True,
                          encoding="utf-8", errors="replace", timeout=args.timeout + 90)
    if proc.returncode != 0:
        raise RuntimeError("turing_token.py 退出码 %s: %s" % (
            proc.returncode, (proc.stderr or proc.stdout or "").strip()[-800:]))
    tok = (proc.stdout or "").strip().splitlines()[-1].strip()
    if not tok.startswith("v3:"):
        raise RuntimeError("令牌形态异常（非 v3: 开头）")
    return tok


def atomic_write(path: Path, token: str) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    tmp = path.with_name(path.name + ".%d.tmp" % os.getpid())
    try:
        with tmp.open("w", encoding="utf-8") as f:
            f.write(token + "\n")
            f.flush()
            os.fsync(f.fileno())
        os.chmod(tmp, 0o600)
        os.replace(tmp, path)
    finally:
        if tmp.exists():
            tmp.unlink()


def push_token(base: str, api_key: str, uid: str, token: str) -> None:
    from urllib.parse import quote
    url = base.rstrip("/") + "/panel/api/accounts/" + quote(uid, safe="") + "/device_token"
    req = urllib.request.Request(
        url,
        data=json.dumps({"token": token}).encode("utf-8"),
        headers={"Content-Type": "application/json", "Authorization": "Bearer " + api_key},
        method="PUT",
    )
    with urllib.request.urlopen(req, timeout=15) as resp:
        if resp.status != 200:
            raise RuntimeError("面板推送失败 HTTP %s" % resp.status)


def main() -> int:
    args = parse_args()
    if not args.out_dir and not args.push:
        raise SystemExit("需要 --out-dir 或 --push 至少一个")
    if args.push and not args.api_key:
        raise SystemExit("--push 需要 --api-key 或环境变量 WB2A_API_KEY")
    lock = _acquire_lock()
    accounts_dir = Path(args.accounts_dir)
    if not accounts_dir.is_dir():
        raise SystemExit("账号目录不存在: " + str(accounts_dir))
    files = sorted(p for p in accounts_dir.iterdir() if p.is_file() and AUTH_GLOB.match(p.name))
    done, failed = 0, 0
    for path in files:
        if args.limit and done + failed >= args.limit:
            break
        uid, realm = account_info(path)
        if not uid:
            continue
        if args.realm != "all" and realm != args.realm:
            continue
        try:
            tok = generate_token(args, uid)
            if not args.dry_run:
                if args.out_dir:
                    atomic_write(Path(args.out_dir) / (uid + ".txt"), tok)
                if args.push:
                    push_token(args.push, args.api_key, uid, tok)
            print("ok uid=%s realm=%s len=%d" % (uid, realm, len(tok)))
            done += 1
        except Exception as exc:
            print("FAIL uid=%s realm=%s: %s" % (uid, realm, exc), file=sys.stderr)
            failed += 1
    if lock is not None:
        lock.close()
    print("summary: ok=%d failed=%d" % (done, failed))
    return 0 if failed == 0 else 1


if __name__ == "__main__":
    raise SystemExit(main())
