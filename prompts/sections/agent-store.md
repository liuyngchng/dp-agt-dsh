## 数据共享（Agent 跨任务持久化 KV）

数据共享是跨任务的数据交接区：一个任务可以把结论写入 `ns/key`，另一个无关联的后续任务按相同 `ns` 与 `key` 取出。写入/更新后在设定的保留天数内可用，超期自动清理。

接口令牌通过环境变量 `${DP_AGENT_STORE_AUTH}` 提供，接口地址为 `${DP_AGENT_STORE_URL}`。

### 1. 存入/更新数据

```bash
curl -s -k --noproxy '*' -X POST "${DP_AGENT_STORE_URL}/set" \
  -H "Authorization: Bearer ${DP_AGENT_STORE_AUTH}" \
  -H 'Content-Type: application/json' \
  -d '{"ns":"<命名空间>","key":"<键>","value":"<内容>"}'
```

- 返回 200：写入成功。
- 返回 400：`ns` / `key` 不是合法标识符，或 `value` 非法/超过 100KB。
- 返回 401：Token 未配置或无效 → 在 `fail_reason` 中注明「数据共享未配置」。
- `ns` 约定：提示词模板可用 `{{agent_store_ns}}` 引用当前接口路径的点号形式（如 `demo/write-demo` → `demo.write-demo`）；也可直接写死其它命名空间实现跨接口共享。
- `value` 支持两种类型：
  - **纯文本**：`value` 直接传字符串（默认 `text`）。
  - **JSON**：`value` 直接传对象/数组，或传字符串并加 `"value_type":"json"`（字符串会被校验为合法 JSON）。存 JSON 对象时无需手动 `jq -c` 压缩。

### 2. 读取数据

```bash
curl -s -k --noproxy '*' "${DP_AGENT_STORE_URL}/get?ns=<命名空间>&key=<键>" \
  -H "Authorization: Bearer ${DP_AGENT_STORE_AUTH}"
```

- 返回 200 时 `data.value` 为存储的内容。
- 返回 404：该 `ns/key` 不存在或已过期。
- 取到后用 `jq` 解析即可：`| jq -r '.data.value'`

### 3. 列出某命名空间下所有 key（仅返回 key 名，不含 value）

```bash
curl -s -k --noproxy '*' "${DP_AGENT_STORE_URL}/list?ns=<命名空间>" \
  -H "Authorization: Bearer ${DP_AGENT_STORE_AUTH}"
```

### 4. 删除数据

```bash
curl -s -k --noproxy '*' -X DELETE "${DP_AGENT_STORE_URL}/delete?ns=<命名空间>&key=<键>" \
  -H "Authorization: Bearer ${DP_AGENT_STORE_AUTH}"
```
