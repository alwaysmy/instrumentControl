package hub

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/alwaysmy/instrumentHub/internal/config"
	"github.com/alwaysmy/instrumentHub/internal/model"
	"github.com/alwaysmy/instrumentHub/internal/plugin"
	"github.com/alwaysmy/instrumentHub/internal/store"
)

type Runtime struct {
	// ID 是本中控内的唯一 id：本地设备就是配置里的 id（如 "sds824xhd"），
	// 远程设备是 "<remote_id>:<upstream_id>"（如 "astation:hp3458a"）。
	ID string
	// UpstreamID 是"来源中控里那台设备的 id"（本地设备与 ID 相同）。
	UpstreamID string
	// Origin 是 "local" 或 "remote"——决定状态怎么读、租约谁来管、要不要本地轮询。
	Origin string
	// ProviderID / ProviderLabel 是提供方身份（"local" 或远程源 id / 名字）。
	ProviderID    string
	ProviderLabel string
	// Badge 是 UI 上显示的来源徽标（可被用户编辑）。
	Badge string
	// Hierarchy 是来源层级链，本地视角在前、仪器所在节点在后
	// （如 ["本地", "TS-ASTATION"]），级联时自然累加。
	Hierarchy []string
	// Label / Badge / Online / Generation 可以在运行期被改（UI 改徽标、重新同步），
	// 所以它们由 metaMu 保护，读写一律走 metaSnapshot / mutateMeta。
	Label      string
	Plugin     plugin.Runtime
	Manifest   plugin.Manifest
	State      map[string]model.FieldState
	Generation int64
	// Online 表示插件进程真的起来了（设备可能仍不可达，那由 connection 字段表达）。
	Online bool
	// lock 只串行化**设备 I/O**（Execute / ReadState），不保护元数据。
	// 两者分开：Instruments() 每来一个请求就要读元数据，若共用一把锁，
	// 一次慢波形就会把所有列表请求一起卡住。
	lock   sync.Mutex
	metaMu sync.RWMutex
	// refreshInflight 表示该远程设备正有一次"缓存过期→实时刷新"在飞，
	// 防止并发的 State() 调用把对端打成轮询源。
	refreshInflight bool
}

// runtimeMeta 是 Runtime 的可变元数据快照。
type runtimeMeta struct {
	Label      string
	Badge      string
	Online     bool
	Generation int64
}

func (r *Runtime) metaSnapshot() runtimeMeta {
	r.metaMu.RLock()
	defer r.metaMu.RUnlock()
	return runtimeMeta{Label: r.Label, Badge: r.Badge, Online: r.Online, Generation: r.Generation}
}

func (r *Runtime) mutateMeta(fn func(*Runtime)) {
	r.metaMu.Lock()
	defer r.metaMu.Unlock()
	fn(r)
}

func (r *Runtime) bumpGeneration() {
	r.metaMu.Lock()
	r.Generation++
	r.metaMu.Unlock()
}

type Hub struct {
	cfg   config.Config
	store *store.Store
	// cfgPath 非空时，远程源与仪器元数据的运行期改动会写回配置文件。
	cfgPath string
	// cfgMu 保护 cfg 的**可变部分**（Remotes / Instruments）。
	//
	// 为什么要锁：V2 起配置可以运行期改（UI 上增删远程源、改徽标），而
	// RemotesStatus / 轮询 / 转发路径会并发读它。Go 的 slice 头被并发写读
	// 会撕裂，读到的可能是"旧长度 + 新指针"这种组合。
	cfgMu sync.RWMutex
	// rtMu 保护 runtimes：V2 起运行期可以热增删远程设备，不再是一张只读表。
	rtMu     sync.RWMutex
	runtimes map[string]*Runtime
	// remotes 是已接入的远程中控源（含 SSE 订阅的取消函数）。
	remoteMu sync.RWMutex
	remotes  map[string]*remoteHub
	leaseMu  sync.Mutex
	leases   map[string]model.Lease
	// epochs 按 (instrument, resource) 递增。租约记录取得时的 epoch，写操作校验
	// epoch 是否仍是当前值——这样"同一资源上又发了新租约"会让旧 fencing token
	// 立刻失效，堵住"旧 agent 迟到写入"的洞。
	epochs map[string]int64
	// revoked 记住被顶掉/释放的租约（短期），好把"token 失效"和"租约根本没发过"
	// 区分开——前者是 fencing_failed（要重取租约），后者是 lease_required。
	revoked map[string]model.Lease
	eventMu sync.Mutex
	subs    map[chan model.Event]struct{}
	bootID  string
	poller  *poller
	// runCtx 是 Hub 自己的**长生命周期**上下文，Close 时才取消。
	//
	// 远程源的 SSE 订阅必须挂在它上面（B1）：UpsertRemote/SyncRemote 是从
	// HTTP 请求里调进来的，用请求 ctx 派生子 goroutine 的上下文，请求一返回
	// 订阅就被取消——表现是"经 API 加的远程源收不到任何事件"，而重启后
	// （从配置启动、用 hub 自己的 ctx）一切正常，极难排查。
	runCtx    context.Context
	runCancel context.CancelFunc
}

type ExecuteRequest struct {
	Actor        string         `json:"actor"`
	Operation    string         `json:"operation"`
	Arguments    map[string]any `json:"arguments"`
	RequestID    string         `json:"request_id"`
	LeaseID      string         `json:"lease_id"`
	FencingToken string         `json:"fencing_token"`
	Confirm      bool           `json:"confirm"`
	Source       string         `json:"source"`
}

type LeaseRequest struct {
	Actor      string          `json:"actor"`
	Instrument string          `json:"instrument"`
	Resource   string          `json:"resource"`
	Mode       model.LeaseMode `json:"mode"`
	Purpose    string          `json:"purpose"`
	TTLSeconds int             `json:"ttl_seconds"`
	Metadata   map[string]any  `json:"metadata"`
	// Force 允许抢占别人的租约（人类强占路径）。被抢占方会收到 lease.preempted 事件，
	// 其 fencing token 立即失效——迟到的写命令会被 fencing 检查挡下。
	Force bool `json:"force,omitempty"`
}

func New(ctx context.Context, cfg config.Config, st *store.Store) (*Hub, error) {
	return NewWithRuntimes(ctx, cfg, st, nil)
}

