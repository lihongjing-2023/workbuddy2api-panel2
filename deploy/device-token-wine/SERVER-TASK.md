# 服务器部署任务书：Docker 容器内运行 X-Device-Token 内置供给器（Windows SDK + Wine）

## 0. 交付物与来源

`wb2a-device-token-wine.zip`（34,338,755 字节，SHA256 `5CAF006B424CB5C7BC6D89F82DC35977846FF3F8FD1EB3E270DF7B449CB6F9E0`）

| 包内文件 | 说明 | SHA256 |
|---|---|---|
| `turing-sdk/index.cjs` | 官方 N-API 入口（仅允许 `win32` / `darwin`，Linux 原生 Node 会报 unsupported） | `F787A149A28978AFF783643C31AA244FD0295E160B40D66846D16BA652B73F35` |
| `turing-sdk/package.json` | 包描述 | `1AC318FDDE9729C37DACAE0832EB3C6C513E1D7CB9E938AABCCC2AEFBE682BD8` |
| `turing-sdk/build/Release/turing_sdk.node` | Windows 原生模块 | `36BC9797C164837AFA17274553D7ECFD4FAEE4D62065D9312D08733098BB058F` |
| `turing-sdk/build/Release/TuringShieldSDK.dll` | SDK 运行库（与上项同目录加载） | `302C2B3E3CE36FC7F4698E3F52C37D0B71D87F0466CE837A82A696ECF2F077D8` |
| `turing-sdk/build/Release/turing-sdk-variant.json` | 国内版标记 `{"variant":"domestic"}` | `F1F80B950AFBE34544A33BD1187C4E484F3B1B1B9D6EBD0A1B89094CD740454E` |
| `node.exe` | Windows Node v22.23.4（x64） | `DCCC52DE28D8DF2EE22D2062424F8C563070D95D8AD70C54C4BF01D590DEC14F` |
| `vcruntime140.dll` | node.exe 的 MSVC 运行库 | `D5E4D9A3E835FA679450145D6A7D94E36573A509317111904D9B3712C30D9066` |
| `vcruntime140_1.dll` | node.exe 的 MSVC 运行库 | `1F2D41C4AA5DB0BC33EBF7B66D72943A817D7CE6CBE880502A9403823633093F` |
| `msvcp140.dll` | node.exe 的 MSVC 运行库 | `0F885B509A685D2BBFA652FED26B5FB31D88FBDAB0A978C641D1C7B8AA460AA9` |

采集自本机已安装的 **WorkBuddy 5.13.2**（`D:\Program Files\WorkBuddy2026\versions\5.13.2\resources\app.asar.unpacked\native\turing-sdk`）与 Node 22.23.4。令牌与 SDK 属设备凭据，仅供本人自用，勿公开分发；压缩包不纳入 git 仓库（`.gitignore` 已忽略）。

**前置条件**：服务器为 **x86_64 Linux**（ARM 无法用 Wine 跑 Windows `.node`）；已安装 Docker + Compose v2；仓库源码已更新到含 `Dockerfile` 的 `wine` 阶段与 `docker-compose.wine.yml` 的版本；7863 端口可访问。

---

## 仓库实现说明（已提交，无需手改 Dockerfile / compose）

- `Dockerfile` 新增可选运行阶段 `FROM debian:bookworm-slim AS wine`：装 `wine64`、`gcc-mingw-w64-x86-64`（提供 `x86_64-w64-mingw32-gcc`，供给器按需编译 N-API Win32 消息队列泵）、`wget`（HEALTHCHECK）、`python3/bash`，设 `HOME=/home/app`。默认 `runtime` 阶段仍是原 Alpine 镜像，行为不变。
- `docker-compose.wine.yml` 是 override：覆盖 `image: wb2api-wine:local`、`pull_policy: build`、`build.target: wine`，追加供给器环境变量与二进制挂载；端口、`config.json`、`api_key` 沿用主 `docker-compose.yml`。

---

## 步骤 1：上传并解压

把 `wb2a-device-token-wine.zip` 传到服务器项目根目录（`git pull` 后的 `wb2api` 目录），然后：

