// Package harness 负责"把本服务接进本机各种 agent 客户端"。
//
// 设计取舍：
//   - **只做探测 + 生成配置片段 + 带备份的写入**，不猜客户端支持什么；
//     每个 harness 的配置位置与格式都在 detectors 里写死（那是已知事实，不是猜测）。
//   - **写入前一定备份**，并且写前展示 diff —— 用户的配置文件可能还有别的东西，
//     静默重写是事故。
//   - **只合并 mcp 条目，不重排/不格式化整份文件**：很多客户端配置文件带注释或
//     特定排版，JSON 往返会抹掉它们（AGENTS.md 里记过同类教训）。
package harness

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Kind 是客户端类型。
type Kind string

const (
	KindOpenCode   Kind = "opencode"
	KindClaudeCode Kind = "claude-code"
	KindCodex      Kind = "codex"
	KindZCode      Kind = "zcode"
	KindDSH        Kind = "dsh"
)

// ServerEntry 是写进客户端配置的一条 MCP 服务器定义。
//
// 远程（streamable-http）与本地（stdio 子进程）两种形态：
// 本服务的推荐形态是 remote，因为单例进程可以给所有项目共用。
type ServerEntry struct {
	Type    string   `json:"type"` // remote | local
	URL     string   `json:"url,omitempty"`
	Command []string `json:"command,omitempty"`
	Enabled bool     `json:"enabled"`
}

// Detected 是一次探测结果。
type Detected struct {
	Kind       Kind   `json:"kind"`
	Name       string `json:"name"`
	ConfigPath string `json:"config_path"`
	Exists     bool   `json:"exists"`
	// AlreadyConfigured 表示该配置里已经有我们的条目（可能指向别的地址）。
	AlreadyConfigured bool   `json:"already_configured"`
	CurrentURL        string `json:"current_url,omitempty"`
	// MergeHint 说明该客户端的配置结构（哪个键下是 mcp 服务器表）。
	MergeHint string `json:"merge_hint"`
}

// Detectors 是全部已知客户端的探测规则。
//
// 新增一个客户端 = 在这里加一条。路径全部从环境变量派生，不写死盘符
// （用户可能把配置放在 D: 或自定义 XDG 目录）。
func detectors() []struct {
	kind    Kind
	name    string
	paths   []string
	keyPath []string // mcp 服务器表在 JSON 里的路径
} {
	home, _ := os.UserHomeDir()
	join := filepath.Join

	paths := func(parts ...string) string { return join(parts...) }

	return []struct {
		kind    Kind
		name    string
		paths   []string
		keyPath []string
	}{
		{
			kind: KindOpenCode, name: "opencode",
			paths: []string{
				paths(home, ".config", "opencode", "opencode.json"),
				paths(home, ".config", "opencode", "opencode.jsonc"),
			},
			keyPath: []string{"mcp"},
		},
		{
			kind: KindClaudeCode, name: "Claude Code",
			paths: []string{
				paths(home, ".claude.json"),
				paths(home, ".claude", "settings.json"),
			},
			keyPath: []string{"mcpServers"},
		},
		{
			kind: KindCodex, name: "Codex",
			paths: []string{
				paths(home, ".codex", "config.json"),
				paths(home, ".codex", "config.toml"),
			},
			keyPath: []string{"mcp_servers"},
		},
		{
			kind: KindZCode, name: "ZCode",
			paths: []string{
				paths(home, ".zcode", "config.json"),
			},
			keyPath: []string{"mcpServers"},
		},
		{
			kind: KindDSH, name: "DSH",
			paths: []string{
				paths(home, ".dsh", "profiles", "web", "cordis.patch.yml"),
				paths(home, ".dsh", "config.yml"),
			},
			keyPath: []string{"mcp"},
		},
		{
			// 兜底：项目级配置（在用户当前工作目录下），常被忽略但很常用
			kind: KindOpenCode, name: "opencode（项目级）",
			paths:   []string{paths(".", ".opencode", "opencode.json")},
			keyPath: []string{"mcp"},
		},
	}
}

// ServerName 是写进客户端配置的服务器名。
const ServerName = "instruments"

