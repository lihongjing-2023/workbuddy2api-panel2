FROM golang:1.26.10-alpine AS build
# Go module 代理：默认官方源（境外/CI 不多绕一跳）；境内或镜像环境用
# --build-arg 覆盖，容器内直连 proxy.golang.org 在境内会长时间卡住：
#   docker compose build --build-arg GOPROXY=https://goproxy.cn,direct
# 也可写进 .env（compose 会把 .env 变量当 build-arg 传入）。
# direct 兜底：代理未收录的模块仍能直接回源，不会因缺包而构建失败。
ARG GOPROXY=https://proxy.golang.org,direct
ENV GOPROXY=${GOPROXY}
WORKDIR /src
COPY go.mod ./
RUN go mod download
COPY . .
ARG APP_VERSION=dev
# 一次编译全部二进制（工具进镜像，容器内可直接跑脚本）。全部 -trimpath -s -w。
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.appVersion=${APP_VERSION}" -o /out/wb2api ./cmd/server \
 && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/signin_bin ./cmd/signin \
 && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/login ./cmd/login \
 && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/credit ./cmd/credit

# 可选运行阶段：带 Wine 的 Debian 镜像，供内置设备令牌供给器在容器内拉起
# 官方 Windows 版 turing_sdk.node + node.exe（方案 A）。
# 构建：docker build --target wine -t wb2api-wine:local .
# 配套 compose：docker compose -f docker-compose.yml -f docker-compose.wine.yml up -d --build
# 放在 runtime 之前，保证默认 docker build / CI 仍产出精简的 Alpine runtime。
FROM debian:bookworm-slim AS wine
# 境内构建可加 --build-arg APT_MIRROR=mirrors.aliyun.com 换源，避免 deb.debian.org 下载超时。
ARG APT_MIRROR=deb.debian.org
# wine64：加载 Windows 原生 turing_sdk.node / node.exe；
# gcc-mingw-w64-x86-64：提供 x86_64-w64-mingw32-gcc，按需编译 N-API Win32 消息队列泵；
# wget：HEALTHCHECK；python3/bash：login.sh 等脚本。
RUN if [ "$APT_MIRROR" != "deb.debian.org" ]; then \
      sed -i "s|deb.debian.org|${APT_MIRROR}|g; s|security.debian.org|${APT_MIRROR}|g" /etc/apt/sources.list.d/debian.sources; \
    fi \
 && DEBIAN_FRONTEND=noninteractive apt-get -o Acquire::Retries=3 \
      -o Acquire::http::Timeout=30 -o Acquire::https::Timeout=30 update \
 && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
      -o Acquire::Retries=3 -o Acquire::http::Timeout=30 -o Acquire::https::Timeout=30 \
      wget ca-certificates tzdata python3 bash wine64 gcc-mingw-w64-x86-64 \
 && rm -rf /var/lib/apt/lists/* \
 && useradd -u 10001 -m app
WORKDIR /app
COPY --from=build /out/wb2api /app/wb2api
COPY --from=build /out/signin_bin /app/signin_bin
COPY --from=build /out/login /app/login
COPY --from=build /out/credit /app/credit
COPY login.sh signin.sh credit.sh /app/
COPY scripts/probe_active.py /app/scripts/probe_active.py
RUN sed -i 's/\r$//' /app/login.sh /app/signin.sh /app/credit.sh && chmod 755 /app/login.sh /app/signin.sh /app/credit.sh
COPY config.example.json /app/config.json
USER app
# Wine 首次启动写 $HOME/.wine；compose 将 ./wine-home 挂到 /home/app 持久化前缀。
ENV HOME=/home/app
EXPOSE 7863
HEALTHCHECK --interval=30s --timeout=5s --start-period=5s \
  CMD wget -qO- http://127.0.0.1:7863/healthz || exit 1
ENTRYPOINT ["/app/wb2api", "-config", "/app/config.json"]

# 默认运行阶段：精简 Alpine 镜像（CI 不指定 --target 时构建这一段）。
FROM alpine:3.20 AS runtime
# python3：login.sh 的 JSON 解析 / 签到 / 落盘；bash：shell 脚本体。
RUN apk add --no-cache wget ca-certificates tzdata python3 bash \
 && adduser -D -u 10001 app \
 && mkdir -p /app/auths /app/data \
 && chown -R app:app /app
WORKDIR /app
# 脚本置入 + 去 CRLF（Windows 检出可能性）在切到 app 之前以 root 完成——
# app 对 root 所有文件无写权限，sed -i 需要写权限。
COPY --from=build /out/wb2api /app/wb2api
COPY --from=build /out/signin_bin /app/signin_bin
COPY --from=build /out/login /app/login
COPY --from=build /out/credit /app/credit
COPY login.sh signin.sh credit.sh /app/
COPY scripts/probe_active.py /app/scripts/probe_active.py
RUN sed -i 's/\r$//' /app/login.sh /app/signin.sh /app/credit.sh && chmod 755 /app/login.sh /app/signin.sh /app/credit.sh
# 镜像不带真实配置：落 example 作为默认（生产由挂载卷 /app/config.json 覆盖）
COPY config.example.json /app/config.json
USER app
EXPOSE 7863
HEALTHCHECK --interval=30s --timeout=5s --start-period=5s \
  CMD wget -qO- http://127.0.0.1:7863/healthz || exit 1
ENTRYPOINT ["/app/wb2api", "-config", "/app/config.json"]
