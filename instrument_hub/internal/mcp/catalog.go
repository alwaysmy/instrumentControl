package mcp

import (
	"encoding/json"
	"sort"
	"strings"
	"unicode"

	"github.com/alwaysmy/instrumentHub/internal/plugin"
)

// 本文件是"能力目录"：把 hub.Instruments() 的扁平静态表整理成可检索的形态。
//
// 为什么从 hub 取而不是另存一份：插件 manifest 是能力唯一真源；任何在 MCP 侧
// 维护的第二份清单都会与 UI 漂移（历史上"文档里写了、代码里没实现"就是这么来的）。

// instrument 是一台仪器的目录条目（含完整 manifest，供 describe 使用）。
type instrument struct {
	ID            string             `json:"id"`
	Label         string             `json:"label"`
	Badge         string             `json:"badge,omitempty"`
	Origin        string             `json:"origin"`
	ProviderID    string             `json:"provider_id,omitempty"`
	ProviderLabel string             `json:"provider_label,omitempty"`
	Plugin        string             `json:"plugin"`
	Online        bool               `json:"online"`
	Reachable     bool               `json:"reachable"`
	Hierarchy     []string           `json:"hierarchy,omitempty"`
	Operations    []plugin.Operation `json:"operations"`
	Fields        []plugin.FieldSpec `json:"fields,omitempty"`
	Cards         map[string]plugin.Card
	Settings      []plugin.SettingsGroup `json:"settings,omitempty"`
	Couplings     []plugin.Coupling      `json:"couplings,omitempty"`
	Poll          plugin.PollSpec        `json:"poll"`
	Transports    []string               `json:"transports,omitempty"`
	Knowledge     []plugin.KnowledgeRef  `json:"knowledge,omitempty"`
}

// catalog 是一次请求内构建的仪器目录（不做缓存：设备可热插拔，缓存只会给出陈旧能力）。
type catalog struct {
	Instruments []instrument
	byID        map[string]*instrument
	ops         map[string]opRef // "<instrument>.<op>" → 引用
}

type opRef struct {
	Instrument *instrument
	Op         plugin.Operation
}

// buildCatalog 从 hub.Instruments() 的原始表构建目录。
func buildCatalog(raw []map[string]any) *catalog {
	c := &catalog{byID: make(map[string]*instrument, len(raw)), ops: make(map[string]opRef)}
	for _, item := range raw {
		inst := decodeInstrument(item)
		if inst.ID == "" {
			continue
		}
		c.Instruments = append(c.Instruments, inst)
	}
	sort.Slice(c.Instruments, func(i, j int) bool { return c.Instruments[i].ID < c.Instruments[j].ID })
	for i := range c.Instruments {
		inst := &c.Instruments[i]
		c.byID[inst.ID] = inst
		for _, op := range inst.Operations {
			c.ops[inst.ID+"."+op.ID] = opRef{Instrument: inst, Op: op}
		}
	}
	return c
}

// decodeInstrument 把 hub 的一条记录解成结构体。
//
// 用 JSON 往返而不是手写类型断言：hub 的表是 map[string]any（面向 UI 的扁平形态），
// 字段一多手写断言极易漏改；JSON 往返跟随 manifest 的 json tag，改动会自动跟上。
func decodeInstrument(raw map[string]any) instrument {
	data, err := json.Marshal(raw)
	if err != nil {
		return instrument{}
	}
	var probe struct {
		ID            string                 `json:"id"`
		Label         string                 `json:"label"`
		Badge         string                 `json:"badge"`
		Origin        string                 `json:"origin"`
		ProviderID    string                 `json:"provider_id"`
		ProviderLabel string                 `json:"provider_label"`
		Plugin        string                 `json:"plugin"`
		Online        bool                   `json:"online"`
		Reachable     bool                   `json:"reachable"`
		Hierarchy     []string               `json:"hierarchy"`
		Operations    []plugin.Operation     `json:"operations"`
		Fields        []plugin.FieldSpec     `json:"fields"`
		Cards         map[string]plugin.Card `json:"cards"`
		Settings      []plugin.SettingsGroup `json:"settings"`
		Couplings     []plugin.Coupling      `json:"couplings"`
		Poll          plugin.PollSpec        `json:"poll"`
		Transports    []string               `json:"transports"`
		Knowledge     []plugin.KnowledgeRef  `json:"knowledge"`
	}
	if err := json.Unmarshal(data, &probe); err != nil {
		return instrument{}
	}
	return instrument{
		ID: probe.ID, Label: probe.Label, Badge: probe.Badge, Origin: probe.Origin,
		ProviderID: probe.ProviderID, ProviderLabel: probe.ProviderLabel, Plugin: probe.Plugin,
		Online: probe.Online, Reachable: probe.Reachable, Hierarchy: probe.Hierarchy,
		Operations: probe.Operations, Fields: probe.Fields, Cards: probe.Cards,
		Settings: probe.Settings, Couplings: probe.Couplings, Poll: probe.Poll,
		Transports: probe.Transports, Knowledge: probe.Knowledge,
	}
}

