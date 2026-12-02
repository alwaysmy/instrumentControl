package server

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// 操作者身份（"我是谁"）的**唯一**归一化实现。
//
// 设计立场：身份是**归属（attribution），不是认证（authentication）**。
// 名字由使用者自己填写、随请求一起发来，服务端不校验也不据此放行任何操作
// （授权仍只看 Bearer 令牌/开放模式）。因此这里不做任何"拒绝请求"的语义，
// 只做**形态归一**：把任意输入收敛成可安全落进租约、事件与审计的字符串。
//
// 线上格式（wire format）只有两种：
//
//	<who>          本机操作者，例如 "张三"
//	<node>/<who>   远程中控转发时的形态，例如 "Lab-B/张三"
//
// 转发形态由 internal/hub/remote.go 的 actorHeader() 生成（node 取对端
// config.node_label），agent E 的 MCP 工具也按这个格式传。**不要改这个格式**。
const (
	// DefaultActor 是没有身份头、或输入不合法时的归属。
	//
	// 取 "local" 是**兼容性要求**：V2 之前所有浏览器请求都记成 local，
	// 保持默认值意味着没设置名字的人看到的占用记录与以前完全一致。
	DefaultActor = "local"
	// MaxActorRunes 是操作者名字（`<who>` 段）的最大长度（rune 数）。
	MaxActorRunes = 32
	// MaxActorNodeRunes 是转发形态里节点名（`<node>` 段）的最大长度。
	// 节点名来自对端 config.node_label，通常比人名长一点（"TS-ASTATION"）。
	MaxActorNodeRunes = 64
	// maxForwardedActorBytes 是整条身份的字节上限，沿用 actorOf 的历史行为
	// （`<node>/<who>` 允许比 32 长，但不能无限长——事件表不是垃圾桶）。
	maxForwardedActorBytes = 128
)

// sanitizeActor 把任意输入归一成合法的 actor 字符串。
//
// 规则（浏览器 identity.js 的 validate() 必须与之一致）：
//   - 去掉首尾空白；空串 → DefaultActor；
//   - 允许 Unicode 字母（含 CJK）、数字、空格、`_`、`-`、`.`；
//   - 连续空白压成一个半角空格（避免 "张  三" 与 "张 三" 被当成两个人）；
//   - 至多一个 `/` 作为 node/who 分隔；多于一个视为非法 → DefaultActor；
//   - 含控制字符或任何白名单外的字符 → 整条视为非法 → DefaultActor
//     （不"清洗后照用"：静默改写别人的名字比退回 local 更难排查）；
//   - `<node>/`（who 为空）→ who 取 DefaultActor，node 保留；
//   - 超长按 rune 边界截断（绝不截出半个 UTF-8 字符）。
func sanitizeActor(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return DefaultActor
	}
	if strings.Count(s, "/") > 1 {
		return DefaultActor
	}
	// 控制字符（含内嵌换行/制表）一律判非法，不做"当空白压掉"的清洗：
	// 静默改写别人的名字比退回 local 更难排查。
	for _, r := range s {
		if unicode.IsControl(r) {
			return DefaultActor
		}
	}
	nodePart, whoPart, forwarded := strings.Cut(s, "/")
	if !forwarded {
		// 没有 `/`：整条都是 who。strings.Cut 的 before 才是全串。
		who := normalizeActorPart(nodePart)
		if !validActorPart(who, MaxActorRunes) {
			return DefaultActor
		}
		return who
	}
	node := normalizeActorPart(nodePart)
	who := normalizeActorPart(whoPart)
	if node != "" && !validActorPart(node, MaxActorNodeRunes) {
		return DefaultActor
	}
	if who == "" {
		// `Lab-B/`：节点在、人没写。保留节点归属比丢掉整条信息有用，
		// 且与"没设名字就是 local"的默认语义一致。
		who = DefaultActor
	}
	if !validActorPart(who, MaxActorRunes) {
		return DefaultActor
	}
	if node == "" {
		return who
	}
	out := node + "/" + who
	if len(out) > maxForwardedActorBytes {
		out = truncateActorBytes(out, maxForwardedActorBytes)
	}
	return out
}

// splitActor 把（已归一或未归一的）actor 拆成 node 与 who。
//
// 没有 `/` 时 node 为空；`<node>/` 的 who 取 DefaultActor。
// 注意：本函数**不做**合法性判定，调用方应先经 sanitizeActor。
func splitActor(s string) (node, who string) {
	before, after, forwarded := strings.Cut(s, "/")
	if !forwarded {
		who = normalizeActorPart(before)
		if who == "" {
			who = DefaultActor
		}
		return "", who
	}
	node = normalizeActorPart(before)
	who = normalizeActorPart(after)
	if who == "" {
		who = DefaultActor
	}
	return node, who
}

// normalizeActorPart 压掉首尾空白并把连续空白收成一个空格。
func normalizeActorPart(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// validActorPart 判定一段（node 或 who）是否只含允许字符且长度合规。
func validActorPart(s string, maxRunes int) bool {
	if s == "" {
		return false
	}
	n := 0
	for _, r := range s {
		n++
		if n > maxRunes {
			return false
		}
		if !allowedActorRune(r) {
			return false
		}
	}
	return true
}

// allowedActorRune 是白名单：字母（含 CJK）/ 数字 / 空格 / `_` `-` `.`。
//
// 刻意不收 `/`（它是 node 分隔符）、控制字符、以及 `@ # $ %` 这类
// 在审计里容易被误读成命令或路径的符号。
func allowedActorRune(r rune) bool {
	switch r {
	case ' ', '_', '-', '.':
		return true
	}
	return unicode.IsLetter(r) || unicode.IsDigit(r)
}

// truncateActorBytes 按 UTF-8 字符边界把 s 截到不超过 max 字节。
func truncateActorBytes(s string, max int) string {
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return strings.TrimRight(s[:cut], " ")
}
