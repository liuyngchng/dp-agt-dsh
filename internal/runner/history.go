package runner

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/klauspost/compress/zstd"
)

// SessionEvent 是 DSH session transcript（session.v4.jsonl.zstd）里的一行事件。
// Raw 保留整行原始 JSON（与 Type 同时暴露，控制面按 type 决定如何渲染；
// type 与 Raw 会被序列化到 /session/:sid/messages 响应里供控制面使用）。
type SessionEvent struct {
	Type string          `json:"type"`
	Raw  json.RawMessage `json:"raw"`
}

// ReadSessionHistory 读取 DSH 落盘的会话历史（session.v4.jsonl.zstd）。
//
// DSH 子进程把会话历史写在 <dshHome>/sessions/<转义cwd>/<sessionID>/session.v4.jsonl.zstd，
// 是 zstd 压缩的 NDJSON（每行一个事件对象）。runtime 0.0.1 未实现 session/load RPC，
// 因此读历史直接解压本地文件（纯 Go，无 CGO / 无系统命令依赖）。
//
// 会话归属绑定 cwd，而 cwd 的转义规则未文档化（实测 /app/runtime/tasks → --app-runtime-tasks--），
// 因此这里不依赖该规则，直接递归扫描 sessions/ 目录，按 sessionID 目录名定位。
// 找不到返回空事件列表（不视为错误），让控制面按「无历史」处理。
func ReadSessionHistory(dshHome, sessionID string) ([]SessionEvent, error) {
	if dshHome == "" || sessionID == "" {
		return nil, nil
	}

	sessionsRoot := filepath.Join(dshHome, "sessions")
	transcriptPath := ""
	_ = filepath.Walk(sessionsRoot, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return nil // 跳过不可读目录，继续扫描
		}
		if info.IsDir() && info.Name() == sessionID {
			candidate := filepath.Join(path, "session.v4.jsonl.zstd")
			if st, statErr := os.Stat(candidate); statErr == nil && !st.IsDir() {
				transcriptPath = candidate
				return filepath.SkipAll
			}
		}
		return nil
	})
	if transcriptPath == "" {
		return nil, nil
	}

	f, err := os.Open(transcriptPath)
	if err != nil {
		return nil, fmt.Errorf("open session transcript: %w", err)
	}
	defer f.Close()

	dec, err := zstd.NewReader(f)
	if err != nil {
		return nil, fmt.Errorf("zstd reader: %w", err)
	}
	defer dec.Close()

	// 先全量解压到内存（会话历史为文档类，量级可控；避免边读边解析时大文件占流）。
	plain, err := io.ReadAll(dec)
	if err != nil {
		return nil, fmt.Errorf("zstd decompress: %w", err)
	}

	var events []SessionEvent
	scanner := bufio.NewScanner(bytes.NewReader(plain))
	scanner.Buffer(make([]byte, 0, 64*1024), 32*1024*1024)
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var header struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(line, &header); err != nil || header.Type == "" {
			continue
		}
		events = append(events, SessionEvent{Type: header.Type, Raw: append(json.RawMessage(nil), line...)})
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("scan transcript: %w", err)
	}
	return events, nil
}