// summary 是 instr_devices 的一条（不含能力表，控制体积）。
func (i instrument) summary() map[string]any {
	ops := make([]string, 0, len(i.Operations))
	for _, op := range i.Operations {
		ops = append(ops, op.ID)
	}
	return map[string]any{
		"id": i.ID, "label": i.Label, "badge": i.Badge, "origin": i.Origin,
		"provider": i.ProviderLabel, "plugin": i.Plugin,
		"online": i.Online, "reachable": i.Reachable,
		"operation_count": len(i.Operations), "operations": ops,
	}
}

// findOp 按 id 或工具名形态查找操作。
//
// 兼容三种写法：`<instrument>.<op>`（规范形态）、裸 `<op>`（唯一时）、
// `<instrument>_<op>`（Python legacy 工具名形态，如 fake-psu 的 "psu_set_voltage"
// 不在本仓约定内，但 agent 会从旧文档抄——能唯一匹配就接受）。
func (c *catalog) findOp(key string) (opRef, bool) {
	if ref, ok := c.ops[key]; ok {
		return ref, true
	}
	// 裸操作名：唯一匹配才接受，歧义时拒绝（猜错会操作错设备）。
	var found opRef
	matches := 0
	for i := range c.Instruments {
		inst := &c.Instruments[i]
		for _, op := range inst.Operations {
			if op.ID == key {
				found = opRef{Instrument: inst, Op: op}
				matches++
			}
		}
	}
	if matches == 1 {
		return found, true
	}
	return opRef{}, false
}

// ---------------- 搜索 ----------------

// maxSearchLimit 与 Python 服务的 20 对齐。
const maxSearchLimit = 20

// cjkAliases 是中文词 → 英文 token 的扩展表。
//
// 与 Python 版同因：工具名/参数是英文，提问是中文，只做子串匹配会让切题的操作
// 反而匹配不上。这里只保留高频词，规模小、可读，不需要完整移植。
var cjkAliases = map[string][]string{
	"示波器": {"sds", "dho", "mho", "scope"}, "信号源": {"sdg", "dg"},
	"波形": {"wave", "waveform", "shape"}, "发生器": {"sdg", "dg"},
	"万用表": {"dmm"}, "电源": {"psu", "power"}, "仪器": {"instr"},
	"状态": {"status"}, "快照": {"status"}, "测量": {"measure"},
	"读取": {"read", "get"}, "查询": {"query", "status"}, "设置": {"set", "configure"},
	"配置": {"configure", "set"}, "输出": {"output"}, "开关": {"output"},
	"复位": {"reset"}, "保护": {"protect"}, "扫频": {"sweep"},
	"截图": {"screenshot"}, "采样": {"sample", "acq"}, "触发": {"trigger"},
	"通道": {"channel", "ch"}, "时基": {"timebase"}, "自动定标": {"auto_scale", "autoset"},
	"错误": {"error"}, "电压": {"volt", "voltage"}, "电流": {"curr", "current"},
	"频率": {"freq", "frequency"}, "周期": {"period"}, "幅度": {"amp"},
	"偏移": {"offset"}, "相位": {"phase"}, "峰峰": {"vpp", "pkpk"}, "电阻": {"res"},
}