```bash
cd /opt/wb2api          # 换成你的实际目录
mkdir -p auths data wine-home deploy/device-token-wine/bundle
cp -n config.example.json config.json
unzip -o wb2a-device-token-wine.zip -d deploy/device-token-wine/bundle
chmod -R a+rX ./deploy/device-token-wine/bundle
chmod 777 ./wine-home                # Wine 前缀持久化目录，容器以 uid 10001 写
```

解压后应看到 `deploy/device-token-wine/bundle/turing-sdk/`、`node.exe` 与 3 个 DLL，路径与 `docker-compose.wine.yml` 一致。

生成强 `api_key`（对外监听 `0.0.0.0` 时，空 key 或 `test_key` 会拒绝启动）：

```bash
echo "WB2A_API_KEY=$(openssl rand -hex 24)" >> .env
```

---

## 步骤 2：构建并启动

若部署目录不含源码（只有 `docker-compose.yml` + 数据 + SDK），先把已推送的源码浅克隆到独立目录，并把服务器上 `docker-compose.wine.yml` 的 `build.context: .` 改为该目录（避免把 34MB zip 与 SDK 当作构建上下文传给 Docker）：

```bash
git clone --depth 1 https://github.com/lihongjing-2023/workbuddy2api-panel2.git /root/wb2api-src
sed -i 's|context: \.|context: /root/wb2api-src|' docker-compose.wine.yml
```

分两步构建与启动（`--build-arg` 只能用于 `build`，不能挂在 `up` 上）：

```bash
docker compose -f docker-compose.yml -f docker-compose.wine.yml \
  build --build-arg GOPROXY=https://goproxy.cn,direct --build-arg APT_MIRROR=mirrors.aliyun.com
docker compose -f docker-compose.yml -f docker-compose.wine.yml up -d
docker compose -f docker-compose.yml -f docker-compose.wine.yml logs -f --tail=80
```

境内服务器务必带 `APT_MIRROR=mirrors.aliyun.com`，并先 `mkdir -p wine-home && chmod 777 wine-home`；首次 apt 安装 wine64 + mingw 约数百 MB，低配机器需预留磁盘与内存。

说明：

- 供给器填的是**容器内路径**（`/opt/turing-linux/turing-sdk`、`/opt/turing-linux/node.exe`），由 override 的环境变量注入；检测到 `.exe` 会自动经 `wine64`/`wine` 执行，并把脚本与 SDK 路径转成 `Z:\...`。
- 通过环境变量配置后，面板「配置 → 上游与高级」里的这两个输入框会自动禁用；若想改用面板填，删掉 override 中那两条 `WB2A_DEVICE_TOKEN_*`，容器起来后在面板填上述容器内路径（保存即热生效）。
- `./wine-home` 挂到 `/home/app` 让 Wine 前缀持久化，避免每次容器重启重新初始化导致首取超时。

---

## 步骤 3：验证

日志成功标志：

```text
[设备令牌] 内置 SDK 供给器已生成令牌（长度 N，4m0s 后刷新）
```

查脱敏状态（不回显令牌正文）：

```bash
curl -fsS "http://127.0.0.1:7863/panel/api/device_token" -H "Authorization: Bearer $WB2A_API_KEY" | python3 -m json.tool
```

期望：`auto.enabled=true`、`auto.last_success_at` 非空、`auto.last_error` 为空、`mode="auto"`、`ready=true`、`token_len>0`。

**最后一步（必做）**：对 CN 号**重新 OAuth 扫码登录一次**。已建立的旧会话不会因事后补令牌恢复；登录 `auth/state`、`auth/token` 才会带上令牌并写进账号文件。

---

## 步骤 4：故障排查

