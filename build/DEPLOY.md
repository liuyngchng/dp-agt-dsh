# 部署说明

## 发布与更新（重要）

项目采用「基础镜像 + 增量挂载」的发布方式：镜像打包 Go 二进制、DSH 运行时与
业务依赖，`web/`（前端页面）从宿主机挂载进容器，日常前端改动只需替换该目录，
**无需重发整包镜像**。

- `web/` 改动：替换后刷新浏览器即生效。
- Go 二进制 / DSH 运行时 / 系统包改动：需重发镜像。
- `data/`：运行时数据目录，由 `deploy.sh up` 自动创建，**不要**手工清空。

### 首次部署（完整交付，含镜像）

在开发机上构建并导出完整交付物：

```bash
./build/fetch-dsh-runtime.sh     # 首次：拉取 DSH 运行时二进制到 bin/
./build/build.sh 0.1.0           # 构建镜像 dp-agt-dsh:0.1.0
./build/delivery.sh image 0.1.0  # 导出镜像 + 部署包
```

产物（在项目根目录）：

- `dp-agt-dsh.<版本>.<时间戳>.tar.gz` —— 完整镜像归档（`docker load` 导入）
- `dp-agt-dsh-deploy-config.<版本>.<时间戳>.tar.gz` —— 部署包（脚本 + 配置模板 + web/）

把两个包都拷到服务器，`docker load` 导入镜像，解压部署包后按下面「启动服务」部署。

### 日常更新（增量交付，不重发镜像）

打包部署文件（默认模式，不导出镜像）：

```bash
./build/delivery.sh              # 默认：只打部署包（脚本 + 配置模板 + web/）
```

产物：

- `dp-agt-dsh-deploy-config.<版本>.<时间戳>.tar.gz`

拷到服务器，在项目根目录解压覆盖：

```bash
tar -xzf dp-agt-dsh-deploy-config.<版本>.<时间戳>.tar.gz -C /项目目录/
```

- 只有前端改动：刷新浏览器即可。
- 有脚本改动：`./build/deploy.sh restart control` / `runner` 重启对应容器。

> ⚠️ `deploy.sh up` 会强制检查 `web/` 目录存在且非空，缺失直接报错退出，
> 防止 bind mount 用空目录静默顶掉、导致版本错乱。
> 只有改 Go 代码、DSH 运行时、系统包或 `Dockerfile` 时才需要重新
> `./build/build.sh` + `./build/delivery.sh image` 走完整交付。

---

## 启动服务

跨机器集群部署：

```
  1. 生成 token:       ./build/deploy.sh gen-token
  2. 控制面服务器:      ./build/deploy.sh up control
  3. 每台 runner 服务器: ./build/deploy.sh up runner
```

多台服务器各跑一个 runner 时，都用默认端口 31001 即可。

同一台机器上跑多个 runner 才需要区分端口（注意 runner 不会使用任何 ./data/cfg.yml 中的配置参数）：

```sh
RUNNER_PORT=31001 RUNNER_MAX_CONCURRENT=5 ./build/deploy.sh up runner   # 第一个
RUNNER_PORT=31002 RUNNER_MAX_CONCURRENT=5 ./build/deploy.sh up runner   # 第二个
```

详细说明见 ./build/deploy.sh --help

---

## llm_net 网桥（自动创建）

`deploy.sh up` 会自动检测并创建 `llm_net`（bridge）网桥，无需手动 `docker network create`。
control / runner / LLM 网关 / doc-util 等外部服务挂在同一 `llm_net` 上，可通过容器名互访。

**默认网段由 Docker 自动分配**（172.x）。如需固定网段（如 `11.234.0.0/16`），用命令行参数或环境变量，各服务需保持同一网段：

```bash
./build/deploy.sh up control --subnet=11.234.0.0/16 --gateway=11.234.0.1
LLM_NET_SUBNET=11.234.0.0/16 LLM_NET_GATEWAY=11.234.0.1 ./build/deploy.sh up runner
```

查看完整用法：`./build/deploy.sh --help`。

同机部署时，控制面用容器名访问 runner（而非宿主机 IP），data/cfg.yml 里填：

```yaml
runner:
  addresses:
    - name: runner-1
      addr: https://dp-agt-dsh-runner1:31001
    - name: runner-2
      addr: https://dp-agt-dsh-runner2:31002
```

runner 的容器名默认取**部署目录名**（可显式用 `RUNNER_CONTAINER_NAME` 覆盖）：
- 目录 `/data/dp-agt-dsh-runner1/` → 容器名 `dp-agt-dsh-runner1`
- 目录 `/data/dp-agt-dsh-runner2/` → 容器名 `dp-agt-dsh-runner2`

控制面容器名固定为 `dp-agt-dsh-control`。跨机器部署（不同物理机）时无共享 llm_net，
addr 仍填各 runner 服务器的内网 IP。

---

## host 网络模式（可选）

不依赖 llm_net 网桥，容器与宿主机共享网络栈（仅 Linux 生效）：

```bash
./build/deploy-host.sh up control
./build/deploy-host.sh up runner
```

host 模式控制面 `cfg.yml` 的 `runner.addresses` 填宿主机 IP（如 `https://192.168.1.11:31001`）。