// NewWithRuntimes 允许注入已构造好的运行时（测试替身 / 内置插件）。
// 注入的实例优先于 plugin.json 发现，未注入的仍按配置启动外部 worker。
func NewWithRuntimes(ctx context.Context, cfg config.Config, st *store.Store, injected map[string]plugin.Runtime) (*Hub, error) {
	state, err := st.LoadState(ctx)
	if err != nil {
		return nil, err
	}
	// 同一个库只能属于一个 hub（R1 的第二道闸）：data_dir 配置错会让多个
	// hub 打开同一个 SQLite 文件，运行期表现为"转发的写请求莫名 request_id
	// conflict"，几乎无法从外部定位。这里在启动时就明确拒绝。
	if err := st.BindIdentity(cfg.Listen); err != nil {
		return nil, err
	}
	runCtx, runCancel := context.WithCancel(context.WithoutCancel(ctx))
	h := &Hub{
		cfg: cfg, cfgPath: "", store: st, runtimes: make(map[string]*Runtime), leases: make(map[string]model.Lease),
		epochs: make(map[string]int64), revoked: make(map[string]model.Lease),
		subs: make(map[chan model.Event]struct{}), bootID: st.BootID(), remotes: make(map[string]*remoteHub),
		runCtx: runCtx, runCancel: runCancel,
	}
	manifests := make(map[string]plugin.Manifest)
	if cfg.PluginDir != "" {
		manifests, err = plugin.Discover(cfg.PluginDir)
		if err != nil {
			return nil, fmt.Errorf("discover plugins: %w", err)
		}
	}
	for _, inst := range cfg.Instruments {
		if !inst.Enabled {
			continue
		}
		var p plugin.Runtime
		var startErr error
		if injected != nil {
			if rt, ok := injected[inst.ID]; ok {
				p = rt
			}
		}
		if p == nil {
			if manifest, ok := manifests[inst.Plugin]; ok {
				p, startErr = plugin.StartWorker(manifest, cfg.PluginDir, plugin.WorkerConfig{
					ID: inst.ID, Label: inst.Label, Transport: inst.Transport, Options: inst.Options,
				})
			} else {
				switch inst.Plugin {
				case "fake-psu":
					p = plugin.NewFakePSU()
				default:
					return nil, fmt.Errorf("unknown plugin %q (no plugin.json under %s)", inst.Plugin, cfg.PluginDir)
				}
			}
		}
		// 一台设备连不上不能拖垮整个服务：离线/未上电/地址漂移都是常态。
		// 用"离线占位运行时"顶上，UI 照样能看到这台设备、能看它的能力表，
		// 只是状态字段全部 unknown 并带上原因。这是 AGENTS.md 记过的
		// "离线设备阻塞启动"那类缺陷的通用修法。
		if startErr != nil || p == nil {
			reason := "plugin did not start"
			if startErr != nil {
				reason = startErr.Error()
			}
			p = &offlineRuntime{manifest: offlineManifest(inst, manifests[inst.Plugin]), reason: reason}
		}
		rt := &Runtime{
			ID: inst.ID, UpstreamID: inst.ID, Origin: originLocal,
			ProviderID: "local", ProviderLabel: cfg.EffectiveNodeBadge(),
			Badge:     effectiveBadge(inst.Badge, cfg.EffectiveNodeBadge()),
			Hierarchy: []string{cfg.EffectiveNodeBadge()},
			Label:     inst.Label, Plugin: p, Manifest: p.Manifest(), State: state[inst.ID],
			Generation: 1, Online: startErr == nil && p != nil,
		}
		if rt.State == nil {
			rt.State = make(map[string]model.FieldState)
		}
		h.runtimes[inst.ID] = rt
	}
	// 空中控是合法状态：刚装好还没配任何仪器，用户要能从 Web UI 里配。
	// 之前这里直接报 "no enabled instruments" 让服务起不来，等于把配置入口也锁了。
	for _, rt := range h.snapshotRuntimes() {
		if err := h.refreshInitial(ctx, rt); err != nil {
			now := time.Now().UTC()
			rt.State["connection"] = model.FieldState{Value: err.Error(), Quality: model.QualityUnknown, Source: "system", ObservedAt: now, CommittedAt: now, FieldRevision: 1, ConnectionGeneration: "offline"}
			event, _ := h.store.Commit(ctx, store.StateChange{
				Instrument: rt.ID,
				Event:      model.Event{Type: "state.error", Instrument: rt.ID, Source: "system", Payload: map[string]any{"error": err.Error()}},
				Audit:      map[string]any{"actor": "system", "operation": "state.initialize", "ok": false},
			})
			if event.Seq != 0 {
				h.publish(event)
			}
		}
	}
	// 远程源挂在 hub 自己的 runCtx 上，而不是调用方的 ctx。
	if err := h.startRemotes(runCtx); err != nil {
		return nil, err
	}
	h.poller = newPoller(h)
	h.poller.Start(context.Background())
	// 事件/审计日志保留策略（B11）：启动时先裁一次，之后每小时一次。
	h.startEventPruner(runCtx)
	return h, nil
}

// SetConfigPath 告诉 Hub 配置文件在哪：运行期改远程源/仪器元数据时据此落盘。
// 空路径表示"只改内存、不持久化"（测试与纯内存场景）。
func (h *Hub) SetConfigPath(path string) { h.cfgPath = path }

// ConfigPath 返回当前配置文件路径（可能为空）。
func (h *Hub) ConfigPath() string { return h.cfgPath }

