package engine

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"strings"
)

// XMind 解析 — 将 .xmind 文件转换为 Markdown 文本，供记忆库使用。
//
// .xmind 本质是 ZIP 包，内含 content.xml（脑图结构）。
// 解析 content.xml 中的 <topic> 树，递归生成缩进 Markdown 列表。
// 仅依赖 Go 标准库 archive/zip + encoding/xml。

type xmindTopic struct {
	Title    string
	Children []*xmindTopic
}

// readContentXML 提取 ZIP 中 content.xml 的文本内容
func readContentXML(buf []byte) (string, error) {
	zr, err := zip.NewReader(bytes.NewReader(buf), int64(len(buf)))
	if err != nil {
		return "", fmt.Errorf("无法读取 .xmind 文件（不是有效的 ZIP 包）")
	}
	for _, f := range zr.File {
		if f.Name == "content.xml" {
			rc, err := f.Open()
			if err != nil {
				return "", fmt.Errorf("无法读取 content.xml")
			}
			defer rc.Close()
			data, err := io.ReadAll(rc)
			if err != nil {
				return "", fmt.Errorf("无法读取 content.xml")
			}
			return string(data), nil
		}
		if f.Name == "content.json" {
			return "", fmt.Errorf("暂不支持 XMind 2020+ 的 content.json 格式，请另存为旧版 .xmind 或导出为 Markdown")
		}
	}
	return "", fmt.Errorf("无法在 .xmind 中找到 content.xml")
}

// parseXmindTopics 用 XML token 流解析 content.xml，构建 topic 树。
// 忽略 XML namespace（XMind 各版本默认 namespace 不同），只匹配元素 local name。
func parseXmindTopics(xmlContent string) ([]*xmindTopic, error) {
	dec := xml.NewDecoder(strings.NewReader(xmlContent))

	// 栈维护当前 topic 嵌套关系。栈底是根层 topic 列表，栈顶是当前正在构建的 topic。
	// 用哨兵节点收集根层（可能有多个顶层 topic）。
	roots := &xmindTopic{}
	stack := []*xmindTopic{roots}

	var inTitle bool
	var titleBuf strings.Builder

	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("content.xml 解析失败，文件可能已损坏")
		}

		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "topic":
				child := &xmindTopic{}
				parent := stack[len(stack)-1]
				parent.Children = append(parent.Children, child)
				stack = append(stack, child)
			case "title":
				inTitle = true
				titleBuf.Reset()
			}
		case xml.CharData:
			if inTitle {
				titleBuf.Write(t)
			}
		case xml.EndElement:
			switch t.Name.Local {
			case "title":
				inTitle = false
				if len(stack) > 0 {
					stack[len(stack)-1].Title = strings.TrimSpace(titleBuf.String())
				}
			case "topic":
				if len(stack) > 1 {
					stack = stack[:len(stack)-1]
				}
			}
		}
	}
	return roots.Children, nil
}

// findRootTopic 查找第一个带非空 title 的 topic（作为根主题）
func findRootTopic(topics []*xmindTopic) *xmindTopic {
	for _, t := range topics {
		if t.Title != "" {
			return t
		}
		if found := findRootTopic(t.Children); found != nil {
			return found
		}
	}
	return nil
}

// renderXmindTopic 递归将 topic 树渲染为缩进 Markdown 列表
func renderXmindTopic(topic *xmindTopic, depth int, lines *[]string) {
	if topic.Title != "" {
		*lines = append(*lines, strings.Repeat("  ", depth)+"- "+topic.Title)
	}
	for _, kid := range topic.Children {
		renderXmindTopic(kid, depth+1, lines)
	}
}

