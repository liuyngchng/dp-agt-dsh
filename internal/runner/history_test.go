package runner

import (
	"os"
	"path/filepath"
	"testing"
)

// 验证能解压现有 DSH 会话历史（本地存在 data/dsh-home 时自动运行，否则跳过）。
func TestReadSessionHistory(t *testing.T) {
	dshHome := filepath.Join("..", "..", "data", "dsh-home")
	if _, err := os.Stat(dshHome); err != nil {
		t.Skip("no data/dsh-home, skip")
	}

	// 用任意存在的 session ID 探测
	sessionsRoot := filepath.Join(dshHome, "sessions")
	var probeSID string
	_ = filepath.Walk(sessionsRoot, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		if info.IsDir() && probeSID == "" && info.Name() != "sessions" {
			if _, statErr := os.Stat(filepath.Join(path, "session.v4.jsonl.zstd")); statErr == nil {
				probeSID = info.Name()
			}
		}
		return nil
	})
	if probeSID == "" {
		t.Skip("no session transcript found")
	}

	events, err := ReadSessionHistory(dshHome, probeSID)
	if err != nil {
		t.Fatalf("read history: %v", err)
	}
	if len(events) == 0 {
		t.Fatal("no events read")
	}

	byType := map[string]int{}
	for _, e := range events {
		byType[e.Type]++
	}
	t.Logf("session %s: %d events: %v", probeSID, len(events), byType)

	for _, want := range []string{"user/message", "assistant/message", "tool/call", "tool/result"} {
		if byType[want] == 0 {
			t.Errorf("missing expected event type %q", want)
		}
	}
}
