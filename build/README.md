# 部署指南（集群模式 · 微服务）

> 控制面与 runner 分离，**每服务一台服务器**，runner 可水平扩容。

## 架构

- **控制面**：对外 API + 管理后台 + 队列调度 + 唯一 SQLite 写者（挂载 `data/`）。容器内监听 `30001`，对外 `HOST_PORT`（默认 `30001`）。
- **runner**：无状态执行节点，只跑 DSH SDK；不读 SQLite、不读 `prompts/`、不挂整个 `data/`（仅挂 `data/runner-home` 会话历史 + `data/memory` 记忆库 + `data/logs`）。容器内监听 `RUNNER_PORT`（默认 `31001`）。

控制面通过 `cfg.yml` 的 `runner.addresses` 静态列表认识 runner（跨机器填宿主机 IP，同机填容器名）。

## 构建与交付

```bash
./build/fetch-dsh-runtime.sh     # 首次：拉取 dsh 运行时二进制到 bin/
./build/build.sh 0.1.0           # 构建镜像 dp-agt-dsh:0.1.0
./build/delivery.sh image 0.1.0  # 导出镜像 + 部署包
```

产物（项目根目录）：

- `dp-agt-dsh.<版本>.<时间戳>.tar.gz` —— 镜像归档（`docker load` 导入）
- `dp-agt-dsh-deploy-config.<版本>.<时间戳>.tar.gz` —— 部署包（脚本 + 配置模板 + web/）

## 部署

### 网桥模式（llm_net，同机/容器名直连）

```bash
./build/deploy.sh gen-token       # 生成 RUNNER_TOKEN → data/.runner-env
./build/deploy.sh up control      # 控制面服务器
./build/deploy.sh up runner       # 每台 runner 服务器
```

### host 网络模式（跨机宿主机 IP 直连）

```bash
./build/deploy-host.sh up control
./build/deploy-host.sh up runner
```

host 模式控制面 `cfg.yml` 的 `runner.addresses` 填宿主机 IP（如 `https://192.168.1.11:31001`）。

## 日常更新（增量，不重发镜像）

- `web/`（前端）由宿主机 bind mount 进容器：替换后刷新浏览器即生效。
- Go 二进制 / DSH 运行时 / 系统依赖改动才需要重发镜像。

## 端口一览

| 端口 | 用途 |
|------|------|
| `30001`（对外，映射到容器 `30001`） | 控制面 |
| `31001`（默认） | runner |