// Detect 扫描本机已安装的客户端及其当前配置状态。
func Detect(defaultURL string) ([]Detected, error) {
	out := make([]Detected, 0, 6)
	seen := make(map[string]bool)
	for _, d := range detectors() {
		for _, path := range d.paths {
			abs, err := filepath.Abs(path)
			if err != nil {
				continue
			}
			if seen[abs] {
				continue
			}
			seen[abs] = true
			info := Detected{
				Kind: d.kind, Name: d.name, ConfigPath: abs,
				MergeHint: strings.Join(d.keyPath, "."),
			}
			data, err := os.ReadFile(abs)
			if err != nil {
				if !os.IsNotExist(err) {
					out = append(out, info)
				}
				continue
			}
			info.Exists = true
			// 只在 JSON 里查；YAML/TOML 用文本查（避免引入依赖）
			if strings.HasSuffix(abs, ".json") || strings.HasSuffix(abs, ".jsonc") {
				var doc map[string]any
				if json.Unmarshal(stripJSONC(data), &doc) == nil {
					if url := lookupServerURL(doc, d.keyPath); url != "" {
						info.AlreadyConfigured = true
						info.CurrentURL = url
					}
				}
			} else {
				text := string(data)
				if strings.Contains(text, ServerName) && strings.Contains(text, defaultURL) {
					info.AlreadyConfigured = true
					info.CurrentURL = defaultURL
				}
			}
			out = append(out, info)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Exists != out[j].Exists {
			return out[i].Exists
		}
		return out[i].ConfigPath < out[j].ConfigPath
	})
	return out, nil
}

// lookupServerURL 取 mcp 服务器表里我们那条的 url。
func lookupServerURL(doc map[string]any, keyPath []string) string {
	var cur any = doc
	for _, key := range keyPath {
		m, ok := cur.(map[string]any)
		if !ok {
			return ""
		}
		cur = m[key]
	}
	servers, ok := cur.(map[string]any)
	if !ok {
		return ""
	}
	entry, ok := servers[ServerName].(map[string]any)
	if !ok {
		return ""
	}
	if url, ok := entry["url"].(string); ok {
		return url
	}
	return ""
}

// Plan 是一次待执行的配置变更。
type Plan struct {
	Kind       Kind   `json:"kind"`
	Name       string `json:"name"`
	ConfigPath string `json:"config_path"`
	// Diff 是给人看的变更预览（不渲染完整文件）。
	Diff string `json:"diff"`
	// backup 路径在执行后填写。
	Backup string `json:"backup,omitempty"`
	// content 是最终要写入的字节。
	content []byte
	// Action 描述动作：create / update / noop / unsupported
	Action string `json:"action"`
}

// BuildPlan 为某个已探测到的客户端生成变更计划（不落盘）。
//
// 只合并我们那一条 mcp 条目：其它条目原样保留，键顺序与缩进按 2 空格重排
// （JSON 无法保留原始排版，这点在 Diff 里会明确说明）。
func BuildPlan(target Detected, entry ServerEntry) (Plan, error) {
	plan := Plan{Kind: target.Kind, Name: target.Name, ConfigPath: target.ConfigPath}
	if strings.HasSuffix(target.ConfigPath, ".yml") || strings.HasSuffix(target.ConfigPath, ".toml") {
		plan.Action = "unsupported"
		plan.Diff = fmt.Sprintf("%s 是 YAML/TOML 配置，本工具只自动写 JSON；请手工在 %s 下加入：\n%s",
			filepath.Base(target.ConfigPath), target.MergeHint, sampleJSON(entry))
		return plan, nil
	}

	raw, err := os.ReadFile(target.ConfigPath)
	exists := err == nil
	if err != nil && !os.IsNotExist(err) {
		return plan, err
	}
	doc := map[string]any{}
	if exists && len(raw) > 0 {
		if err := json.Unmarshal(stripJSONC(raw), &doc); err != nil {
			return plan, fmt.Errorf("解析 %s 失败（%w）；为避免破坏文件，不自动改写", target.ConfigPath, err)
		}
	}

	keyPath := strings.Split(target.MergeHint, ".")
	// 逐层建表
	cur := doc
	for _, key := range keyPath {
		next, ok := cur[key].(map[string]any)
		if !ok {
			next = map[string]any{}
			cur[key] = next
		}
		cur = next
	}
	before, _ := json.Marshal(cur[ServerName])
	newEntry := map[string]any{
		"type":    entry.Type,
		"enabled": entry.Enabled,
	}
	if entry.URL != "" {
		newEntry["url"] = entry.URL
	}
	if len(entry.Command) > 0 {
		newEntry["command"] = entry.Command
	}
	after, _ := json.Marshal(newEntry)
	cur[ServerName] = newEntry

	if exists && string(before) == string(after) {
		plan.Action = "noop"
		plan.Diff = fmt.Sprintf("%s 已配置为同一地址，无需修改。", target.ConfigPath)
		return plan, nil
	}
	plan.Action = "update"
	if !exists {
		plan.Action = "create"
	}

	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return plan, err
	}
	out = append(out, '\n')
	plan.content = out

	plan.Diff = fmt.Sprintf("文件：%s\n动作：%s\n\n- %s\n+ %s\n\n（JSON 会被重排为 2 空格缩进；其它 mcp 条目与顶层键保持原值）",
		target.ConfigPath, plan.Action, string(before), string(after))
	return plan, nil
}

