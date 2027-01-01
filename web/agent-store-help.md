# 数据共享 使用说明

跨任务数据交接：任务 A 把结论写入共享库，任务 B（无 session 关联）按相同 `ns` 与 `key` 取出。

## 核心概念

| 概念 | 说明 | 示例 |
|------|------|------|
| `ns`（命名空间） | 接口路径的「点号」形式，用于隔离不同业务的数据 | `demo.write-demo`、`demo.read-demo` |
| `key` | 数据的键名，由提示词作者约定 | `示例结论` |
| `value` | 存储的内容（纯文本或 `JSON`，最大 `100KB`） | 需要存储的数据文本 / `JSON` 对象 |
| `{{agent_store_ns}}` | 提示词占位符，渲染为当前接口路径的点号形式 | `demo.write-demo` |
| `$DP_AGENT_STORE_URL` | 注入给 Agent 的环境变量，数据共享接口地址；<br>控制面下发，有默认值，可被控制面进程环境变量覆盖 | `https://IP:host/api/store` |
| `$DP_AGENT_STORE_AUTH` | 注入给 Agent 的环境变量，鉴权令牌；<br>在管理后台「环境配置」配置 `agent_store.api_token` | 自动注入，Agent 直接用 |

Agent 通过 `curl` 读写，完整命令模板见系统提示词（`CLAUDE.md`）的「数据共享」章节。

---

## 场景一：写入方

接口 `demo/write-demo` 处理完成后，把结论存入共享区。

在 `demo/write-demo.md` 提示词末尾加一段：

> 将本次处理结论通过「数据共享」接口写入，供后续流程引用。`ns` 用 `{{agent_store_ns}}`（渲染为 `demo.write-demo`），`key` 用「示例结论」，`value` 用处理意见文本。命令模板见系统提示词的「数据共享」章节。

写入命令：

```bash
curl -s -k --noproxy '*' -X POST "${DP_AGENT_STORE_URL}/set" \
  -H "Authorization: Bearer ${DP_AGENT_STORE_AUTH}" \
  -H 'Content-Type: application/json' \
  -d '{"ns":"{{agent_store_ns}}","key":"我要记录的key","value":"我要记录的内容"}'
```

> `{{agent_store_ns}}` 是提示词占位符，渲染时会被替换为 `demo.write-demo`，**不是** shell 变量，所以这里用单引号即可，无需双引号展开。
> 若 `${DP_AGENT_STORE_AUTH}` 为空或接口返回 401，说明数据共享未配置——跳过写入，不影响主流程输出。

---

## 场景二：读取方

接口 `demo/read-demo` 执行前，先读取 `demo/write-demo` 共享出的结论。

在 `demo/read-demo.md` 提示词开头加一段：

> 先查询数据共享区，看 `demo/write-demo` 是否已产出结论。读取命令模板见系统提示词的「数据共享」章节。若返回 404 说明上游尚未写入或已过期，属正常情况，标记 `need_human: true` 并注明「共享数据不存在」。

读取命令（`ns` 直接写死上游接口路径 `demo.write-demo`）：

```bash
curl -s -k --noproxy '*' "${DP_AGENT_STORE_URL}/get?ns=demo.write-demo&key=示例结论" \
  -H "Authorization: Bearer ${DP_AGENT_STORE_AUTH}"
```

解析返回 `JSON`，取 `data.value` 即为共享内容。

---

## 关键注意点

1. **`ns` 必须对齐**：写入方可用 `{{agent_store_ns}}`（= 自己的接口路径点号形式）；读取方要显式写对方的接口路径（如 `demo.write-demo`），不能用 `{{agent_store_ns}}`（那会变成 `demo.read-demo`）。
2. **`{{agent_store_ns}}` 是提示词占位符**，渲染期替换，不是 shell 环境变量，`-d '...'` 用单引号即可。
3. **value 支持两种类型**：
   - **纯文本**：`value` 直接传字符串。
   - **JSON**：`value` 直接传对象/数组（curl 的 `-d` 里嵌套），系统自动识别并存储；读取时返回 `value_type: "json"`。无需手动 `jq -c` 压缩。
4. **过期**：写入/更新后超过保留天数自动清理，读取方要做「404 不存在」的兜底处理。

---

## 管理端操作

管理员可在本页面「数据浏览」子 Tab 中查看当前所有共享数据及清理情况。

数据由 Agent 自动读写，管理员通常无需手动增删。