// snapshotRuntimes 返回运行时的稳定快照（按 id 排序），供遍历使用。
//
// 为什么要快照：V2 起 runtimes 可以热增删（接入/移除远程源），遍历时持有
// rtMu 再去调用设备会阻塞增删；先取指针再释放锁，语义上是"这一刻存在的设备"。
func (h *Hub) snapshotRuntimes() []*Runtime {
	h.rtMu.RLock()
	out := make([]*Runtime, 0, len(h.runtimes))
	for _, rt := range h.runtimes {
		out = append(out, rt)
	}
	h.rtMu.RUnlock()
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// runtime 按 id 取一台设备的运行时。
func (h *Hub) runtime(id string) (*Runtime, bool) {
	h.rtMu.RLock()
	defer h.rtMu.RUnlock()
	rt, ok := h.runtimes[id]
	return rt, ok
}

// putRuntime 登记/替换一台设备的运行时。
func (h *Hub) putRuntime(rt *Runtime) {
	h.rtMu.Lock()
	h.runtimes[rt.ID] = rt
	h.rtMu.Unlock()
}

// removeRuntimesWithPrefix 移除所有 id 以 prefix 开头的运行时（移除远程源时用）。
func (h *Hub) removeRuntimesWithPrefix(prefix string) []string {
	h.rtMu.Lock()
	defer h.rtMu.Unlock()
	var removed []string
	for id := range h.runtimes {
		if strings.HasPrefix(id, prefix) {
			removed = append(removed, id)
			delete(h.runtimes, id)
		}
	}
	sort.Strings(removed)
	return removed
}

// runtimesWithPrefix 列出 id 以 prefix 开头的运行时 id。
func (h *Hub) runtimesWithPrefix(prefix string) []string {
	h.rtMu.RLock()
	defer h.rtMu.RUnlock()
	var ids []string
	for id := range h.runtimes {
		if strings.HasPrefix(id, prefix) {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids
}

// removeRuntime 移除单台运行时并关闭其插件（远程运行时 Close 是空操作）。
func (h *Hub) removeRuntime(id string) {
	h.rtMu.Lock()
	rt, ok := h.runtimes[id]
	if ok {
		delete(h.runtimes, id)
	}
	h.rtMu.Unlock()
	if ok && rt.Plugin != nil {
		_ = rt.Plugin.Close()
	}
}

// configSnapshot 返回配置的**只读快照**。
//
// 切片要复制：只复制结构体的话，Remotes 的底层数组仍与写方共享，
// 调用方遍历时正好有人 append 就会读到半旧半新的元素。
func (h *Hub) configSnapshot() config.Config {
	h.cfgMu.RLock()
	defer h.cfgMu.RUnlock()
	cfg := h.cfg
	if cfg.Remotes != nil {
		cfg.Remotes = append([]config.RemoteHubConfig(nil), cfg.Remotes...)
		for i := range cfg.Remotes {
			if cfg.Remotes[i].Instruments != nil {
				cfg.Remotes[i].Instruments = append([]config.RemoteInstrumentPick(nil), cfg.Remotes[i].Instruments...)
			}
		}
	}
	if cfg.Instruments != nil {
		cfg.Instruments = append([]config.InstrumentConfig(nil), cfg.Instruments...)
	}
	return cfg
}

// mutateConfig 在写锁内修改配置并落盘。
//
// fn 返回错误时不落盘、不改动（先算出新值再赋值，而不是改到一半失败）。
func (h *Hub) mutateConfig(fn func(*config.Config) error) error {
	h.cfgMu.Lock()
	defer h.cfgMu.Unlock()
	if err := fn(&h.cfg); err != nil {
		return err
	}
	if h.cfgPath == "" {
		return nil
	}
	return config.Save(h.cfgPath, h.cfg)
}

// effectiveBadge 是"用户填了就用用户的，否则用默认"。
func effectiveBadge(explicit, fallback string) string {
	if strings.TrimSpace(explicit) != "" {
		return explicit
	}
	return fallback
}

// PollTargets 返回轮询配置（给 UI 与 agent 看）：本地轮询器 + 各远程源的当前目标。
func (h *Hub) PollTargets() []PollTarget {
	var out []PollTarget
	if h.poller != nil {
		out = append(out, h.poller.Targets()...)
	}
	for _, rh := range h.remoteList() {
		out = append(out, rh.pollTargets()...)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Instrument < out[j].Instrument })
	return out
}

// ConfigurePoll 打开/关闭某台设备的轮询并设置间隔。
//
// 远程设备的轮询**转发给远程中控**（由它真去读设备），本地不重复轮询——
// 否则同一台设备会被两个中控各读一遍，把设备压垮也把事件表灌满。
func (h *Hub) ConfigurePoll(instrument string, enabled bool, intervalMS int) (PollTarget, error) {
	if rh, upstream, ok := h.remoteFor(instrument); ok {
		return rh.configurePoll(instrument, upstream, enabled, intervalMS)
	}
	if h.poller == nil {
		return PollTarget{}, fmt.Errorf("poller is not running")
	}
	return h.poller.Configure(instrument, enabled, intervalMS)
}

func (h *Hub) BootID() string { return h.bootID }

func (h *Hub) EventsSince(ctx context.Context, seq int64, limit int) ([]model.Event, error) {
	return h.store.EventsSince(ctx, seq, limit)
}

// LatestEvents 返回**最新**的 n 条事件（按 seq 升序），供首次回放使用。
func (h *Hub) LatestEvents(ctx context.Context, n int) ([]model.Event, error) {
	return h.store.LatestEvents(ctx, n)
}

func (h *Hub) LatestSeq(ctx context.Context) (int64, error) {
	return h.store.LatestSeq(ctx)
}

func (h *Hub) Close() error {
	if h.poller != nil {
		h.poller.Stop()
	}
	// 先停远程订阅：否则关闭本地 SSE 订阅者后，转发 goroutine 还会往里写。
	h.stopAllRemotes()
	if h.runCancel != nil {
		h.runCancel()
	}
	h.eventMu.Lock()
	for ch := range h.subs {
		close(ch)
	}
	h.subs = make(map[chan model.Event]struct{})
	h.eventMu.Unlock()
	for _, rt := range h.snapshotRuntimes() {
		_ = rt.Plugin.Close()
	}
	return nil
}

func (h *Hub) refreshInitial(ctx context.Context, rt *Runtime) error {
	rt.lock.Lock()
	defer rt.lock.Unlock()
	fields, err := rt.Plugin.ReadState(ctx)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	for key, field := range fields {
		field.CommittedAt = now
		field.FieldRevision = rt.State[key].FieldRevision + 1
		rt.State[key] = field
	}
	event, err := h.store.Commit(ctx, store.StateChange{
		Instrument: rt.ID, Fields: fields,
		Event: model.Event{Type: "state.snapshot", Instrument: rt.ID, Source: "system", Payload: map[string]any{"reason": "startup"}},
		Audit: map[string]any{"actor": "system", "operation": "state.snapshot"},
	})
	if err != nil {
		return err
	}
	h.publish(event)
	return nil
}

// UICards 返回卡片布局（含默认值：没存过的设备按 medium 排在末尾）。
func (h *Hub) UICards(ctx context.Context) ([]store.UICard, error) {
	stored, err := h.store.LoadUICards(ctx)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool, len(stored))
	for _, c := range stored {
		seen[c.Instrument] = true
	}
	// 新接入的设备追加到末尾，尺寸取插件声明的默认档（有 medium 就 medium）。
	next := 0
	for _, c := range stored {
		if c.SortOrder >= next {
			next = c.SortOrder + 1000
		}
	}
	ids := make([]string, 0, len(stored))
	for _, rt := range h.snapshotRuntimes() {
		if !seen[rt.ID] {
			ids = append(ids, rt.ID)
		}
	}
	sort.Strings(ids)
	for _, id := range ids {
		rt, ok := h.runtime(id)
		if !ok {
			continue
		}
		stored = append(stored, store.UICard{
			Instrument: id, PreferredSize: defaultCardSize(rt.Manifest), SortOrder: next,
		})
		next += 1000
	}
	return stored, nil
}

// SaveUICards 整表保存卡片顺序与尺寸（拖放/切换尺寸后一次性落盘）。
func (h *Hub) SaveUICards(ctx context.Context, cards []store.UICard) error {
	for _, c := range cards {
		if _, ok := h.runtime(c.Instrument); !ok {
			return fmt.Errorf("unknown instrument %q", c.Instrument)
		}
		switch c.PreferredSize {
		case "small", "medium", "large":
		default:
			return fmt.Errorf("invalid card size %q for %s", c.PreferredSize, c.Instrument)
		}
	}
	return h.store.SaveUICardOrder(ctx, cards)
}

// defaultCardSize 选插件支持的最"合适"档：优先 medium，其次 large，最后 small。
func defaultCardSize(m plugin.Manifest) string {
	if card, ok := m.Cards["medium"]; ok && card.Supported {
		return "medium"
	}
	if card, ok := m.Cards["large"]; ok && card.Supported {
		return "large"
	}
	return "small"
}

func (h *Hub) Instruments() []map[string]any {
	out := make([]map[string]any, 0, 8)
	for _, rt := range h.snapshotRuntimes() {
		meta := rt.metaSnapshot()
		ops := make([]map[string]any, 0, len(rt.Manifest.Operations))
		for _, op := range rt.Manifest.Operations {
			ops = append(ops, map[string]any{
				"id": op.ID, "label": op.Label, "description": op.Description,
				"risk": op.Risk, "confirm": op.Confirm, "resources": op.Resources,
				"parameters": op.Parameters,
			})
		}
		hierarchy := rt.Hierarchy
		if hierarchy == nil {
			hierarchy = []string{}
		}
		out = append(out, map[string]any{
			"id": rt.ID, "label": meta.Label, "plugin": rt.Manifest.ID,
			"plugin_version": rt.Manifest.Version, "operations": ops,
			"generation": meta.Generation,
			// upstream_id 是"来源中控里那台设备的 id"：本地设备等于自己的 id，
			// 远程设备等于对端上的 id。调用方用它把本机路由 id 翻译回对端（B7）。
			"upstream_id": rt.UpstreamID,
			// 来源身份（V2 联邦）：UI 据此渲染徽标与按来源筛选。
			"origin":         rt.Origin,
			"provider_id":    rt.ProviderID,
			"provider_label": rt.ProviderLabel,
			"badge":          meta.Badge,
			"hierarchy":      hierarchy,
			// 完整能力表交给前端生成卡片与设置页：字段元数据、三档卡片、
			// 设置分组、耦合与轮询声明全在里面。插件是唯一真源。
			"fields":     rt.Manifest.Fields,
			"cards":      rt.Manifest.Cards,
			"settings":   rt.Manifest.Settings,
			"couplings":  rt.Manifest.Couplings,
			"poll":       rt.Manifest.Poll,
			"transports": rt.Manifest.Transports,
			"knowledge":  rt.Manifest.Knowledge,
			"online":     meta.Online,
			// reachable 与 online 是两件事（B6）：online 只说"插件进程起来了"，
			// 设备可能连不上（GPIB 不在、串口漂移、地址变了）。导入清单与卡片
			// 要用 reachable 才能显示真实的"在线/离线"。
			"reachable": instrumentReachable(rt),
		})
	}
	return out
}

func (h *Hub) State(instrument string) (map[string]model.FieldState, bool) {
	rt, ok := h.runtime(instrument)
	if !ok {
		return nil, false
	}
	// 远程设备：缓存可能落后于对端（别人在那边动了设备）。超过阈值就做一次
	// **有界**实时刷新；对端不可达则回退到缓存并标 stale——宁可给出"过期"的
	// 明确信号，也不要假装是当前值（B2）。
	if rt.Origin == originRemote {
		h.refreshRemoteStateIfStale(rt)
	}
	rt.lock.Lock()
	defer rt.lock.Unlock()
	out := make(map[string]model.FieldState, len(rt.State))
	for k, v := range rt.State {
		out[k] = v
	}
	return out, true
}

// instrumentReachable 判定设备是否真的可达（B6）。
//
// 判据只看 connection 字段：它存在、质量不是 unknown/stale、值为 "ok"。
// 不看其他字段——一台读数正常的设备也可能没有 connection 字段（如 fake-psu），
// 那种情况按"插件声明了它能跑"处理，属于可达。
func instrumentReachable(rt *Runtime) bool {
	rt.lock.Lock()
	conn, ok := rt.State["connection"]
	rt.lock.Unlock()
	if !ok {
		// 没有 connection 字段：插件不报连接状态（fake-psu 这类）。
		// 只要运行时被标记为在线，就认为可达——否则会把纯内存设备误判成离线。
		return rt.metaSnapshot().Online
	}
	if conn.Quality == model.QualityUnknown || conn.Quality == model.QualityStale {
		return false
	}
	text, _ := conn.Value.(string)
	return strings.EqualFold(strings.TrimSpace(text), "ok")
}

// refreshRemoteStateIfStale 在缓存过期时对远程做一次有界实时刷新。
//
// 三条纪律：
//  1. **有界**：单次刷新有超时，且同一台设备同时只允许一个刷新在飞
//     （refreshInflight）——UI 每收到一条事件就会调 State()，不设闸门会把
//     对端打成轮询源。
//  2. **失败不报错**：State() 的契约是"给我能看的字段"，对端不可达时回退
//     缓存并标 stale 比返回错误更有用（卡片仍能显示最后已知值 + 过期角标）。
//  3. **不改写 healthy 缓存**：只有在真的拿到数据时才覆盖，避免一次瞬时抖动
//     把好不容易读到的值清空。
func (h *Hub) refreshRemoteStateIfStale(rt *Runtime) {
	rh, upstream, ok := h.remoteFor(rt.ID)
	if !ok {
		return
	}
	if at, seen := rh.lastRefreshed(upstream); seen && time.Since(at) < stateCacheMaxAge {
		return
	}
	// 已经在刷了就别再排队：等这一轮的结果即可（下一次调用会看到新时间戳）。
	rt.metaMu.Lock()
	if rt.refreshInflight {
		rt.metaMu.Unlock()
		return
	}
	rt.refreshInflight = true
	rt.metaMu.Unlock()
	defer func() {
		rt.metaMu.Lock()
		rt.refreshInflight = false
		rt.metaMu.Unlock()
	}()

	ctx, cancel := context.WithTimeout(context.Background(), stateRefreshTimeout)
	defer cancel()
	fields, err := rt.Plugin.ReadState(ctx)
	if err != nil {
		// 对端不可达：把现有值标 stale（"这是最后已知值，不是当前值"）。
		now := time.Now().UTC()
		rt.lock.Lock()
		for key, field := range rt.State {
			if field.Quality == model.QualityStale {
				continue
			}
			field.Quality = model.QualityStale
			field.CommittedAt = now
			rt.State[key] = field
		}
		rt.lock.Unlock()
		return
	}
	now := time.Now().UTC()
	rt.lock.Lock()
	for key, field := range fields {
		field.CommittedAt = now
		field.FieldRevision = rt.State[key].FieldRevision + 1
		rt.State[key] = field
	}
	rt.lock.Unlock()
	rh.markRefreshed(upstream)
}

func (h *Hub) Execute(ctx context.Context, req ExecuteRequest) (model.OperationResult, error) {
	started := time.Now()
	rt, ok := h.runtime(req.OperationInstrument())
	if !ok {
		return model.OperationResult{}, fmt.Errorf("unknown instrument")
	}
	localOp := req.Operation
	if parts := strings.SplitN(req.Operation, ".", 2); len(parts) == 2 {
		localOp = parts[1]
	}
	op, ok := rt.Manifest.Operation(localOp)
	if !ok {
		return model.OperationResult{}, fmt.Errorf("unknown operation %q", req.Operation)
	}
	if req.Actor == "" {
		req.Actor = "anonymous"
	}
	if req.Source == "" {
		req.Source = "agent"
	}
	if op.Risk != "read_only" && req.RequestID == "" {
		return model.OperationResult{}, fmt.Errorf("request_id is required for write operations")
	}
	// 高频数据流（waveform / screenshot*）走独立路径：**不写表、不广播、不重读状态**。
	// 波形刷新一次要 1296~2400 个 float64，重读状态又是十几条 SCPI——把这些
	// 塞进事件表等于自己把 UI 和数据库压垮（WP2.1 根因）。
	if isStreamOperation(localOp, rt.Manifest) {
		return h.executeStream(ctx, rt, localOp, req, started)
	}
	rt.lock.Lock()
	defer rt.lock.Unlock()

	requestHash := payloadHash(req.Arguments)
	if req.RequestID != "" {
		if old, found, err := h.store.GetRequest(ctx, req.RequestID); err != nil {
			return model.OperationResult{}, err
		} else if found {
			if old.Actor != req.Actor || old.PayloadHash != requestHash {
				return model.OperationResult{}, fmt.Errorf("request_id conflict")
			}
			if old.State == "done" {
				return resultFromMap(old.Result), nil
			}
			if old.State == "outcome_unknown" {
				return model.OperationResult{}, fmt.Errorf("request_outcome_unknown")
			}
			return model.OperationResult{}, fmt.Errorf("request is already in progress")
		}
	}

	if op.Risk != "read_only" {
		if err := h.validateLeaseLocked(req.Actor, rt.ID, op.Resources, req.LeaseID, req.FencingToken); err != nil {
			return model.OperationResult{}, err
		}
	}
	if op.Confirm && !req.Confirm {
		return model.OperationResult{}, fmt.Errorf("confirm_required")
	}
	// HumanOnly 的操作（复位等）只能由人类在 UI 上发起：agent 一律拒绝，
	// 且不受 confirm 影响——确认标记不能把"仅人类"降级成"谁都能做"。
	if op.HumanOnly && req.Source != "human" {
		return model.OperationResult{}, fmt.Errorf("human_only: operation %q can only be executed by a human from the UI (source=human)", op.ID)
	}
	if err := validateArgs(op, req.Arguments); err != nil {
		return model.OperationResult{}, err
	}
	if req.RequestID != "" {
		_ = h.store.PutRequest(ctx, store.RequestRecord{RequestID: req.RequestID, Actor: req.Actor, PayloadHash: requestHash, State: "running", CreatedAt: time.Now().UTC()})
	}

	before := stateValues(rt.State)
	result, err := rt.Plugin.Execute(withExecuteMeta(ctx, rt, req), localOp, req.Arguments)
	if err != nil {
		if req.RequestID != "" {
			_ = h.store.PutRequest(ctx, store.RequestRecord{RequestID: req.RequestID, Actor: req.Actor, PayloadHash: requestHash, State: "outcome_unknown", Result: map[string]any{"error": err.Error()}, CreatedAt: time.Now().UTC()})
		}
		now := time.Now().UTC()
		stale := make(map[string]model.FieldState)
		for key, field := range rt.State {
			field.Quality = model.QualityStale
			field.Source = "system"
			field.CommittedAt = now
			rt.State[key] = field
			stale[key] = field
		}
		stale["connection"] = model.FieldState{Value: err.Error(), Quality: model.QualityUnknown, Source: "system", ObservedAt: now, CommittedAt: now, FieldRevision: rt.State["connection"].FieldRevision + 1, ConnectionGeneration: "worker-error"}
		rt.State["connection"] = stale["connection"]
		event, _ := h.store.Commit(ctx, store.StateChange{
			Instrument: rt.ID, Fields: stale,
			Event: model.Event{Type: "operation.failed", Instrument: rt.ID, Source: req.Source,
				Payload: map[string]any{
					"actor":     req.Actor,
					"operation": req.Operation, "label": op.Label, "error": err.Error(), "outcome_unknown": true,
					"summary": failureSummary(op.Label, err),
				}},
			Audit: map[string]any{"request_id": req.RequestID, "actor": req.Actor, "operation": req.Operation, "arguments": summarizePayload(req.Arguments), "ok": false},
		})
		if event.Seq != 0 {
			h.publish(event)
		}
		return model.OperationResult{}, fmt.Errorf("operation failed: %w", err)
	}
	fields, err := rt.Plugin.ReadState(ctx)
	if err != nil {
		return model.OperationResult{}, err
	}
	now := time.Now().UTC()
	changes := make([]string, 0)
	for key, field := range fields {
		old := rt.State[key]
		field.CommittedAt = now
		field.FieldRevision = old.FieldRevision + 1
		if !equalAny(old.Value, field.Value) {
			changes = append(changes, key)
		}
		rt.State[key] = field
	}
	// 本次没返回的字段要标 stale，不能让它带着旧值一直显示成"当前状态"。
	// 实测踩过：读数恢复正常后，上一轮写入的 reading_hint（"无可用读数"）仍留在
	// 状态里，UI 会同时显示有效读数和"无可用读数"，自相矛盾。
	for key, field := range rt.State {
		if _, ok := fields[key]; ok {
			continue
		}
		if field.Quality == model.QualityStale {
			continue
		}
		field.Quality = model.QualityStale
		field.CommittedAt = now
		rt.State[key] = field
		fields[key] = field
	}
	sort.Strings(changes)
	// 进事件表的结果必须裁剪：即使不是流操作，也可能带大数组（如读突发）。
	event, err := h.store.Commit(ctx, store.StateChange{
		Instrument: rt.ID, Fields: fields,
		Event: model.Event{Type: "operation.completed", Instrument: rt.ID, Source: req.Source,
			Payload: map[string]any{
				"actor":     req.Actor,
				"operation": req.Operation, "label": op.Label,
				"result": summarizePayload(result), "changes": changes,
				"summary": operationSummary(op.Label, changes),
			}},
		Audit: map[string]any{"request_id": req.RequestID, "actor": req.Actor, "operation": req.Operation, "arguments": summarizePayload(req.Arguments), "ok": true},
	})
	if err != nil {
		return model.OperationResult{}, err
	}
	h.publish(event)
	out := model.OperationResult{
		OK: true, Instrument: rt.ID, Operation: req.Operation, Source: req.Source,
		Result: result, StateBefore: before, StateAfter: stateValues(rt.State), Changes: changes,
		Seq: event.Seq, LatencyMS: time.Since(started).Milliseconds(), RequestID: req.RequestID,
	}
	if req.RequestID != "" {
		_ = h.store.PutRequest(ctx, store.RequestRecord{RequestID: req.RequestID, Actor: req.Actor, PayloadHash: payloadHash(req.Arguments), State: "done", Result: resultToMap(out), CreatedAt: time.Now().UTC()})
	}
	return out, nil
}

// executeStream 跑一次高频/大体积数据流操作（waveform / screenshot*）。
//
// 与普通操作的差别是刻意的：
//   - **不调用 ReadState**：波形一帧要重读十几个 SCPI 状态字段，代价远超波形本身；
//   - **不写 events / audit / requests**：流数据的消费者是画布，不是事件表；
//   - **不广播 SSE**：否则每个客户端每 500ms 收一条几十 KB 的帧。
//
// 仍然保留的：设备锁（同一台仪器不会被并发读）、租约校验（写类流操作）、
// confirm / human_only / 参数校验。护栏一条都不放松，只是不记流水。
func (h *Hub) executeStream(ctx context.Context, rt *Runtime, localOp string, req ExecuteRequest, started time.Time) (model.OperationResult, error) {
	op, ok := rt.Manifest.Operation(localOp)
	if !ok {
		return model.OperationResult{}, fmt.Errorf("unknown operation %q", req.Operation)
	}
	if op.Risk != "read_only" {
		if req.RequestID == "" {
			return model.OperationResult{}, fmt.Errorf("request_id is required for write operations")
		}
		if err := h.validateLeaseLocked(req.Actor, rt.ID, op.Resources, req.LeaseID, req.FencingToken); err != nil {
			return model.OperationResult{}, err
		}
	}
	if op.Confirm && !req.Confirm {
		return model.OperationResult{}, fmt.Errorf("confirm_required")
	}
	if op.HumanOnly && req.Source != "human" {
		return model.OperationResult{}, fmt.Errorf("human_only: operation %q can only be executed by a human from the UI (source=human)", op.ID)
	}
	if err := validateArgs(op, req.Arguments); err != nil {
		return model.OperationResult{}, err
	}
	rt.lock.Lock()
	result, err := rt.Plugin.Execute(withExecuteMeta(ctx, rt, req), localOp, req.Arguments)
	rt.lock.Unlock()
	if err != nil {
		// 流操作失败**要**留痕：这是异常，不是高频正常帧。
		event, _ := h.store.Commit(ctx, store.StateChange{
			Instrument: rt.ID,
			Event: model.Event{Type: "operation.failed", Instrument: rt.ID, Source: req.Source,
				Payload: map[string]any{
					"actor":     req.Actor,
					"operation": req.Operation, "label": op.Label, "error": err.Error(), "stream": true,
					"summary": failureSummary(op.Label, err),
				}},
			Audit: map[string]any{"request_id": req.RequestID, "actor": req.Actor, "operation": req.Operation, "ok": false},
		})
		if event.Seq != 0 {
			h.publish(event)
		}
		return model.OperationResult{}, fmt.Errorf("operation failed: %w", err)
	}
	return model.OperationResult{
		OK: true, Instrument: rt.ID, Operation: req.Operation, Source: req.Source,
		Result: result, LatencyMS: time.Since(started).Milliseconds(), RequestID: req.RequestID,
	}, nil
}

func (r ExecuteRequest) OperationInstrument() string {
	parts := strings.SplitN(r.Operation, ".", 2)
	if len(parts) == 2 {
		return parts[0]
	}
	return ""
}

func (h *Hub) Acquire(ctx context.Context, req LeaseRequest) (model.Lease, error) {
	if req.Actor == "" || req.Instrument == "" || req.Resource == "" {
		return model.Lease{}, fmt.Errorf("actor, instrument and resource are required")
	}
	if req.Mode == "" {
		req.Mode = model.LeaseExclusive
	}
	if req.Mode != model.LeaseObserve && req.Mode != model.LeaseShared && req.Mode != model.LeaseExclusive {
		return model.Lease{}, fmt.Errorf("invalid lease mode")
	}
	if req.TTLSeconds <= 0 {
		req.TTLSeconds = 300
	}
	if req.TTLSeconds > 3600 {
		return model.Lease{}, fmt.Errorf("ttl_seconds exceeds 3600")
	}
	rt, ok := h.runtime(req.Instrument)
	if !ok {
		return model.Lease{}, fmt.Errorf("unknown instrument")
	}
	if req.Metadata == nil {
		req.Metadata = make(map[string]any)
	}
	req.Metadata["ttl_seconds"] = req.TTLSeconds
	// 远程设备：租约由**真正持有设备的那一侧**发放，本机只做镜像与 fencing。
	// 转发失败必须 fail closed——绝不能"本地发一张租约然后照写不误"。
	if rt.Origin == originRemote {
		rh, _, ok := h.remoteFor(rt.ID)
		if !ok {
			return model.Lease{}, fmt.Errorf("remote %q is not connected", rt.ProviderID)
		}
		upstream, err := h.acquireRemote(ctx, rh, rt, req, req.Metadata)
		if err != nil {
			return model.Lease{}, err
		}
		lease := upstream
		lease.ID = rh.remoteID + ":" + upstream.ID
		lease.Instrument = rt.ID
		// 本地镜像的 owner 用**本机 actor**：远程那边记的是 "<本机节点>/<actor>"
		// （便于对方审计是谁透过谁来动的），但本地 fencing 比对的是本机 actor。
		lease.Owner = req.Actor
		// epoch / generation / fencing_token **原样保留对端的值**（R1）。
		//
		// 这张租约的授权来源是对端：对端按它自己库里的 epoch 校验 fencing。
		// 如果这里塞本地自增的 epoch，调用方拿到的对象就与对端对不上——拿去
		// 对端直连校验必然 fencing_failed，看起来像"转发坏了"，实际是本地
		// 凭空改写了别人的世代号。本地因此**不为远程设备维护 epoch**，
		// 校验时直接比对镜像里存的对端值（见 validateLeaseLocked）。
		h.leaseMu.Lock()
		h.expireLeasesLocked()
		h.leases[lease.ID] = lease
		rt.bumpGeneration()
		h.leaseMu.Unlock()
		h.commitLeaseEvent(ctx, "lease.acquired", lease, req.Actor, map[string]any{"remote": rh.remoteID, "summary": leaseSummary(string(lease.Mode), lease.Resource)})
		return lease, nil
	}
	h.leaseMu.Lock()
	defer h.leaseMu.Unlock()
	h.expireLeasesLocked()
	var superseded []model.Lease
	for id, lease := range h.leases {
		if lease.Instrument != req.Instrument || !resourcesConflict(lease.Resource, req.Resource, lease.Mode, req.Mode) {
			continue
		}
		if lease.Owner != req.Actor && !req.Force {
			return model.Lease{}, fmt.Errorf("resource_busy: held by %s (%s) until %s", lease.Owner, lease.Mode, lease.ExpiresAt.Format(time.RFC3339))
		}
		superseded = append(superseded, lease)
		delete(h.leases, id)
		h.revoked[id] = lease
	}
	now := time.Now().UTC()
	if len(superseded) > 0 {
		if rt := h.runtimeOrNil(req.Instrument); rt != nil {
			rt.bumpGeneration()
		}
	}
	rt.bumpGeneration()
	// 新租约要把它"覆盖到的所有 epoch 键"都推进：租在 instrument 上会覆盖该机所有
	// 通道租约，因此那些键也必须失效，否则被顶掉的通道租约 token 还能继续写。
	h.epochs[epochOf(req.Instrument, req.Resource)]++
	if req.Resource == "instrument" {
		for _, old := range superseded {
			h.epochs[epochOf(old.Instrument, old.Resource)]++
		}
	}
	epochKey := epochOf(req.Instrument, req.Resource)
	lease := model.Lease{
		ID: uuid.NewString(), Instrument: req.Instrument, Resource: req.Resource,
		Owner: req.Actor, Mode: req.Mode, Purpose: req.Purpose,
		CreatedAt: now, ExpiresAt: now.Add(time.Duration(req.TTLSeconds) * time.Second),
		FencingToken: uuid.NewString(), Generation: rt.metaSnapshot().Generation, Metadata: req.Metadata,
		Epoch: h.epochs[epochKey],
	}
	h.leases[lease.ID] = lease
	for _, old := range superseded {
		event, _ := h.store.Commit(ctx, store.StateChange{
			Instrument: old.Instrument,
			Event: model.Event{Type: "lease.preempted", Instrument: old.Instrument, Source: req.Actor,
				Payload: map[string]any{
					"lease_id": old.ID, "previous_owner": old.Owner, "new_lease_id": lease.ID,
					"forced":  old.Owner != req.Actor,
					"summary": fmt.Sprintf("租约被 %s 接管", req.Actor),
				}},
			Audit: map[string]any{"actor": req.Actor, "operation": "lease.preempted", "lease_id": old.ID, "previous_owner": old.Owner},
		})
		if event.Seq != 0 {
			h.publish(event)
		}
	}
	payload := leaseToMap(lease)
	payload["summary"] = leaseSummary(string(lease.Mode), lease.Resource)
	event, _ := h.store.Commit(ctx, store.StateChange{
		Instrument: req.Instrument,
		Event:      model.Event{Type: "lease.acquired", Instrument: req.Instrument, Source: req.Actor, Payload: payload},
		Audit:      map[string]any{"actor": req.Actor, "operation": "lease.acquired", "lease_id": lease.ID},
	})
	if event.Seq != 0 {
		h.publish(event)
	}
	return lease, nil
}

// runtimeOrNil 是不报错的取运行时（调用方已确认存在，或只需"有就顺带更新"）。
func (h *Hub) runtimeOrNil(id string) *Runtime {
	rt, _ := h.runtime(id)
	return rt
}

// commitLeaseEvent 为远程租约写一条本地事件（租约本身留在远程）。
func (h *Hub) commitLeaseEvent(ctx context.Context, eventType string, lease model.Lease, actor string, extra map[string]any) {
	payload := leaseToMap(lease)
	for key, value := range extra {
		payload[key] = value
	}
	event, _ := h.store.Commit(ctx, store.StateChange{
		Instrument: lease.Instrument,
		Event:      model.Event{Type: eventType, Instrument: lease.Instrument, Source: actor, Payload: payload},
		Audit:      map[string]any{"actor": actor, "operation": eventType, "lease_id": lease.ID},
	})
	if event.Seq != 0 {
		h.publish(event)
	}
}

func (h *Hub) Release(ctx context.Context, actor, leaseID, reason string) error {
	// 远程租约：先转发释放，**成功之后**才动本地镜像。顺序不能反——反过来
	// 一旦远程释放失败，本地已经"忘记"这张租约，设备就被别人拿走了而我们还以为在握。
	if rh, upstream, ok := h.remoteLeaseTarget(leaseID); ok {
		if err := h.releaseRemote(ctx, rh, actor, upstream, reason); err != nil {
			return err
		}
		h.leaseMu.Lock()
		lease, found := h.leases[leaseID]
		if found {
			delete(h.leases, leaseID)
			h.revoked[leaseID] = lease
		}
		h.leaseMu.Unlock()
		if found {
			if rt := h.runtimeOrNil(lease.Instrument); rt != nil {
				rt.bumpGeneration()
			}
			payload := map[string]any{"actor": actor, "lease_id": leaseID, "reason": reason, "summary": "释放租约", "remote": rh.remoteID}
			event, _ := h.store.Commit(ctx, store.StateChange{
				Instrument: lease.Instrument,
				Event:      model.Event{Type: "lease.released", Instrument: lease.Instrument, Source: actor, Payload: payload},
				Audit:      map[string]any{"actor": actor, "operation": "lease.released", "lease_id": leaseID, "reason": reason},
			})
			if event.Seq != 0 {
				h.publish(event)
			}
		}
		return nil
	}
	h.leaseMu.Lock()
	defer h.leaseMu.Unlock()
	lease, ok := h.leases[leaseID]
	if !ok {
		return fmt.Errorf("lease not found")
	}
	if lease.Owner != actor {
		return fmt.Errorf("lease belongs to another actor")
	}
	delete(h.leases, leaseID)
	h.revoked[leaseID] = lease
	if rt := h.runtimeOrNil(lease.Instrument); rt != nil {
		rt.bumpGeneration()
	}
	event, _ := h.store.Commit(ctx, store.StateChange{
		Instrument: lease.Instrument,
		Event: model.Event{Type: "lease.released", Instrument: lease.Instrument, Source: actor,
			Payload: map[string]any{"actor": actor, "lease_id": leaseID, "reason": reason, "summary": "释放租约"}},
		Audit: map[string]any{"actor": actor, "operation": "lease.released", "lease_id": leaseID, "reason": reason},
	})
	if event.Seq != 0 {
		h.publish(event)
	}
	h.pruneRevokedLocked()
	return nil
}

// remoteLeaseTarget 判定一个租约 id 是否属于某个远程源（`<remote_id>:<upstream_id>`）。
func (h *Hub) remoteLeaseTarget(leaseID string) (*remoteHub, string, bool) {
	idx := strings.Index(leaseID, ":")
	if idx <= 0 {
		return nil, "", false
	}
	rh, ok := h.remoteByID(leaseID[:idx])
	if !ok {
		return nil, "", false
	}
	return rh, leaseID[idx+1:], true
}

func (h *Hub) Heartbeat(actor, leaseID string) (model.Lease, error) {
	if rh, upstream, ok := h.remoteLeaseTarget(leaseID); ok {
		lease, err := h.heartbeatRemote(context.Background(), rh, actor, upstream)
		if err != nil {
			return model.Lease{}, err
		}
		h.leaseMu.Lock()
		if local, found := h.leases[leaseID]; found {
			local.ExpiresAt = lease.ExpiresAt
			h.leases[leaseID] = local
			lease = local
		}
		h.leaseMu.Unlock()
		return lease, nil
	}
	h.leaseMu.Lock()
	defer h.leaseMu.Unlock()
	h.expireLeasesLocked()
	lease, ok := h.leases[leaseID]
	if !ok {
		return model.Lease{}, fmt.Errorf("lease not found")
	}
	if lease.Owner != actor {
		return model.Lease{}, fmt.Errorf("lease belongs to another actor")
	}
	ttlSeconds := 300
	if raw, ok := lease.Metadata["ttl_seconds"]; ok {
		switch v := raw.(type) {
		case int:
			if v > 0 {
				ttlSeconds = v
			}
		case int64:
			if v > 0 {
				ttlSeconds = int(v)
			}
		case float64:
			if v > 0 {
				ttlSeconds = int(v)
			}
		}
	}
	lease.ExpiresAt = time.Now().UTC().Add(time.Duration(ttlSeconds) * time.Second)
	h.leases[leaseID] = lease
	return lease, nil
}

func (h *Hub) Leases() []model.Lease {
	h.leaseMu.Lock()
	h.expireLeasesLocked()
	out := make([]model.Lease, 0, len(h.leases))
	for _, lease := range h.leases {
		out = append(out, lease)
	}
	h.leaseMu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	// 远程租约以**远程中控为准**：本机镜像可能落后（别人在远程那边取/放了租约）。
	// 合并时按 id 去重，远程回来的覆盖本地镜像。
	for _, rh := range h.remoteList() {
		var resp struct {
			Leases []model.Lease `json:"leases"`
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err := rh.getJSON(ctx, "/v1/leases", &resp)
		cancel()
		if err != nil {
			continue
		}
		for _, lease := range resp.Leases {
			if !strings.HasPrefix(lease.Instrument, rh.remoteID+":") {
				lease.Instrument = rh.remoteID + ":" + lease.Instrument
			}
			lease.ID = rh.remoteID + ":" + lease.ID
			replaced := false
			for i := range out {
				if out[i].ID != lease.ID {
					continue
				}
				// 保留本地镜像里的 owner：远程那边记的是 "<本机节点>/<actor>"，
				// 直接覆盖会让 UI 上的归属与本地 fencing 的 actor 对不上。
				lease.Owner = out[i].Owner
				out[i] = lease
				replaced = true
				break
			}
			if !replaced {
				out = append(out, lease)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out
}

func (h *Hub) Subscribe() (<-chan model.Event, func()) {
	ch := make(chan model.Event, 64)
	h.eventMu.Lock()
	h.subs[ch] = struct{}{}
	h.eventMu.Unlock()
	return ch, func() {
		h.eventMu.Lock()
		if _, ok := h.subs[ch]; ok {
			delete(h.subs, ch)
			close(ch)
		}
		h.eventMu.Unlock()
	}
}

func (h *Hub) publish(event model.Event) {
	h.eventMu.Lock()
	defer h.eventMu.Unlock()
	for ch := range h.subs {
		select {
		case ch <- event:
		default:
			close(ch)
			delete(h.subs, ch)
		}
	}
}

func (h *Hub) validateLeaseLocked(actor, instrument string, resources []string, leaseID, token string) error {
	h.leaseMu.Lock()
	defer h.leaseMu.Unlock()
	h.expireLeasesLocked()
	lease, ok := h.leases[leaseID]
	if !ok {
		if _, wasRevoked := h.revoked[leaseID]; wasRevoked {
			return fmt.Errorf("fencing_failed: lease %s is no longer active (superseded, released or expired)", leaseID)
		}
		return fmt.Errorf("lease_required")
	}
	if lease.Owner != actor || lease.Instrument != instrument || lease.FencingToken != token {
		return fmt.Errorf("fencing_failed")
	}
	if lease.Mode != model.LeaseExclusive {
		return fmt.Errorf("exclusive_lease_required_for_write")
	}
	// epoch 校验：同一资源上又发了新租约（或发生了强占）时，旧 token 必须立刻失效。
	//
	// 远程设备的 epoch 属于**对端**：本地不维护那份计数（也不该改写它），
	// 所以这里跳过比对——授权由对端在它自己的库上判定，本地重复校验只会
	// 用一套无关的计数去否决一张合法租约（R1）。
	if rt := h.runtimeOrNil(lease.Instrument); rt == nil || rt.Origin != originRemote {
		if lease.Epoch != h.epochs[epochOf(lease.Instrument, lease.Resource)] {
			return fmt.Errorf("fencing_failed: lease has been superseded")
		}
	}
	for _, resource := range resources {
		if lease.Resource != "instrument" && lease.Resource != resource {
			return fmt.Errorf("lease_resource_mismatch")
		}
	}
	return nil
}

func (h *Hub) expireLeasesLocked() {
	now := time.Now()
	for id, lease := range h.leases {
		if now.After(lease.ExpiresAt) {
			delete(h.leases, id)
			h.revoked[id] = lease
			if rt := h.runtimeOrNil(lease.Instrument); rt != nil {
				rt.bumpGeneration()
			}
		}
	}
}

// pruneRevokedLocked 把 revoked 控制在有界大小：它只是给错误信息用的，不参与授权。
func (h *Hub) pruneRevokedLocked() {
	const keep = 256
	if len(h.revoked) <= keep {
		return
	}
	cutoff := time.Now().Add(-10 * time.Minute)
	for id, lease := range h.revoked {
		if len(h.revoked) <= keep {
			return
		}
		if lease.ExpiresAt.Before(cutoff) {
			delete(h.revoked, id)
		}
	}
}

func epochOf(instrument, resource string) string {
	return instrument + "/" + resource
}

func resourcesConflict(a, b string, modeA, modeB model.LeaseMode) bool {
	if a != b && a != "instrument" && b != "instrument" {
		return false
	}
	return modeA == model.LeaseExclusive || modeB == model.LeaseExclusive
}

// validateArgs 按 ParamSpec 校验入参。
//
// 枚举与范围必须在**下发设备之前**拦住：错值会变成真实 SCPI 命令发给仪器，
// 事后才发现只能靠错误队列捞回来。
func validateArgs(op plugin.Operation, args map[string]any) error {
	for key := range args {
		if _, ok := op.Parameters[key]; !ok {
			return fmt.Errorf("unknown argument %q", key)
		}
	}
	for key, spec := range op.Parameters {
		value, ok := args[key]
		if !ok {
			if spec.Required {
				return fmt.Errorf("missing argument %q", key)
			}
			continue
		}
		switch spec.Type {
		case "number":
			num, ok := toFloat(value)
			if !ok {
				return fmt.Errorf("%s must be a number", key)
			}
			if spec.Min != nil && num < *spec.Min {
				return fmt.Errorf("%s=%v below minimum %v", key, num, *spec.Min)
			}
			if spec.Max != nil && num > *spec.Max {
				return fmt.Errorf("%s=%v above maximum %v", key, num, *spec.Max)
			}
		case "boolean":
			if _, ok := value.(bool); !ok {
				return fmt.Errorf("%s must be a boolean", key)
			}
		case "string":
			if _, ok := value.(string); !ok {
				return fmt.Errorf("%s must be a string", key)
			}
		case "enum":
			text, ok := value.(string)
			if !ok {
				return fmt.Errorf("%s must be a string", key)
			}
			matched := false
			for _, opt := range spec.Options {
				if strings.EqualFold(opt, text) {
					matched = true
					break
				}
			}
			if !matched {
				return fmt.Errorf("%s=%q not in %v", key, text, spec.Options)
			}
		}
	}
	return nil
}

func toFloat(value any) (float64, bool) {
	switch v := value.(type) {
	case float64:
		return v, true
	case float32:
		return float64(v), true
	case int:
		return float64(v), true
	case int64:
		return float64(v), true
	case json.Number:
		f, err := v.Float64()
		return f, err == nil
	}
	return 0, false
}

func stateValues(state map[string]model.FieldState) map[string]any {
	out := make(map[string]any, len(state))
	for key, field := range state {
		out[key] = field.Value
	}
	return out
}

func equalAny(a, b any) bool {
	aj, _ := json.Marshal(a)
	bj, _ := json.Marshal(b)
	return string(aj) == string(bj)
}

func payloadHash(v any) string {
	data, _ := json.Marshal(v)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func leaseToMap(l model.Lease) map[string]any {
	data, _ := json.Marshal(l)
	var out map[string]any
	_ = json.Unmarshal(data, &out)
	return out
}

func resultFromMap(m map[string]any) model.OperationResult {
	data, _ := json.Marshal(m)
	var out model.OperationResult
	_ = json.Unmarshal(data, &out)
	return out
}

func resultToMap(r model.OperationResult) map[string]any {
	data, _ := json.Marshal(r)
	var out map[string]any
	_ = json.Unmarshal(data, &out)
	return out
}

// offlineRuntime 是"设备当前不可达"时的占位运行时。
//
// 它保留插件的能力表（UI 仍能展示这台设备支持什么、需要什么参数），
// 但任何状态读取与操作都明确返回不可用，绝不假装成功。
type offlineRuntime struct {
	manifest plugin.Manifest
	reason   string
}

func (o *offlineRuntime) Manifest() plugin.Manifest { return o.manifest }

func (o *offlineRuntime) ReadState(context.Context) (map[string]model.FieldState, error) {
	now := time.Now().UTC()
	fields := make(map[string]model.FieldState, 4)
	fields["connection"] = model.FieldState{
		Value: o.reason, Quality: model.QualityUnknown, Source: "system",
		ObservedAt: now, CommittedAt: now, FieldRevision: 1, ConnectionGeneration: "offline",
	}
	for _, field := range o.manifest.Fields {
		if field.Key == "connection" {
			continue
		}
		fields[field.Key] = model.FieldState{
			Value: nil, Quality: model.QualityUnknown, Source: "system",
			ObservedAt: now, CommittedAt: now, FieldRevision: 1, ConnectionGeneration: "offline",
		}
	}
	return fields, nil
}

func (o *offlineRuntime) Execute(context.Context, string, map[string]any) (map[string]any, error) {
	return nil, fmt.Errorf("instrument offline: %s", o.reason)
}

func (o *offlineRuntime) Close() error { return nil }

// offlineManifest 保留插件声明的能力表，只把版本/身份换成离线标记。
func offlineManifest(inst config.InstrumentConfig, manifest plugin.Manifest) plugin.Manifest {
	if manifest.ID == "" {
		manifest = plugin.Manifest{ID: inst.Plugin, Name: inst.Label, Version: "0.0.0", APIVersion: "1"}
	}
	if manifest.Name == "" {
		manifest.Name = inst.Label
	}
	if len(manifest.Fields) == 0 {
		manifest.Fields = []plugin.FieldSpec{
			{Key: "connection", Label: "连接", Type: "string", ReadOnly: true},
		}
	}
	return manifest
}