// Apply 执行计划：备份 → 写临时文件 → 原子替换。
//
// 注意 plan 是值传递：备份路径与最终内容通过**返回值**带出，调用方必须用返回值
// （`plan, err = Apply(plan)`）。忘了接返回值就会拿不到 Backup，回滚时找不到文件。
func Apply(plan Plan) (Plan, error) {
	if plan.Action == "noop" || plan.Action == "unsupported" {
		return plan, nil
	}
	if len(plan.content) == 0 {
		return plan, fmt.Errorf("plan has no content")
	}
	if _, err := os.Stat(plan.ConfigPath); err == nil {
		backup := plan.ConfigPath + ".bak-instrumenthub"
		if data, err := os.ReadFile(plan.ConfigPath); err == nil {
			if err := os.WriteFile(backup, data, 0o600); err != nil {
				return plan, fmt.Errorf("backup failed, aborting: %w", err)
			}
			plan.Backup = backup
		}
	}
	if err := os.MkdirAll(filepath.Dir(plan.ConfigPath), 0o700); err != nil {
		return plan, err
	}
	tmp := plan.ConfigPath + ".tmp"
	if err := os.WriteFile(tmp, plan.content, 0o600); err != nil {
		return plan, err
	}
	if err := os.Rename(tmp, plan.ConfigPath); err != nil {
		return plan, err
	}
	return plan, nil
}

// Rollback 从备份恢复。
func Rollback(backupPath, configPath string) error {
	data, err := os.ReadFile(backupPath)
	if err != nil {
		return fmt.Errorf("读取备份失败：%w", err)
	}
	return os.WriteFile(configPath, data, 0o600)
}

func sampleJSON(entry ServerEntry) string {
	obj := map[string]any{"type": entry.Type, "url": entry.URL, "enabled": entry.Enabled}
	data, _ := json.MarshalIndent(obj, "  ", "  ")
	return string(data)
}

// stripJSONC 去掉 JSONC 的 // 与 /* */ 注释，让 encoding/json 能解析。
//
// 只做注释剥离，不做别的"修复"：解析失败就如实报错，不猜用户意图。
func stripJSONC(data []byte) []byte {
	out := make([]byte, 0, len(data))
	inString := false
	escaped := false
	for i := 0; i < len(data); i++ {
		c := data[i]
		if inString {
			out = append(out, c)
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == '"' {
				inString = false
			}
			continue
		}
		if c == '"' {
			inString = true
			out = append(out, c)
			continue
		}
		if c == '/' && i+1 < len(data) {
			if data[i+1] == '/' {
				for i < len(data) && data[i] != '\n' {
					i++
				}
				if i < len(data) {
					out = append(out, '\n')
				}
				continue
			}
			if data[i+1] == '*' {
				// 块注释：跳到 "*/" 之后。注意循环结束时 i 指向 '*'，再 +1 到 '/'，
				// 外层 for 的 i++ 会把它推到下一个字符——这里用 i++ 两次保持对齐。
				i += 2
				for i+1 < len(data) && !(data[i] == '*' && data[i+1] == '/') {
					i++
				}
				i++
				continue
			}
		}
		out = append(out, c)
	}
	return out
}
