# 多号设备画像隔离：合成设备 X-Device-Token 供给器（可选）

本仓默认的 `upstream.device_token_sdk_dir` 内置供给器调用官方 SDK 取**本机真实单一设备令牌**，不伪造设备画像；多号共用会被上游关联成同一设备。本目录是从 `workbuddy-manager` 移植的**可选**外部工具，用合成设备画像为每个账号生成独立 `v3:` 令牌，对接本仓已有的按号目录或按号推送 API，不改网关的指纹头与核心链路。

来源与许可：`turing_token.py`、`node_runner.cjs` 改编自 `workbuddy-manager/tools/turing-token/`，MIT License，Copyright (c) 2026 WorkBuddy Manager contributors；本仓对接脚本 `sync_to_panel.py` 与本文档为本仓新增。

## 原理与边界

官方 `fetchDeviceToken()`：采集设备画像 → 向 Turing 服务端申请票据 → zlib 压缩画像 → AES-256-CBC 加密 → 输出 `v3:<票据>#0#<加密画像>`。工具在压缩与加密之间用 Frida hook `BCryptEncrypt`，把真实画像换成按账号 seed 生成的自洽 Windows 合成画像；后续 RSA、服务端票据、AES、组装仍由官方 SDK 完成。

- **本地校验 `verified=true` 只表示解密后与合成画像一致，不代表 WorkBuddy 服务端一定接受**。
- 目标 SDK 为 WorkBuddy AI 国际版 `5.12.5`（channel `400111`）、TuringShield SDK `1.4.5.210`；其他版本内部调用顺序变化需重新确认拦截点。
- Windows 后端需原始压缩缓冲区不小于合成画像压缩长度；Linux/Wine 后端替换指针与长度，不受此限，但需内核允许 ptrace（容器需 `SYS_PTRACE`）。
- 令牌是设备凭据，不要提交、截图或贴到公开 issue。

## 依赖

- Windows x64：Python 3.10+、`pip install frida cryptography`、原生 Windows Node、官方国际版 `native/turing-sdk`（含 `build/Release/TuringShieldSDK.dll`）。
- Linux x86_64：Wine 9+（`wine64`）、Python 3.10+、`frida`、`cryptography`、Windows 版 `node.exe`（已验证 Node 24.15.0）、官方 Windows 版 `native/turing-sdk`、允许 ptrace。

## 用法

单账号（首次自动绑定 seed，此后长期复用同画像，仅令牌字符串与时间字段刷新）：

```bash
python3 tools/device-token-profiles/turing_token.py --account user-001 \
  --sdk /opt/workbuddy-token/sdk-win --require-verified
```

批量喂给本仓网关（**不改写 auth JSON**，原子写 `<out-dir>/<uid>.txt`）：

```bash
python3 tools/device-token-profiles/sync_to_panel.py \
  --accounts-dir /root/workbuddy2api-hub/auths \
  --out-dir /root/workbuddy2api-hub/device-tokens \
  --sdk /opt/workbuddy-token/sdk-win \
  --node-win /opt/workbuddy-token/node-win/node.exe \
  --wineprefix /opt/workbuddy-token/wineprefix
```

网关侧把 `upstream.device_token_file` 指向该目录即可（`internal/upstream/device_token.go` 按 `<dir>/<uid>.txt` → `<dir>/<uid>` 严格取号，缺号不回退；5 秒热读缓存）。也可直接推送到内存：

```bash
python3 tools/device-token-profiles/sync_to_panel.py \
  --accounts-dir ./auths --push http://127.0.0.1:7863 --api-key "$WB2A_API_KEY" \
  --realm global --sdk ... --node-win ...
```

建议每 4 分钟跑一次（cron / systemd timer）。`--dry-run`、`--limit`、`--realm all|cn|global` 可用；Linux 下有 flock 防止定时任务重叠。

## 与本仓默认供给器的关系

| 维度 | 默认 `device_token_sdk_dir` | 本目录合成画像工具 |
|---|---|---|
| 设备身份 | 本机真实设备（单一） | 按账号稳定合成（每号独立） |
| 画像伪造 | 无 | Frida 替换压缩画像 |
| 目标 SDK | CN WorkBuddy 5.13.2（channel 109144） | GL WorkBuddy AI 5.12.5（channel 400111） |
| 部署形态 | Go 进程内 4 分钟定时，面板热生效 | 外部 Python + Frida，cron 定时 |
| 适用场景 | 单号 / 接受同设备 | 多号需设备隔离 |

两者可叠加：本仓按号目录/按号推送的优先级高于内置供给器的全局槽位，因此启用了本工具后，对应 uid 会优先使用合成画像令牌。
