# AI 数字员工 (dsh) — 多阶段构建
# 基于 ubuntu:24.04，用 docker buildx 构建

# ---------- 阶段 1: 构建 Go 程序 ----------
FROM ubuntu:24.04 AS builder

RUN apt-get update && \
    apt-get install -y --no-install-recommends \
        ca-certificates \
        golang-go \
        git \
        gcc \
        libc6-dev \
        pkg-config \
    && rm -rf /var/lib/apt/lists/*

WORKDIR /src

# 先复制 go.mod / go.sum，利用缓存
COPY go.mod go.sum ./
RUN GOPROXY=https://goproxy.cn,direct go mod download || true

# 复制源码
COPY . .

# 构建（CGO 需要 gcc，SQLite 走纯 Go 驱动则不需要；这里保留 CGO 兼容）
# 同镜像双入口：dp-agt-dsh（控制面）+ runner（执行节点）
RUN GOPROXY=https://goproxy.cn,direct CGO_ENABLED=1 GOOS=linux GOARCH=amd64 \
    go build -ldflags="-s -w" -o /out/dp-agt-dsh ./cmd/dp-agt-dsh && \
    GOPROXY=https://goproxy.cn,direct CGO_ENABLED=1 GOOS=linux GOARCH=amd64 \
    go build -ldflags="-s -w" -o /out/runner ./cmd/runner

# ---------- 阶段 2: 运行时 ----------
FROM ubuntu:24.04

RUN apt-get update && \
    apt-get install -y --no-install-recommends \
        bubblewrap \
        ca-certificates \
        curl \
        dnsutils \
        file \
        iputils-ping \
        jq \
        lsof \
        net-tools \
        netcat-openbsd \
        openssl \
        p7zip-full \
        procps \
        python3 \
        ripgrep \
        sqlite3 \
        telnet \
        uchardet \
        unzip \
        vim-tiny \
        wget \
        xxd \
        zip \
        libstdc++6 \
        tzdata \
    && rm -rf /var/lib/apt/lists/*

# 设置时区（中国标准时间 UTC+8），影响 Go 的 time.Now() 及日志/界面时间显示
ENV TZ=Asia/Shanghai

WORKDIR /app

# 复制 Go 二进制（控制面 + runner 两个入口）
COPY --from=builder /out/dp-agt-dsh /app/dp-agt-dsh
COPY --from=builder /out/runner /app/runner

# 复制 dsh 运行时二进制 + sidecar
COPY bin/deepseek-harness-sdk-runtime-linux-x64 /app/bin/deepseek-harness-sdk-runtime-linux-x64
COPY bin/deepseek-harness-sdk-runtime-linux-x64-rg /app/bin/deepseek-harness-sdk-runtime-linux-x64-rg
COPY bin/linux-x64 /app/bin/linux-x64

# 复制提示词（模板上传接口会删除 prompts/ 后重建，故 /app/prompts 需任意 uid 可写）
COPY prompts/ /app/prompts/

# 前端页面（web/）不再打入镜像：由 compose/deploy.sh 的 bind mount 从宿主机
# 挂载到 /app/web。这里仅建目录并放开权限，保证任意 HOST_UID 可写。
RUN mkdir -p /app/web && chmod 777 /app/web

# 复制 HTTPS 证书（由 build.sh 生成，直接打入镜像，chmod 644 保证任意 uid 可读）
COPY deploy/certs/ /app/deploy/certs/
RUN chmod 644 /app/deploy/certs/cert.pem /app/deploy/certs/key.pem

# 数据目录（容器挂载卷）
RUN mkdir -p /app/data/tasks /app/data/logs /app/data/dsh-home

# 会话工作目录（容器内部，不映射到宿主机）。
# 容器以 --user HOST_UID:GID 运行，目录需对任意 uid 可写。
# runner 侧：runtime/tasks（工作目录）+ runtime/dsh-home（会话历史落盘，可挂载持久化）。
RUN mkdir -p /app/runtime/tasks /app/runtime/dsh-home && chmod 0777 /app/runtime /app/runtime/tasks /app/runtime/dsh-home

# /app 与 /app/prompts 需任意 uid 可写（模板上传会删 prompts/ 后重建）。
RUN chmod 777 /app && chmod -R 777 /app/prompts

# 复制配置模板
COPY data/cfg.yml.template /app/data/cfg.yml.template

# 静态种子资源（第 2 类：cfg.csv.template / mock.json 随镜像打进 /app/assets，不依赖宿主机挂载）
COPY data/cfg.csv.template data/mock.json /app/assets/

EXPOSE 30001

ENV DATA_DIR=/app/data

CMD ["/app/dp-agt-dsh"]