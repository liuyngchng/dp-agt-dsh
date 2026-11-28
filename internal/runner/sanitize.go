package runner

import "strings"

// SanitizeDirName 清理目录名中的非法字符。
//
// 与 internal/engine.SanitizeDirName 保持一致（两处逻辑必须同步，否则控制面下发的
// workdir_hint 与 runner 本地按 sessionID 反推的目录名会不一致，导致文件浏览找不到目录）。
// 单独复制一份到 runner 包，避免 engine → runner 的循环 import。
func SanitizeDirName(s string) string {
	r := strings.NewReplacer(
		"/", "_", "\\", "_", ":", "_", "*", "_", "?", "_",
		"\"", "_", "<", "_", ">", "_", "|", "_",
	)
	return r.Replace(s)
}