// XmindToMarkdown 将 .xmind 文件 buffer 解析为 Markdown 字符串。
// 优先解析 XMind 2020+ 的 content.json，回退到 XMind 8 的 content.xml。
// 失败时返回中文错误信息。
func XmindToMarkdown(buf []byte) (string, error) {
	// content.json（XMind 2020+ / Zen）优先。
	if jsonText := readZipEntry(buf, "content.json"); jsonText != "" {
		return jsonToMarkdown(jsonText)
	}
	xmlContent, err := readContentXML(buf)
	if err != nil {
		return "", err
	}
	topics, err := parseXmindTopics(xmlContent)
	if err != nil {
		return "", err
	}
	root := findRootTopic(topics)
	if root == nil {
		return "", fmt.Errorf("无法识别脑图结构，请确认是有效的 .xmind 文件")
	}
	var lines []string
	if root.Title != "" {
		lines = append(lines, "# "+root.Title)
		lines = append(lines, "")
	}
	for _, kid := range root.Children {
		renderXmindTopic(kid, 0, &lines)
	}
	return strings.Join(lines, "\n"), nil
}

// readZipEntry 读取 ZIP 内某个文本条目（去 BOM），不存在返回空串。
func readZipEntry(buf []byte, name string) string {
	zr, err := zip.NewReader(bytes.NewReader(buf), int64(len(buf)))
	if err != nil {
		return ""
	}
	for _, f := range zr.File {
		if f.Name != name {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return ""
		}
		defer rc.Close()
		data, err := io.ReadAll(rc)
		if err != nil {
			return ""
		}
		return strings.TrimPrefix(string(data), "\ufeff")
	}
	return ""
}

// ── content.json（XMind 2020+ / Zen） ──

type jsonXmindTopic struct {
	Title    string            `json:"title"`
	Children *jsonXmindChild   `json:"children"`
}

type jsonXmindChild struct {
	Attached []jsonXmindTopic `json:"attached"`
	Detached []jsonXmindTopic `json:"detached"`
	Summary  []jsonXmindTopic `json:"summary"`
	Callout  []jsonXmindTopic `json:"callout"`
}

func jsonChildren(t jsonXmindTopic) []jsonXmindTopic {
	if t.Children == nil {
		return nil
	}
	out := append([]jsonXmindTopic{}, t.Children.Attached...)
	out = append(out, t.Children.Detached...)
	return out
}

func renderJsonTopic(t jsonXmindTopic, depth int, lines *[]string) {
	title := strings.TrimSpace(t.Title)
	if title != "" {
		*lines = append(*lines, strings.Repeat("  ", depth)+"- "+title)
	}
	for _, kid := range jsonChildren(t) {
		renderJsonTopic(kid, depth+1, lines)
	}
	if t.Children != nil {
		for _, s := range t.Children.Summary {
			if st := strings.TrimSpace(s.Title); st != "" {
				*lines = append(*lines, strings.Repeat("  ", depth+1)+"- 小结："+st)
			}
		}
		for _, c := range t.Children.Callout {
			if ct := strings.TrimSpace(c.Title); ct != "" {
				*lines = append(*lines, strings.Repeat("  ", depth+1)+"- 备注："+ct)
			}
		}
	}
}

func jsonToMarkdown(text string) (string, error) {
	var data []jsonXmindTopic
	if err := json.Unmarshal([]byte(text), &data); err != nil {
		// 也兼容顶层是单个对象的情况。
		var single jsonXmindTopic
		if err2 := json.Unmarshal([]byte(text), &single); err2 == nil && (single.Title != "" || single.Children != nil) {
			data = []jsonXmindTopic{single}
		} else {
			return "", fmt.Errorf("content.json 解析失败，文件可能已损坏")
		}
	}
	if len(data) == 0 {
		return "", fmt.Errorf("无法识别脑图结构，请确认是有效的 .xmind 文件")
	}
	multi := len(data) > 1
	var lines []string
	for _, sheet := range data {
		title := strings.TrimSpace(sheet.Title)
		if title != "" {
			if multi {
				lines = append(lines, "## "+title)
			} else {
				lines = append(lines, "# "+title)
			}
			lines = append(lines, "")
		}
		for _, kid := range jsonChildren(sheet) {
			renderJsonTopic(kid, 0, &lines)
		}
		if title != "" {
			lines = append(lines, "")
		}
	}
	return strings.TrimSpace(strings.Join(lines, "\n")) + "\n", nil
}