| `auto.last_error` / 日志关键字 | 原因与处理 |
|---|---|
| `找不到 wine64 / wine` | Debian `wine64` 包装在 `/usr/lib/wine/wine64`，不在默认 PATH；compose 的 `PATH` 必须追加 `:/usr/lib/wine`（或用 `wine` 阶段镜像但未加 PATH） |
| `wine: '/home/app' is not owned by you` | `wine-home` 挂载目录属主必须是容器 uid（默认 10001）：`chown -R 10001:10001 ./wine-home`；仅 `chmod 777` 且属主 root 时 Wine 仍拒绝 |
| `exit status 216` / `Node.js is only supported on Windows 8.1` | Wine 8 默认模拟 Win7，Node 22 拒绝启动；设 `NODE_SKIP_PLATFORM_CHECK=1`，并一次性 `docker exec -e HOME=/home/app workbuddy2api wine64 winecfg -v win10` |
| `SDK 目录不可用` / `device_token_node 不可用` | 挂载路径写错或权限不足；检查 `ls -l /opt/turing-linux/` 与 `chmod -R a+rX ./deploy/device-token-wine/bundle` |
| `SDK 目录缺少 index.cjs 与 build/Release/turing_sdk.node` | 解压层级不对，应为 `deploy/device-token-wine/bundle/turing-sdk/` 直接含 `index.cjs` |
| `SDK 区域标记 … 无效或不属于国内版` | `build/Release/turing-sdk-variant.json` 须为 `{"variant":"domestic"}`（包内已确认） |
| `辅助脚本没有输出令牌 JSON` / `timeout` | 首次 Wine 初始化或消息泵编译失败；确认镜像内有 `x86_64-w64-mingw32-gcc`，查看 `docker compose logs` 里 `[设备令牌]` 详细 stderr；失败后每 1 分钟自动重试 |
| Wine 报缺 `VCRUNTIME140.dll` / `MSVCP140.dll` | 确认 3 个 DLL 与 `node.exe` 同目录挂载 |
| 容器反复重启 / `permission denied` | 挂载目录属主与 `PUID/PGID`（默认 10001）不一致：`chown -R 10001:10001 ./auths ./data ./wine-home`，或 `PUID=$(id -u) PGID=$(id -g) docker compose ... up -d` |

## 已验证的实操注记（Debian 12 + wine64 8.0 + Node 22.23.4）

CI 从本仓 `wine` 阶段发布的镜像已自带 `wine64` 与 `x86_64-w64-mingw32-gcc`；若服务器已在运行该镜像，**无需本地重新构建**，只需在 `docker-compose.yml` 追加以下两项后 `docker compose up -d --no-build`：

```yaml
    environment:
      - PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin:/usr/lib/wine
      - WB2A_DEVICE_TOKEN_SDK_DIR=/opt/turing-linux/turing-sdk
      - WB2A_DEVICE_TOKEN_NODE=/opt/turing-linux/node.exe
      - NODE_SKIP_PLATFORM_CHECK=1
    volumes:
      - ./deploy/device-token-wine/bundle/turing-sdk:/opt/turing-linux/turing-sdk:ro
      - ./deploy/device-token-wine/bundle/node.exe:/opt/turing-linux/node.exe:ro
      - ./deploy/device-token-wine/bundle/vcruntime140.dll:/opt/turing-linux/vcruntime140.dll:ro
      - ./deploy/device-token-wine/bundle/vcruntime140_1.dll:/opt/turing-linux/vcruntime140_1.dll:ro
      - ./deploy/device-token-wine/bundle/msvcp140.dll:/opt/turing-linux/msvcp140.dll:ro
      - ./wine-home:/home/app
```

前置：`mkdir -p wine-home && chown -R 10001:10001 wine-home && chmod -R a+rX deploy/device-token-wine/bundle`。实测日志为 `[设备令牌] 内置 SDK 供给器已生成令牌（长度 1066，4m0s 后刷新）`，`/panel/api/device_token` 返回 `mode=auto, ready=true, token_prefix=v3:A…`。

## 注意事项与回退

- 内置供给器生成的是**单一设备令牌**（写入内存全局槽位，TTL 15 分钟，每 4 分钟刷新），优先级低于按号推送与 `device_token_file`；多号共用会被上游关联成同一设备，多号隔离请用按号目录或按号推送。
- 本功能默认只给 CN 号发 `X-Device-Token`；国际版需 `WB2A_DEVICE_TOKEN_INTL=1`（多号需谨慎）。
- 如果不想维护自定义镜像：改走宿主机生成令牌 + 挂目录 + `WB2A_DEVICE_TOKEN_FILE=/app/turing-token/device-token.txt`，宿主机每 3–4 分钟跑一次 `scripts/device-token/generate.cjs`，容器侧 5 秒热读，无需 Wine。
