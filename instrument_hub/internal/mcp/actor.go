package mcp

import (
	"net/http"
	"strings"
	"unicode"
)

// 本文件是 MCP 调用方的**身份解析**。
//
// 约定：`X-InstrumentHub-Actor` 是权威来源，由 server.actorOf 解析。本包只负责
// **它缺席时**的推导——一个 MCP 调用方可能不带该头，但仍带着 harness 自己的会话
// 标识；把它丢掉会让租约归属全部变成 "local"，人类在面板上看到"谁占着仪器"就
// 失去了意义。
//
// 产出必须符合 internal/server/identity.go 的**线上格式**（那是权威定义，别在这里
// 另立一套）：
//
//	<who>          本机操作者，例如 "张三" / "agent-opencode-ab12cd34"
//	<node>/<who>   远程中控转发形态，例如 "Lab-B/张三"
//
// 允许的字符：Unicode 字母（含 CJK）、数字、空格、`_` `-` `.`；至多一个 `/`；
// who 段最多 32 个 rune。**冒号不在白名单里**——曾想用 `agent:opencode:abcd`，
// 那会被 sanitizeActor 判非法并静默退回 local，等于白推导。所以分隔符用 `-`。
//
// 三条纪律：
//   - **不编造会话**：客户端没给任何标识时返回 "agent"，并在返回体里标
//     actor_source=default，让人一眼看出"这条没识别出来"。
//   - **短、稳定**：推导出的 actor 会进审计表与租约归属；同一会话头多次调用必须
//     得到同一个串，所以只做确定性截断/清洗，不加随机数或时间戳。
//   - **合法**：产出一律经 normalizeActor 归一，非法字符丢弃而不是把整条弄脏。

// ActorDefault 是"没有识别出调用方"时的 actor。
//
// 取 "agent" 而不是 server.DefaultActor("local")：MCP 调用方与浏览器不是同一类
// 主体，审计里混成 local 会让人误以为"有人在面板上点的"。
const ActorDefault = "agent"

// maxActorRunes 与 server.MaxActorRunes 保持一致（who 段上限）。
const maxActorRunes = 32

// sessionHeaders 是各 harness 的会话头（按优先级）。
//
// 顺序即优先级：更具体的会话 id 优先于笼统的 User-Agent。值只取前 8 个安全字符
// ——够区分会话，又不会把整条 UUID 塞进审计表。
var sessionHeaders = []struct {
	header string
	client string
}{
	{"x-dsh-session-id", "dsh"},
	{"x-opencode-session-id", "opencode"},
	{"x-magpie-session", "magpie"},
	{"mcp-session-id", "mcp"},
}

// knownClients 是 User-Agent 里可识别客户端 → 稳定短名的映射（按顺序匹配）。
//
// 只认"能确定是 agent 客户端"的 UA 片段；浏览器 UA 不在此列（浏览器调用 MCP 是
// 异常场景，宁可记成 agent 也不要把它猜成某个具体客户端）。
var knownClients = []struct {
	needle string
	name   string
}{
	{"opencode", "opencode"},
	{"dsh", "dsh"},
	{"magpie", "magpie"},
	{"zcode", "zcode"},
	{"claude", "claude"},
	{"cursor", "cursor"},
	{"codex", "codex"},
	{"vscode", "vscode"},
	{"python-httpx", "python"},
	{"python-requests", "python"},
	{"node-fetch", "node"},
	{"undici", "node"},
	{"curl", "curl"},
}

// DeriveActor 在**没有 X-InstrumentHub-Actor**时推导一个稳定 actor。
//
// 返回的串一定非空且符合 identity.go 的格式（最坏是 ActorDefault）。
func DeriveActor(r *http.Request) string {
	if r == nil {
		return ActorDefault
	}
	for _, item := range sessionHeaders {
		if raw := strings.TrimSpace(r.Header.Get(item.header)); raw != "" {
			return normalizeActor("agent-" + item.client + "-" + shortToken(raw, 8))
		}
	}
	ua := strings.ToLower(r.Header.Get("User-Agent"))
	for _, client := range knownClients {
		if strings.Contains(ua, client.needle) {
			return "agent-" + client.name
		}
	}
	return ActorDefault
}

// ActorSource 说明 actor 是怎么来的（写进每个工具结果，便于人类与 agent 判断）。
func ActorSource(actor string) string {
	if actor == "" || actor == ActorDefault {
		return "default"
	}
	if strings.HasPrefix(actor, "agent-") || strings.HasPrefix(actor, "mcp-") {
		return "derived"
	}
	return "header"
}

// shortToken 把任意值清洗成短的安全 token（只保留字母数字）。
func shortToken(raw string, limit int) string {
	var b strings.Builder
	n := 0
	for _, ch := range raw {
		if !(ch < unicode.MaxASCII && (unicode.IsLetter(ch) || unicode.IsDigit(ch))) {
			continue
		}
		b.WriteRune(ch)
		n++
		if n >= limit {
			break
		}
	}
	out := b.String()
	if out == "" {
		return "anon"
	}
	return out
}

// normalizeActor 按 identity.go 的白名单归一一个 actor（丢非法字符、压空白、截断）。
//
// 与 server.sanitizeActor 的区别：那边遇到非法输入**整条退回 local**（因为它是
// 别人的自报名字，静默改写更难排查）；这里是我们自己生成的推导值，丢掉非法字符
// 反而更贴近"这是哪个会话"。
func normalizeActor(raw string) string {
	s := strings.TrimSpace(raw)
	// 至多一个 `/`：多出来的当非法字符丢弃。
	slashSeen := false
	var b strings.Builder
	lastSpace := false
	for _, ch := range s {
		switch {
		case ch == '/':
			if slashSeen {
				continue
			}
			slashSeen = true
			b.WriteRune(ch)
			lastSpace = false
			continue
		case ch == ' ':
			if lastSpace {
				continue
			}
			lastSpace = true
			b.WriteRune(ch)
			continue
		case ch == '_' || ch == '-' || ch == '.':
			b.WriteRune(ch)
			lastSpace = false
			continue
		case unicode.IsLetter(ch) || unicode.IsDigit(ch):
			b.WriteRune(ch)
			lastSpace = false
			continue
		}
		// 其余（含冒号、控制字符）丢弃。
	}
	out := strings.TrimSpace(b.String())
	if out == "" {
		return ActorDefault
	}
	// 按 rune 截断到上限（绝不截出半个 UTF-8 字符）。
	count := 0
	for i := range out {
		count++
		if count > maxActorRunes {
			out = out[:i]
			break
		}
	}
	out = strings.TrimSpace(out)
	if out == "" || out == "/" {
		return ActorDefault
	}
	return out
}
