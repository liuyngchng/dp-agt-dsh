package runner

import (
	"encoding/json"
)

// ConvertSessionEventsToFrontend 把 DSH 会话 transcript（session.v4.jsonl.zstd）里的事件
// 转换为前端 formatSessionMessages 期望的消息格式，与控制面实时推送（notificationToFrontend）
// 保持一致：只保留 user/message 与 assistant/message，其余内部事件（tool/*、turn/*、step/* 等）跳过；
// 并把 dsh 的 reasoning / tool-call 内容块转换为前端的 thinking / tool_use。
//
// 与 internal/gateway/admin.go 的 convertEventsToFrontend 逻辑等价，但入参是
// ReadSessionHistory 返回的原始事件（含 Raw）。transcript 事件没有外层 time 字段，
// 因此这里不产生 timestamp（前端对缺失 timestamp 的消息会省略时间显示）。
func ConvertSessionEventsToFrontend(events []SessionEvent) []map[string]interface{} {
	out := make([]map[string]interface{}, 0, len(events))
	for _, ev := range events {
		if m := ConvertSessionEventToFrontend(ev); m != nil {
			out = append(out, m)
		}
	}
	return out
}

// ConvertSessionEventToFrontend 转换单个 transcript 事件；非对话事件返回 nil。
func ConvertSessionEventToFrontend(ev SessionEvent) map[string]interface{} {
	if len(ev.Raw) == 0 {
		return nil
	}
	var raw map[string]interface{}
	if err := json.Unmarshal(ev.Raw, &raw); err != nil {
		return nil
	}

	evType, _ := raw["type"].(string)
	var role string
	switch evType {
	case "user/message":
		role = "user"
	case "assistant/message":
		role = "assistant"
	default:
		return nil
	}

	data, _ := raw["data"].(map[string]interface{})
	if data == nil {
		return nil
	}

	// assistant/message 内容在 data.message；user/message 内容直接在 data。
	var message map[string]interface{}
	if role == "assistant" {
		if m, ok := data["message"].(map[string]interface{}); ok {
			message = m
		} else {
			message = data
		}
	} else {
		message = data
	}
	message = convertMessageToFrontend(message)

	return map[string]interface{}{"type": role, "message": message}
}

// convertMessageToFrontend 把 dsh 的 message 内容块转换为前端 formatSessionMessages 期望的格式。
// dsh 使用 reasoning / tool-call 类型，前端期望 thinking / tool_use。
func convertMessageToFrontend(message map[string]interface{}) map[string]interface{} {
	if message == nil {
		return message
	}
	content, ok := message["content"].([]interface{})
	if !ok {
		return message
	}
	converted := make([]interface{}, 0, len(content))
	for _, raw := range content {
		block, ok := raw.(map[string]interface{})
		if !ok {
			converted = append(converted, raw)
			continue
		}
		bt, _ := block["type"].(string)
		switch bt {
		case "reasoning":
			// dsh: {type:"reasoning", text:"..."} → 前端: {type:"thinking", thinking:"..."}
			nb := map[string]interface{}{"type": "thinking"}
			if v, ok := block["text"].(string); ok {
				nb["thinking"] = v
			}
			converted = append(converted, nb)
		case "tool-call":
			// dsh: {type:"tool-call", name, arguments(string), id} → 前端: {type:"tool_use", name, input(obj), id}
			nb := map[string]interface{}{"type": "tool_use"}
			if v, ok := block["name"].(string); ok {
				nb["name"] = v
			}
			if v, ok := block["id"].(string); ok {
				nb["id"] = v
			}
			if args, ok := block["arguments"].(string); ok && args != "" {
				var input interface{}
				if err := json.Unmarshal([]byte(args), &input); err == nil {
					nb["input"] = input
				} else {
					nb["input"] = args
				}
			}
			converted = append(converted, nb)
		default:
			converted = append(converted, block)
		}
	}
	out := make(map[string]interface{}, len(message))
	for k, v := range message {
		out[k] = v
	}
	out["content"] = converted
	return out
}