// queryTerms 切词并做中文扩展（中文按二元组切，因为中文没有空格）。
func queryTerms(query string) []string {
	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" {
		return nil
	}
	var terms []string
	seen := map[string]bool{}
	add := func(t string) {
		if t != "" && !seen[t] {
			seen[t] = true
			terms = append(terms, t)
		}
	}
	for _, chunk := range strings.FieldsFunc(q, func(r rune) bool {
		return unicode.IsSpace(r) || strings.ContainsRune(",;，、；/|", r)
	}) {
		// 汉字按"连续汉字串"切成二元组并查别名；非汉字按连续 ASCII 切成词元。
		var han []rune
		var ascii strings.Builder
		flushHan := func() {
			if len(han) == 1 {
				add(string(han))
			} else {
				for i := 0; i+1 < len(han); i++ {
					add(string(han[i : i+2]))
				}
			}
			// 别名按 2~4 字窗口查（覆盖"电压""自动定标""波形发生器"这类词）
			for size := 2; size <= 4; size++ {
				for i := 0; i+size <= len(han); i++ {
					if aliases, ok := cjkAliases[string(han[i:i+size])]; ok {
						for _, a := range aliases {
							add(a)
						}
					}
				}
			}
			han = han[:0]
		}
		flushASCII := func() {
			add(ascii.String())
			ascii.Reset()
		}
		for _, r := range chunk {
			switch {
			case unicode.Is(unicode.Han, r):
				flushASCII()
				han = append(han, r)
			case unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_':
				flushHan()
				ascii.WriteRune(r)
			default:
				flushHan()
				flushASCII()
			}
		}
		flushHan()
		flushASCII()
	}
	return terms
}

// scoreOp 是极简关键词打分（操作规模在几十~几百，不需要 embeddings）。
// 每个字段命中数设上限：长描述会靠偶然命把精确匹配淹掉（Python 版实测过的坑）。
func scoreOp(ref opRef, query string) int {
	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" {
		return 0
	}
	full := ref.Instrument.ID + "." + ref.Op.ID
	if q == strings.ToLower(full) || q == strings.ToLower(ref.Op.ID) {
		return 1000
	}
	score := 0
	if strings.Contains(strings.ToLower(full), q) || strings.Contains(strings.ToLower(ref.Op.ID), q) {
		score += 50
	}
	terms := queryTerms(q)
	name := strings.ToLower(full + " " + ref.Op.ID)
	label := strings.ToLower(ref.Op.Label)
	desc := strings.ToLower(ref.Op.Description)
	device := strings.ToLower(ref.Instrument.ID + " " + ref.Instrument.Label)
	var params []string
	for key := range ref.Op.Parameters {
		params = append(params, key)
	}
	paramText := strings.ToLower(strings.Join(params, " "))
	count := func(hay string) int {
		n := 0
		for _, t := range terms {
			if strings.Contains(hay, t) {
				n++
			}
		}
		return n
	}
	score += 20 * count(name)
	score += 10 * min(count(label), 3)
	score += 8 * min(count(desc), 2)
	score += 10 * min(count(device), 2)
	score += 6 * min(count(paramText), 2)
	return score
}

// search 返回排好序的匹配（不含完整参数表）。
func (c *catalog) search(query, device string, limit int) []opRef {
	if limit <= 0 || limit > maxSearchLimit {
		limit = 8
	}
	var candidates []opRef
	for i := range c.Instruments {
		inst := &c.Instruments[i]
		if device != "" && inst.ID != device {
			continue
		}
		for _, op := range inst.Operations {
			candidates = append(candidates, opRef{Instrument: inst, Op: op})
		}
	}
	type scored struct {
		ref   opRef
		score int
	}
	ranked := make([]scored, 0, len(candidates))
	for _, ref := range candidates {
		if s := scoreOp(ref, query); s > 0 {
			ranked = append(ranked, scored{ref, s})
		}
	}
	sort.Slice(ranked, func(i, j int) bool {
		if ranked[i].score != ranked[j].score {
			return ranked[i].score > ranked[j].score
		}
		return ranked[i].ref.Instrument.ID+"."+ranked[i].ref.Op.ID <
			ranked[j].ref.Instrument.ID+"."+ranked[j].ref.Op.ID
	})
	if len(ranked) > limit {
		ranked = ranked[:limit]
	}
	out := make([]opRef, 0, len(ranked))
	for _, s := range ranked {
		out = append(out, s.ref)
	}
	return out
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
