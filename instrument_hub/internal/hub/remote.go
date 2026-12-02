package hub

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/alwaysmy/instrumentHub/internal/config"
	"github.com/alwaysmy/instrumentHub/internal/model"
	"github.com/alwaysmy/instrumentHub/internal/plugin"
	"github.com/alwaysmy/instrumentHub/internal/store"
)

// 本文件是 V2「对等中控联邦」的落点：把另一个正在运行的 InstrumentHub 当作
// 一个**内置的仪器提供方**接入，勾选导入的设备被实例化成与本地插件同级的
// Runtime（`<remote_id>:<upstream_id>`）。
//
// 为什么不做成整站反向代理（旧 internal/remote 的做法）：
//
//	整站代理下本机没有自己的仪器、不能同时挂多个远程源、也无法级联（A→B→C）。
//	而"仪器接在谁身上"是物理事实，一台中控完全可能既有本地设备、又借别人的，
//	所以 V2 把它建模成"多了一个提供方"，而不是"换了个身份"。
//
// 三条纪律（改之前先看）：
//  1. **租约必须留在真正持有设备的那一侧**。本机只做镜像（用于本地 fencing 与
//     冲突提示），转发失败一律 fail closed——绝不"先写再说"。
//  2. **只由一个中控轮询**：远程设备的轮询转发给远程，本地不重复读，否则同一台
//     设备被两边各读一遍（AGENTS.md 铁律 17 那类串台/压力的来源）。
//  3. **高频流不进事件表**：远程 SSE 转发的只是控制事件；波形走同步调用。

const (
	originLocal  = "local"
	originRemote = "remote"
)

// RemoteDiscovery 是一次远程中控探测的结果。
type RemoteDiscovery struct {
	OK          bool                   `json:"ok"`
	URL         string                 `json:"url"`
	NodeLabel   string                 `json:"node_label,omitempty"`
	Badge       string                 `json:"badge,omitempty"`
	Version     string                 `json:"version,omitempty"`
	BootID      string                 `json:"boot_id,omitempty"`
	Instruments []DiscoveredInstrument `json:"instruments"`
	Error       string                 `json:"error,omitempty"`
}

// DiscoveredInstrument 是远程中控上一台可导入的设备（含完整能力表与来源层级）。
//
// 字段名用 upstream_id 而不是 id：这条记录是"对端那台设备"，本机接入后它会被
// 重命名为 `<remote_id>:<upstream_id>`，两个 id 必须能区分开。
type DiscoveredInstrument struct {
	UpstreamID    string `json:"upstream_id"`
	Label         string `json:"label"`
	Plugin        string `json:"plugin"`
	PluginVersion string `json:"plugin_version"`
	Online        bool   `json:"online"`
	// Reachable 与 Online 不是一回事（B6）：Online 只说"插件进程起来了"，
	// 设备本身可能连不上（GPIB 不在 / 串口漂移 / 地址变了）。
	Reachable bool   `json:"reachable"`
	Origin    string `json:"origin"`
	Badge     string `json:"badge"`
	// Hierarchy 是**上游**给出的来源链（如 ["TS-ASTATION"] 或 ["Lab-B","TS-ASTATION"]）。
	// 原样保留：级联接入时用户要能看到完整的 `Lab-B / TS-ASTATION` 路径。
	Hierarchy []string        `json:"hierarchy,omitempty"`
	Manifest  plugin.Manifest `json:"manifest"`
}

// remoteHub 是一个已接入的远程中控源。
type remoteHub struct {
	hub      *Hub
	cfg      config.RemoteHubConfig
	baseURL  string
	remoteID string
	label    string
	badge    string

	client *http.Client
	// ctx/cancel 是远程源的**生命周期**：removeRemote / hub 关闭时取消。
	ctx    context.Context
	cancel context.CancelFunc
	// streamCtx/streamCancel 只管事件流这一条连接，断了可以重建（R2 回补
	// 依赖"重连"这个动作）。与生命周期分开，才能在不拆掉远程源的前提下
	// 模拟/处理一次断线。
	streamMu     sync.Mutex
	streamCtx    context.Context
	streamCancel context.CancelFunc

	pollMu sync.Mutex
	polls  map[string]PollTarget

	// refreshMu 保护下面的防抖状态。
	//
	// 为什么要防抖：远程事件是"每条操作一条"，一次批采/一次面板点击可能连发
	// 十几条；每条都去 ReadState 等于把对端当轮询源打。200ms 窗口把一串事件
	// 收敛成一次刷新，UI 看到的延迟仍在人眼可接受范围。
	refreshMu     sync.Mutex
	refreshTimers map[string]*time.Timer
	// refreshedAt 记录每台设备最近一次**成功**刷新缓存的时间（本地时钟）。
	refreshedAt map[string]time.Time

	// eventMu 保护事件入库的游标与去重集合（R2）。
	eventMu sync.Mutex
	// lastUpstreamSeq 是"已经处理到对端哪一条事件"，重连时据此回补。
	lastUpstreamSeq int64
	// lastUpstreamBoot 是对端上一次事件流的 boot_id；变了说明对端重启过，
	// 它的 seq 空间重新开始，不能直接续读。
	lastUpstreamBoot string
	// seenEventIDs 是已入库的上游 event_id（有界），重连重放时据此去重。
	seenEventIDs map[string]struct{}
}

// stateRefreshDebounce 是远程事件触发状态刷新的合并窗口。
const stateRefreshDebounce = 200 * time.Millisecond

// stateCacheMaxAge 是 State() 愿意直接相信缓存的最长时间。
// 超过它就对远程做一次有界实时刷新——UI 每次收到事件都会重读状态，
// 缓存过旧会让它一直显示过期值（B2）。
const stateCacheMaxAge = 2 * time.Second

// stateRefreshTimeout 是单次远程状态刷新的超时上限。
// 宁可回退到缓存并标 stale，也不能让一个挂死的对端把 State() 拖住。
const stateRefreshTimeout = 2 * time.Second

// DiscoverRemote 探测一个远程中控：先 /health 确认可达，再拉 /v1/instruments
// 拿到每台设备的完整能力表。任何一步失败都返回带 Error 的结果（不返回 error），
// 因为"探测不到"本身就是用户要看的答案，不是调用失败。
func DiscoverRemote(ctx context.Context, rawURL, token string, insecure bool) (RemoteDiscovery, error) {
	base, err := config.NormalizeBaseURL(rawURL)
	if err != nil {
		return RemoteDiscovery{}, err
	}
	out := RemoteDiscovery{URL: base, Instruments: []DiscoveredInstrument{}}
	client := newRemoteClient(insecure)

	var health struct {
		OK        bool   `json:"ok"`
		Service   string `json:"service"`
		Version   string `json:"version"`
		BootID    string `json:"boot_id"`
		NodeLabel string `json:"node_label"`
		Badge     string `json:"badge"`
	}
	if err := remoteGetJSON(ctx, client, base+"/health", token, &health); err != nil {
		out.Error = err.Error()
		return out, nil
	}
	out.NodeLabel = health.NodeLabel
	out.Badge = health.Badge
	out.Version = health.Version
	out.BootID = health.BootID

	var listing struct {
		Instruments []map[string]any `json:"instruments"`
	}
	if err := remoteGetJSON(ctx, client, base+"/v1/instruments", token, &listing); err != nil {
		out.Error = err.Error()
		return out, nil
	}
	// 探测结果的层级要**翻译成本机视角**（B8），规则与挂载时完全一致：
	// 上游报的链里，第一段若是"上游自己"就换成本机给这个远程源起的名字，
	// 再在末尾补上对端自己——这样勾选表里直管与级联设备都显示完整的
	// `台架C → 台架B`，环也更容易被看出来。
	//
	// 这里的 remoteLabel 用对端自报的节点名（探测阶段还不知道用户会给这个
	// 远程源起什么名字）；挂载后会按用户填的 label 再算一次。
	peerLabel := health.NodeLabel
	if strings.TrimSpace(peerLabel) == "" {
		peerLabel = base
	}
	for _, raw := range listing.Instruments {
		inst := discoveredFromMap(raw)
		if inst.UpstreamID == "" {
			continue
		}
		inst.Hierarchy = buildHierarchy(inst.Hierarchy, health.NodeLabel, peerLabel)
		out.Instruments = append(out.Instruments, inst)
	}
	sort.Slice(out.Instruments, func(i, j int) bool {
		return out.Instruments[i].UpstreamID < out.Instruments[j].UpstreamID
	})
	out.OK = true
	return out, nil
}

// discoveredFromMap 把 /v1/instruments 的一条记录解回结构体 + Manifest。
func discoveredFromMap(raw map[string]any) DiscoveredInstrument {
	data, err := json.Marshal(raw)
	if err != nil {
		return DiscoveredInstrument{}
	}
	var probe struct {
		ID            string                 `json:"id"`
		Label         string                 `json:"label"`
		Plugin        string                 `json:"plugin"`
		PluginVersion string                 `json:"plugin_version"`
		Online        bool                   `json:"online"`
		Reachable     bool                   `json:"reachable"`
		Origin        string                 `json:"origin"`
		Badge         string                 `json:"badge"`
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
		return DiscoveredInstrument{}
	}
	manifest := plugin.Manifest{
		ID: probe.Plugin, Name: probe.Label, Version: probe.PluginVersion,
		APIVersion: "1", Transports: probe.Transports,
		Operations: probe.Operations, Fields: probe.Fields,
		Couplings: probe.Couplings, Cards: probe.Cards,
		Settings: probe.Settings, Poll: probe.Poll, Knowledge: probe.Knowledge,
	}
	if manifest.Version == "" {
		manifest.Version = "0.0.0"
	}
	return DiscoveredInstrument{
		UpstreamID: probe.ID, Label: probe.Label, Plugin: probe.Plugin,
		PluginVersion: probe.PluginVersion, Online: probe.Online,
		Reachable: probe.Reachable,
		Origin:    probe.Origin, Badge: probe.Badge, Hierarchy: probe.Hierarchy,
		Manifest: manifest,
	}
}

// remoteInstrumentRuntime 把一台远程设备伪装成本地 plugin.Runtime。
//
// 它只做转发：状态读远程、操作写远程、错误原样回传。任何"本地缓存当真相"
// 的做法都会让两台中控的状态漂移，所以缓存只用于展示，不用于判定。
type remoteInstrumentRuntime struct {
	rh         *remoteHub
	upstreamID string
	manifest   plugin.Manifest

	mu    sync.Mutex
	state map[string]model.FieldState
	// pending 是刚由 Execute 的 state_after 带回的状态，下一次 ReadState 直接消费，
	// 省掉一次往返（写操作本来就已经拿到最新状态了）。
	pending map[string]model.FieldState
}

func (r *remoteInstrumentRuntime) Manifest() plugin.Manifest { return r.manifest }

func (r *remoteInstrumentRuntime) ReadState(ctx context.Context) (map[string]model.FieldState, error) {
	r.mu.Lock()
	if r.pending != nil {
		state := r.pending
		r.pending = nil
		r.state = state
		r.mu.Unlock()
		return cloneState(state), nil
	}
	r.mu.Unlock()

	var resp struct {
		State map[string]model.FieldState `json:"state"`
	}
	if err := remoteGetJSON(ctx, r.rh.client, r.rh.stateURL(r.upstreamID), r.rh.cfg.Token, &resp); err != nil {
		return nil, err
	}
	r.mu.Lock()
	r.state = resp.State
	r.mu.Unlock()
	return cloneState(resp.State), nil
}

func (r *remoteInstrumentRuntime) Execute(ctx context.Context, op string, args map[string]any) (map[string]any, error) {
	meta, _ := executeMetaFrom(ctx)
	body := map[string]any{
		"arguments":  args,
		"request_id": meta.RequestID,
		"confirm":    meta.Confirm,
		"source":     meta.Source,
	}
	if meta.FencingToken != "" {
		body["fencing_token"] = meta.FencingToken
	}
	if meta.LeaseID != "" {
		body["lease_id"] = strings.TrimPrefix(meta.LeaseID, r.rh.remoteID+":")
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	url := fmt.Sprintf("%s/v1/instruments/%s/operations/%s", r.rh.baseURL, urlPathEscape(r.upstreamID), urlPathEscape(op))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	setRemoteAuth(req, r.rh.cfg.Token)
	// 让远程中控看到真实的调用者（"<本机节点名>/<actor>"），而不是一个笼统的 local。
	req.Header.Set("X-InstrumentHub-Actor", r.rh.actorHeader(meta.Actor))
	resp, err := r.rh.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("remote %s unreachable: %w", r.rh.remoteID, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("remote %s: %s", r.rh.remoteID, remoteError(data, resp.StatusCode))
	}
	var result model.OperationResult
	if err := json.Unmarshal(data, &result); err != nil {
		return nil, fmt.Errorf("remote %s: decode result: %w", r.rh.remoteID, err)
	}
	if result.StateAfter != nil {
		r.mu.Lock()
		r.pending = valuesToState(result.StateAfter)
		r.mu.Unlock()
	}
	return result.Result, nil
}

func (r *remoteInstrumentRuntime) Close() error { return nil }

// remoteError 把远程的结构化错误取出来，取不到就用状态码。
func remoteError(data []byte, status int) string {
	var body struct {
		Error     string `json:"error"`
		ErrorType string `json:"error_type"`
	}
	if err := json.Unmarshal(data, &body); err == nil && body.Error != "" {
		return body.Error
	}
	text := strings.TrimSpace(string(data))
	if len(text) > 200 {
		text = text[:200]
	}
	if text == "" {
		return fmt.Sprintf("HTTP %d", status)
	}
	return fmt.Sprintf("HTTP %d: %s", status, text)
}

func newRemoteClient(insecure bool) *http.Client {
	tr := &http.Transport{
		Proxy:                 nil, // 仪器网段通常直连，不走系统代理
		MaxIdleConns:          16,
		IdleConnTimeout:       60 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
		TLSClientConfig:       &tls.Config{InsecureSkipVerify: insecure}, //nolint:gosec // 由配置显式开启
	}
	return &http.Client{Transport: tr}
}

func remoteGetJSON(ctx context.Context, client *http.Client, url, token string, out any) error {
	callCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(callCtx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	setRemoteAuth(req, token)
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s", remoteError(data, resp.StatusCode))
	}
	return json.Unmarshal(data, out)
}

// postJSON 发一个 JSON 请求并把响应解到 out（out 可为 nil）。
func (r *remoteHub) postJSON(ctx context.Context, path string, body any, out any) error {
	payload, err := json.Marshal(body)
	if err != nil {
		return err
	}
	callCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(callCtx, http.MethodPost, r.baseURL+path, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	setRemoteAuth(req, r.cfg.Token)
	resp, err := r.client.Do(req)
	if err != nil {
		return fmt.Errorf("remote %s unreachable: %w", r.remoteID, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s", remoteError(data, resp.StatusCode))
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(data, out)
}

func (r *remoteHub) getJSON(ctx context.Context, path string, out any) error {
	return remoteGetJSON(ctx, r.client, r.baseURL+path, r.cfg.Token, out)
}

func (r *remoteHub) stateURL(upstreamID string) string {
	return fmt.Sprintf("%s/v1/instruments/%s/state", r.baseURL, urlPathEscape(upstreamID))
}

func (r *remoteHub) actorHeader(actor string) string {
	node := r.hub.cfg.EffectiveNodeBadge()
	if strings.TrimSpace(actor) == "" {
		actor = "local"
	}
	return node + "/" + actor
}

func urlPathEscape(s string) string {
	// 设备 id 只含字母数字与 -_，直接返回；保留一个可读实现避免误用 QueryEscape。
	replacer := strings.NewReplacer(" ", "%20", "/", "%2F", "?", "%3F", "#", "%23", "%", "%25")
	return replacer.Replace(s)
}

func cloneState(in map[string]model.FieldState) map[string]model.FieldState {
	out := make(map[string]model.FieldState, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// valuesToState 把 state_after（field -> value）转成带质量标记的 FieldState。
// 远程已经确认过的值，这里标 confirmed；时间戳用本地接收时间。
func valuesToState(values map[string]any) map[string]model.FieldState {
	now := time.Now().UTC()
	out := make(map[string]model.FieldState, len(values))
	for key, value := range values {
		out[key] = model.FieldState{
			Value: value, Quality: model.QualityConfirmed, Source: "remote",
			ObservedAt: now, CommittedAt: now, FieldRevision: 1, ConnectionGeneration: "remote",
		}
	}
	return out
}

/* ---------------- 远程源的启动 / 停止 / 重载 ---------------- */

// startRemotes 在启动时接入配置里的全部远程源。
//
// 单个远程源不可达**不能拖垮本机启动**：与"一台设备连不上"同理，把它标成
// 不可达、设备列表留空，UI 里照样能看到这个源并点"重新同步"。
func (h *Hub) startRemotes(ctx context.Context) error {
	for _, rc := range h.configSnapshot().Remotes {
		if !rc.Enabled {
			continue
		}
		rh, err := h.buildRemote(ctx, rc)
		if err != nil {
			// 配置层面的错误（URL 非法等）应在 Validate 阶段就被拒；走到这里
			// 说明是网络问题，记一条事件后继续。
			h.noteRemoteError(ctx, rc, err)
			continue
		}
		h.addRemote(rh)
		if err := h.loadRemoteInstruments(ctx, rh); err != nil {
			h.noteRemoteError(ctx, rc, err)
		}
	}
	return nil
}

// buildRemote 构造一个远程源。
//
// **运行上下文一律挂在 h.runCtx 上，绝不用调用方传进来的 ctx**（B1）。
// 调用方可能是 HTTP 请求（UpsertRemote/SyncRemote），请求 ctx 在响应返回后
// 立即取消；用它派生子 goroutine 的上下文会让 SSE 订阅立刻死掉。
// 传入的 ctx 只用于**本次构造期间的**一次性网络调用（探测/首读）。
func (h *Hub) buildRemote(_ context.Context, rc config.RemoteHubConfig) (*remoteHub, error) {
	base, err := rc.BaseURL()
	if err != nil {
		return nil, err
	}
	runCtx, cancel := context.WithCancel(h.runCtx)
	return &remoteHub{
		hub: h, cfg: rc, baseURL: base, remoteID: rc.ID,
		label: rc.EffectiveLabel(), badge: rc.EffectiveBadge(),
		client: newRemoteClient(rc.Insecure), ctx: runCtx, cancel: cancel,
		polls:         make(map[string]PollTarget),
		refreshTimers: make(map[string]*time.Timer),
		refreshedAt:   make(map[string]time.Time),
		seenEventIDs:  make(map[string]struct{}),
	}, nil
}

func (h *Hub) addRemote(rh *remoteHub) {
	h.remoteMu.Lock()
	if old, ok := h.remotes[rh.remoteID]; ok {
		old.cancel()
	}
	h.remotes[rh.remoteID] = rh
	h.remoteMu.Unlock()
}

func (h *Hub) removeRemote(id string) {
	h.remoteMu.Lock()
	rh, ok := h.remotes[id]
	delete(h.remotes, id)
	h.remoteMu.Unlock()
	if ok {
		rh.cancel()
		rh.stopRefreshTimers()
	}
}

func (h *Hub) remoteList() []*remoteHub {
	h.remoteMu.RLock()
	defer h.remoteMu.RUnlock()
	out := make([]*remoteHub, 0, len(h.remotes))
	for _, rh := range h.remotes {
		out = append(out, rh)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].remoteID < out[j].remoteID })
	return out
}

func (h *Hub) remoteByID(id string) (*remoteHub, bool) {
	h.remoteMu.RLock()
	defer h.remoteMu.RUnlock()
	rh, ok := h.remotes[id]
	return rh, ok
}

func (h *Hub) stopAllRemotes() {
	h.remoteMu.Lock()
	remotes := h.remotes
	h.remotes = make(map[string]*remoteHub)
	h.remoteMu.Unlock()
	for _, rh := range remotes {
		rh.cancel()
		rh.stopRefreshTimers()
	}
}

// remoteFor 判断一个（本地视角的）设备 id 是否属于某个远程源。
func (h *Hub) remoteFor(instrument string) (*remoteHub, string, bool) {
	idx := strings.Index(instrument, ":")
	if idx <= 0 {
		return nil, "", false
	}
	rh, ok := h.remoteByID(instrument[:idx])
	if !ok {
		return nil, "", false
	}
	return rh, instrument[idx+1:], true
}

// loadRemoteInstruments 探测远程并按其勾选清单实例化运行时。
func (h *Hub) loadRemoteInstruments(ctx context.Context, rh *remoteHub) error {
	discovery, err := DiscoverRemote(ctx, rh.baseURL, rh.cfg.Token, rh.cfg.Insecure)
	if err != nil {
		return err
	}
	if !discovery.OK {
		return fmt.Errorf("%s", discovery.Error)
	}
	h.applyRemoteDiscovery(ctx, rh, discovery)
	rh.startEventStream()
	return nil
}

// applyRemoteDiscovery 按探测结果替换该远程源的全部运行时。
//
// 只动 `<remote_id>:` 前缀的运行时，本地设备与其它远程源一行不碰——这是
// "重新同步"能安全热执行的前提。
func (h *Hub) applyRemoteDiscovery(ctx context.Context, rh *remoteHub, discovery RemoteDiscovery) {
	keep := make(map[string]bool)
	for _, inst := range discovery.Instruments {
		enabled, label, badge := rh.cfg.PickFor(inst.UpstreamID, inst.Label, inst.Badge)
		if !enabled {
			continue
		}
		localID := rh.remoteID + ":" + inst.UpstreamID
		keep[localID] = true
		rt := &Runtime{
			ID: localID, UpstreamID: inst.UpstreamID, Origin: originRemote,
			ProviderID: rh.remoteID, ProviderLabel: rh.label, Badge: badge,
			Hierarchy: buildHierarchy(inst.Hierarchy, discovery.NodeLabel, rh.label),
			Label:     label,
			Plugin:    &remoteInstrumentRuntime{rh: rh, upstreamID: inst.UpstreamID, manifest: inst.Manifest},
			Manifest:  inst.Manifest, Generation: 1, Online: inst.Online,
			State: make(map[string]model.FieldState),
		}
		if old, ok := h.runtime(localID); ok {
			rt.Generation = old.metaSnapshot().Generation + 1
			rt.State = old.State
		}
		h.putRuntime(rt)
		if err := h.refreshInitial(ctx, rt); err != nil {
			rt.mutateMeta(func(r *Runtime) { r.Online = false })
		}
	}
	// 清掉本轮不再导入的旧设备（用户取消了勾选 / 对方下线了那台仪器）。
	for _, id := range h.runtimesWithPrefix(rh.remoteID + ":") {
		if keep[id] {
			continue
		}
		h.removeRuntime(id)
	}
}

// buildHierarchy 把上游给的来源链翻译成本机视角。
//
// 上游的第一段若只是"上游自己"（等于它自报的节点名，或默认的"本地"），
// 换成本机给这个远程源起的名字——否则用户会看到"本地 -> TS-ASTATION"
// 这种从本机读不通的链。级联时链会自然累加成 `Lab-B -> TS-ASTATION`
// （设备在 Lab-B，经 TS-ASTATION 接入），这正是用户要看的路径。
func buildHierarchy(upstream []string, upstreamSelf, remoteLabel string) []string {
	out := append([]string{}, upstream...)
	if len(out) == 0 {
		return []string{remoteLabel}
	}
	if out[0] == upstreamSelf || out[0] == "本地" {
		out[0] = remoteLabel
	}
	if out[len(out)-1] != remoteLabel {
		out = append(out, remoteLabel)
	}
	return out
}

func (h *Hub) noteRemoteError(ctx context.Context, rc config.RemoteHubConfig, err error) {
	event, _ := h.store.Commit(ctx, store.StateChange{
		Instrument: "",
		Event: model.Event{Type: "remote.unreachable", Source: "system",
			Payload: map[string]any{
				"remote": rc.ID, "url": rc.URL, "error": err.Error(),
				"summary": fmt.Sprintf("远程中控 %s 不可达：%v", rc.EffectiveLabel(), err),
			}},
		Audit: map[string]any{"actor": "system", "operation": "remote.unreachable", "remote": rc.ID, "ok": false},
	})
	if event.Seq != 0 {
		h.publish(event)
	}
}

/* ---------------- 远程 SSE 事件订阅 ---------------- */

// startEventStream 起一个后台 goroutine 订阅远程中控的事件流。
//
// 只转发**控制事件**：远程的 waveform 帧不会进事件表（WP2.1 已在那一侧拦掉），
// 所以这里不需要再做体积裁剪。事件里的 instrument 统一加 `<remote_id>:` 前缀，
// 这样本机 UI 的"按设备刷新状态"能直接路由回远程。
func (rh *remoteHub) startEventStream() {
	go func() {
		backoff := time.Second
		for {
			select {
			case <-rh.ctx.Done():
				return
			default:
			}
			err := rh.streamEvents()
			if rh.ctx.Err() != nil {
				return
			}
			if err != nil {
				if backoff > 30*time.Second {
					backoff = 30 * time.Second
				}
				select {
				case <-rh.ctx.Done():
					return
				case <-time.After(backoff):
				}
				backoff *= 2
				continue
			}
			backoff = time.Second
		}
	}()
}

func (rh *remoteHub) streamEvents() error {
	// 重连时先回补"上次处理到哪儿之后"的事件（R2）。
	//
	// 不补的话，一次短网络抖动就会永久丢一段：SSE 只推"订阅之后"发生的事。
	// 回补走对端的 /v1/events/resume?since_seq=，与本机自己的回放是同一套分页语义。
	rh.backfillEvents()

	req, err := http.NewRequestWithContext(rh.streamContext(), http.MethodGet, rh.baseURL+"/v1/events/stream", nil)
	if err != nil {
		return err
	}
	setRemoteAuth(req, rh.cfg.Token)
	req.Header.Set("Accept", "text/event-stream")
	resp, err := rh.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("remote %s event stream: %s", rh.remoteID, remoteError(data, resp.StatusCode))
	}
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64<<10), 4<<20)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var ev model.Event
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &ev); err != nil {
			continue
		}
		rh.forwardEvent(ev)
	}
	return scanner.Err()
}

// backfillEvents 从对端的 /v1/events/resume 补回断线期间漏掉的事件。
//
// 三种情况：
//   - 还没读过任何事件（首次连接）：不补，直接从实时流开始（历史不该倒灌）；
//   - 对端 boot_id 变了（对方重启，seq 空间重置）：无法续读 → 发一条
//     remote.resync_required 并重置游标；
//   - 正常续读：按 since_seq 拉，补完若 replay_complete=false 且拿不到游标，
//     同样发 resync_required（说明缺口已经补不回来了）。
func (rh *remoteHub) backfillEvents() {
	lastSeq, lastBoot := rh.upstreamCursor()
	if lastSeq <= 0 {
		return
	}
	callCtx, cancel := context.WithTimeout(rh.ctx, 20*time.Second)
	defer cancel()
	var resp struct {
		BootID         string        `json:"boot_id"`
		SnapshotSeq    int64         `json:"snapshot_seq"`
		ReplayEvents   []model.Event `json:"replay_events"`
		ReplayComplete bool          `json:"replay_complete"`
		NextSinceSeq   *int64        `json:"next_since_seq"`
	}
	if err := rh.getJSON(callCtx, fmt.Sprintf("/v1/events/resume?since_seq=%d", lastSeq), &resp); err != nil {
		return // 对端暂时不可达：下一轮重连会再试
	}
	// 对端重启过：它的 seq 空间重新开始，旧游标没有意义。
	if lastBoot != "" && resp.BootID != "" && resp.BootID != lastBoot {
		rh.emitResyncRequired(fmt.Sprintf("peer %s restarted (boot %s -> %s)", rh.remoteID, lastBoot, resp.BootID))
		rh.resetUpstreamCursor(resp.BootID)
		return
	}
	for _, ev := range resp.ReplayEvents {
		rh.forwardEvent(ev)
	}
	if !resp.ReplayComplete && resp.NextSinceSeq == nil {
		// 缺口大于一页且对端没给游标：这段历史已经补不回来了。
		rh.emitResyncRequired(fmt.Sprintf("peer %s event backlog exceeds one page", rh.remoteID))
	}
}

// emitResyncRequired 发一条"对端历史有缺口"的系统事件（R2）。
func (rh *remoteHub) emitResyncRequired(reason string) {
	event, err := rh.hub.store.Commit(context.Background(), store.StateChange{
		Instrument: "",
		Event: model.Event{
			Type: "remote.resync_required", Source: "system",
			Payload: map[string]any{
				"remote": rh.remoteID, "remote_label": rh.label, "reason": reason,
				"summary": fmt.Sprintf("远程中控 %s 的事件历史出现缺口：%s", rh.label, reason),
			},
		},
		Audit: map[string]any{"actor": "system", "operation": "remote.resync_required", "remote": rh.remoteID, "ok": false},
	})
	if err == nil {
		rh.hub.publish(event)
	}
}

func (rh *remoteHub) resetUpstreamCursor(bootID string) {
	rh.eventMu.Lock()
	defer rh.eventMu.Unlock()
	rh.lastUpstreamSeq = 0
	rh.lastUpstreamBoot = bootID
}

// setRemoteAuth 只在配置了令牌时带 Authorization（R3：开放模式是默认）。
func setRemoteAuth(req *http.Request, token string) {
	if strings.TrimSpace(token) != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
}

// forwardEvent 把一条远程事件**入库并**推给本地订阅者。
//
// 所有者决定（2026-12-01，R2）：远程只是另一个来源，它的事件与本地事件同等
// 对待——必须落进本地 events/audit，否则重启后事件页看不到对端发生过什么，
// 断线重连的 agent 也会永久丢失那段历史。
//
// 三条纪律：
//  1. **去重按上游 event_id**：重连会重放，同一个 id 绝不能插两次。
//  2. **本地 seq**：入库时由本地库分配，与对端的 seq 空间无关。
//  3. **载荷照本地口径裁剪**：进事件表的值先过 summarizePayload。
func (rh *remoteHub) forwardEvent(ev model.Event) {
	upstream := ev.Instrument
	upstreamSeq := ev.Seq
	upstreamEventID := ev.EventID
	upstreamBoot := ev.BootID

	// 先按上游 event_id 去重：同一帧被重放时直接跳过（R2）。
	if !rh.markEventSeen(upstreamEventID) {
		// 记上游的 boot_id（不是本地库分配的那个）：重连时要用它判断对端是否重启。
		rh.advanceUpstreamSeq(upstreamSeq, upstreamBoot)
		return
	}

	if upstream != "" {
		ev.Instrument = rh.remoteID + ":" + upstream
	}
	if ev.Payload == nil {
		ev.Payload = map[string]any{}
	}
	ev.Payload["remote"] = rh.remoteID
	ev.Payload["remote_label"] = rh.label
	// 上游的 seq/boot_id 保留在载荷里（排障时能对回对端的日志），但**本机
	// 事件的 seq 与 boot_id 由本地库分配**——两个 seq 空间不能混。
	if upstreamSeq != 0 {
		ev.Payload["upstream_seq"] = upstreamSeq
	}
	if ev.BootID != "" {
		ev.Payload["upstream_boot_id"] = ev.BootID
	}

	// 入库：本地分配 seq。失败不能阻断转发（UI 仍应看到实时帧），但要留痕。
	stored, err := rh.hub.store.Commit(context.Background(), store.StateChange{
		Instrument: ev.Instrument,
		Event: model.Event{
			// EventID 留空 → 本地生成；上游 id 只用于去重。
			Type: ev.Type, Instrument: ev.Instrument, Source: ev.Source,
			Payload: summarizePayload(ev.Payload).(map[string]any),
		},
		Audit: map[string]any{
			"actor": ev.Source, "operation": "remote." + ev.Type,
			"remote": rh.remoteID, "upstream_event_id": upstreamEventID,
		},
	})
	if err == nil {
		ev.Seq = stored.Seq
		ev.BootID = stored.BootID
		ev.CreatedAt = stored.CreatedAt
	}
	// 游标记的是**上游**的 seq/boot，不是本地库刚分配的那一套。
	rh.advanceUpstreamSeq(upstreamSeq, upstreamBoot)

	rh.hub.publish(ev)
	// 事件说明对端状态变过：本地缓存必须跟着走，否则 UI 重读到的还是旧值（B2）。
	// 只对"状态/操作"类事件触发——租约事件不改变设备字段，刷了是白跑一趟。
	if upstream != "" && eventTouchesState(ev.Type) {
		rh.scheduleStateRefresh(upstream)
	}
}

// streamContext 返回事件流这一条连接用的上下文（可被单独取消以模拟/处理断线）。
func (rh *remoteHub) streamContext() context.Context {
	rh.streamMu.Lock()
	defer rh.streamMu.Unlock()
	if rh.streamCtx == nil {
		rh.streamCtx, rh.streamCancel = context.WithCancel(rh.ctx)
	}
	return rh.streamCtx
}

// resetStream 丢弃当前事件流连接，下一次 startEventStream 会重新建立（并回补）。
func (rh *remoteHub) resetStream() {
	rh.streamMu.Lock()
	cancel := rh.streamCancel
	rh.streamCtx, rh.streamCancel = nil, nil
	rh.streamMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// markEventSeen 记录一个上游 event_id；已见过返回 false（调用方据此跳过）。
func (rh *remoteHub) markEventSeen(eventID string) bool {
	if eventID == "" {
		return true // 没 id 就没法去重，按"新事件"处理
	}
	rh.eventMu.Lock()
	defer rh.eventMu.Unlock()
	if _, seen := rh.seenEventIDs[eventID]; seen {
		return false
	}
	rh.seenEventIDs[eventID] = struct{}{}
	// 有界：只留最近的一段，避免长跑后无限增长。
	if len(rh.seenEventIDs) > 4096 {
		for id := range rh.seenEventIDs {
			delete(rh.seenEventIDs, id)
			if len(rh.seenEventIDs) <= 2048 {
				break
			}
		}
	}
	return true
}

// advanceUpstreamSeq 记住"处理到对端哪一条"，供重连回补使用。
func (rh *remoteHub) advanceUpstreamSeq(seq int64, bootID string) {
	if seq <= 0 {
		return
	}
	rh.eventMu.Lock()
	defer rh.eventMu.Unlock()
	if seq > rh.lastUpstreamSeq {
		rh.lastUpstreamSeq = seq
	}
	if bootID != "" {
		rh.lastUpstreamBoot = bootID
	}
}

// upstreamCursor 返回 (已处理到的最上游 seq, 对端 boot_id)。
func (rh *remoteHub) upstreamCursor() (int64, string) {
	rh.eventMu.Lock()
	defer rh.eventMu.Unlock()
	return rh.lastUpstreamSeq, rh.lastUpstreamBoot
}

// eventTouchesState 判断某类事件是否意味着设备字段可能变了。
func eventTouchesState(eventType string) bool {
	switch {
	case strings.HasPrefix(eventType, "state."):
		return true
	case strings.HasPrefix(eventType, "operation."):
		return true
	}
	return false
}

// scheduleStateRefresh 为该上游设备安排一次（防抖的）状态刷新。
func (rh *remoteHub) scheduleStateRefresh(upstreamID string) {
	rh.refreshMu.Lock()
	defer rh.refreshMu.Unlock()
	if rh.refreshTimers == nil {
		rh.refreshTimers = make(map[string]*time.Timer)
	}
	if timer, ok := rh.refreshTimers[upstreamID]; ok {
		// 窗口内已排过一次：让它继续跑，只把触发时间往后推。
		timer.Reset(stateRefreshDebounce)
		return
	}
	rh.refreshTimers[upstreamID] = time.AfterFunc(stateRefreshDebounce, func() {
		rh.refreshMu.Lock()
		delete(rh.refreshTimers, upstreamID)
		rh.refreshMu.Unlock()
		rh.refreshStateNow(upstreamID)
	})
}

// stopRefreshTimers 停掉全部待触发的防抖刷新（移除远程源 / 关闭时）。
func (rh *remoteHub) stopRefreshTimers() {
	rh.refreshMu.Lock()
	defer rh.refreshMu.Unlock()
	for key, timer := range rh.refreshTimers {
		timer.Stop()
		delete(rh.refreshTimers, key)
	}
}

// refreshStateNow 读一次远程状态并写回本地运行时缓存。
//
// 走的是运行时自己的 ReadState（也就是 remoteInstrumentRuntime），
// 这样"刷新"和"正常读"共享同一条路径与同一个设备锁。
func (rh *remoteHub) refreshStateNow(upstreamID string) {
	localID := rh.remoteID + ":" + upstreamID
	rt, ok := rh.hub.runtime(localID)
	if !ok || rt.Origin != originRemote {
		return
	}
	ctx, cancel := context.WithTimeout(rh.ctx, stateRefreshTimeout)
	defer cancel()
	rt.lock.Lock()
	fields, err := rt.Plugin.ReadState(ctx)
	if err == nil {
		now := time.Now().UTC()
		for key, field := range fields {
			field.CommittedAt = now
			field.FieldRevision = rt.State[key].FieldRevision + 1
			rt.State[key] = field
		}
	}
	rt.lock.Unlock()
	if err != nil {
		return
	}
	rh.markRefreshed(upstreamID)
}

func (rh *remoteHub) markRefreshed(upstreamID string) {
	rh.refreshMu.Lock()
	if rh.refreshedAt == nil {
		rh.refreshedAt = make(map[string]time.Time)
	}
	rh.refreshedAt[upstreamID] = time.Now()
	rh.refreshMu.Unlock()
}

func (rh *remoteHub) lastRefreshed(upstreamID string) (time.Time, bool) {
	rh.refreshMu.Lock()
	defer rh.refreshMu.Unlock()
	at, ok := rh.refreshedAt[upstreamID]
	return at, ok
}

/* ---------------- 轮询转发 ---------------- */

func (rh *remoteHub) pollTargets() []PollTarget {
	rh.pollMu.Lock()
	defer rh.pollMu.Unlock()
	out := make([]PollTarget, 0, len(rh.polls))
	for _, t := range rh.polls {
		out = append(out, t)
	}
	return out
}

// configurePoll 把轮询开关转发给远程中控（真正读设备的那一侧）。
func (rh *remoteHub) configurePoll(localID, upstreamID string, enabled bool, intervalMS int) (PollTarget, error) {
	var resp struct {
		Target PollTarget `json:"target"`
	}
	body := map[string]any{"instrument": upstreamID, "enabled": enabled, "interval_ms": intervalMS}
	if err := rh.postJSON(context.Background(), "/v1/poll", body, &resp); err != nil {
		return PollTarget{}, err
	}
	target := resp.Target
	target.Instrument = localID
	rh.pollMu.Lock()
	rh.polls[upstreamID] = target
	rh.pollMu.Unlock()
	return target, nil
}

/* ---------------- 远程租约转发 ---------------- */

// acquireRemote 把租约申请转发给远程中控，并把返回的租约映射回本地 id 空间。
func (h *Hub) acquireRemote(ctx context.Context, rh *remoteHub, rt *Runtime, req LeaseRequest, metadata map[string]any) (model.Lease, error) {
	body := map[string]any{
		"instrument":  rt.UpstreamID,
		"resource":    req.Resource,
		"mode":        req.Mode,
		"purpose":     req.Purpose,
		"ttl_seconds": req.TTLSeconds,
		"metadata":    metadata,
		"force":       req.Force,
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return model.Lease{}, err
	}
	callCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	httpReq, err := http.NewRequestWithContext(callCtx, http.MethodPost, rh.baseURL+"/v1/leases", bytes.NewReader(payload))
	if err != nil {
		return model.Lease{}, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	setRemoteAuth(httpReq, rh.cfg.Token)
	httpReq.Header.Set("X-InstrumentHub-Actor", rh.actorHeader(req.Actor))
	resp, err := rh.client.Do(httpReq)
	if err != nil {
		return model.Lease{}, fmt.Errorf("remote %s unreachable: %w", rh.remoteID, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return model.Lease{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return model.Lease{}, fmt.Errorf("%s", remoteError(data, resp.StatusCode))
	}
	var lease model.Lease
	if err := json.Unmarshal(data, &lease); err != nil {
		return model.Lease{}, err
	}
	if lease.ID == "" {
		return model.Lease{}, fmt.Errorf("remote %s returned a lease without id", rh.remoteID)
	}
	return lease, nil
}

func (h *Hub) releaseRemote(ctx context.Context, rh *remoteHub, actor, upstreamLeaseID, reason string) error {
	// actor 只走 X-InstrumentHub-Actor 头：请求体是严格解码的（DisallowUnknownFields），
	// 多塞一个字段会让对方直接 400。
	body := map[string]any{"reason": reason}
	path := fmt.Sprintf("/v1/leases/%s/release", urlPathEscape(upstreamLeaseID))
	callCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	payload, _ := json.Marshal(body)
	httpReq, err := http.NewRequestWithContext(callCtx, http.MethodPost, rh.baseURL+path, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	setRemoteAuth(httpReq, rh.cfg.Token)
	httpReq.Header.Set("X-InstrumentHub-Actor", rh.actorHeader(actor))
	resp, err := rh.client.Do(httpReq)
	if err != nil {
		return fmt.Errorf("remote %s unreachable: %w", rh.remoteID, err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s", remoteError(data, resp.StatusCode))
	}
	return nil
}

func (h *Hub) heartbeatRemote(ctx context.Context, rh *remoteHub, actor, upstreamLeaseID string) (model.Lease, error) {
	path := fmt.Sprintf("/v1/leases/%s/heartbeat", urlPathEscape(upstreamLeaseID))
	callCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	httpReq, err := http.NewRequestWithContext(callCtx, http.MethodPost, rh.baseURL+path, strings.NewReader("{}"))
	if err != nil {
		return model.Lease{}, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	setRemoteAuth(httpReq, rh.cfg.Token)
	httpReq.Header.Set("X-InstrumentHub-Actor", rh.actorHeader(actor))
	resp, err := rh.client.Do(httpReq)
	if err != nil {
		return model.Lease{}, fmt.Errorf("remote %s unreachable: %w", rh.remoteID, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return model.Lease{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return model.Lease{}, fmt.Errorf("%s", remoteError(data, resp.StatusCode))
	}
	var lease model.Lease
	if err := json.Unmarshal(data, &lease); err != nil {
		return model.Lease{}, err
	}
	lease.ID = rh.remoteID + ":" + lease.ID
	lease.Instrument = rh.remoteID + ":" + lease.Instrument
	return lease, nil
}

/* ---------------- 动态管理（REST 后端） ---------------- */

// RemoteConfig 按 id 取已保存的远程源配置（含令牌）。
//
// 仅供**服务端内部**使用（如 discover-by-id 复用存储令牌）；HTTP 层
// 一律不回传令牌。
func (h *Hub) RemoteConfig(id string) (config.RemoteHubConfig, bool) {
	for _, rc := range h.configSnapshot().Remotes {
		if rc.ID == id {
			return rc, true
		}
	}
	return config.RemoteHubConfig{}, false
}

// RemotesStatus 返回全部已配置远程源的状态（含可达性与导入设备数）。
func (h *Hub) RemotesStatus(ctx context.Context) []map[string]any {
	snapshot := h.configSnapshot()
	out := make([]map[string]any, 0, len(snapshot.Remotes))
	for _, rc := range snapshot.Remotes {
		// instruments 一律给数组（空数组 = 导入全部）。给 null 会让前端
		// `(r.instruments || [])` 之外的地方少一层保护，也让 JSON 消费者要多判一次。
		picks := rc.Instruments
		if picks == nil {
			picks = []config.RemoteInstrumentPick{}
		}
		entry := map[string]any{
			"id": rc.ID, "label": rc.EffectiveLabel(), "badge": rc.EffectiveBadge(),
			"url": rc.URL, "enabled": rc.Enabled, "insecure": rc.Insecure,
			"instruments": picks,
			"reachable":   false,
		}
		count := 0
		for _, rt := range h.snapshotRuntimes() {
			if rt.ProviderID == rc.ID {
				count++
			}
		}
		entry["instrument_count"] = count
		base, err := rc.BaseURL()
		if err != nil {
			entry["error"] = err.Error()
			out = append(out, entry)
			continue
		}
		probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		var health struct {
			OK bool `json:"ok"`
		}
		err = remoteGetJSON(probeCtx, newRemoteClient(rc.Insecure), base+"/health", rc.Token, &health)
		cancel()
		if err != nil {
			entry["error"] = err.Error()
		} else {
			entry["reachable"] = health.OK
		}
		out = append(out, entry)
	}
	return out
}

// UpsertRemote 新增或更新一个远程源并热加载它的设备。
//
// Token 留空表示"沿用现有令牌"——UI 编辑其它字段时不该被迫重新粘贴令牌。
func (h *Hub) UpsertRemote(ctx context.Context, rc config.RemoteHubConfig) (map[string]any, error) {
	rc.ID = strings.TrimSpace(rc.ID)
	if rc.ID == "" {
		return nil, fmt.Errorf("remote id is required")
	}
	if strings.ContainsAny(rc.ID, ":/.") || strings.ContainsAny(rc.ID, " \t") {
		return nil, fmt.Errorf("remote id %q must not contain ':', '/', '.' or whitespace", rc.ID)
	}
	if _, err := rc.BaseURL(); err != nil {
		return nil, err
	}
	// 整个"查重 + 合并 + 写入"必须在同一把写锁内完成，否则两个并发
	// Upsert 会各自看到"还不存在"然后都 append 出重复 id。
	err := h.mutateConfig(func(cfg *config.Config) error {
		existing := -1
		for i := range cfg.Remotes {
			if cfg.Remotes[i].ID == rc.ID {
				existing = i
				break
			}
		}
		// 令牌语义（R3）：
		//   * 新增：空令牌 = 开放模式的对端，合法（不再报错）；
		//   * 更新且请求里**没提交**令牌（KeepToken=true）→ 沿用旧值，
		//     UI 改个徽标不该被迫重新粘贴令牌；
		//   * 更新且**显式提交空令牌** → 清空（对端关掉了令牌校验时用）。
		if rc.KeepToken {
			if existing >= 0 {
				rc.Token = cfg.Remotes[existing].Token
			}
			rc.KeepToken = false
		}
		if existing >= 0 {
			// 勾选清单的语义分三种，必须能区分开（JSON 里 nil 与 [] 是两回事）：
			//   nil（字段没提交）→ 沿用旧清单，避免"改个徽标就把设备全丢了"；
			//   []（显式提交空）→ 清空 = 导入对方的全部设备；
			//   非空            → 用新清单。
			if rc.Instruments == nil {
				rc.Instruments = cfg.Remotes[existing].Instruments
			}
			cfg.Remotes[existing] = rc
		} else {
			cfg.Remotes = append(cfg.Remotes, rc)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if err := h.reloadRemote(ctx, rc); err != nil {
		// 配置已落盘但当前不可达：返回状态而不是失败，用户能看到"已保存、待重连"。
		status := h.remoteStatusByID(rc.ID)
		status["error"] = err.Error()
		return status, nil
	}
	return h.remoteStatusByID(rc.ID), nil
}

// DeleteRemote 移除一个远程源及其导入的全部设备。
func (h *Hub) DeleteRemote(ctx context.Context, id string) error {
	err := h.mutateConfig(func(cfg *config.Config) error {
		remotes := make([]config.RemoteHubConfig, 0, len(cfg.Remotes))
		found := false
		for _, rc := range cfg.Remotes {
			if rc.ID == id {
				found = true
				continue
			}
			remotes = append(remotes, rc)
		}
		if !found {
			return fmt.Errorf("unknown remote %q", id)
		}
		cfg.Remotes = remotes
		return nil
	})
	if err != nil {
		return err
	}
	h.removeRemote(id)
	h.removeRuntimesWithPrefix(id + ":")
	return nil
}

// SyncRemote 重新探测某个远程源并刷新其设备与状态。
func (h *Hub) SyncRemote(ctx context.Context, id string) (map[string]any, error) {
	var rc config.RemoteHubConfig
	found := false
	for _, item := range h.configSnapshot().Remotes {
		if item.ID == id {
			rc, found = item, true
			break
		}
	}
	if !found {
		return nil, fmt.Errorf("unknown remote %q", id)
	}
	if err := h.reloadRemote(ctx, rc); err != nil {
		status := h.remoteStatusByID(id)
		status["error"] = err.Error()
		return status, nil
	}
	return h.remoteStatusByID(id), nil
}

// UpdateInstrumentMeta 修改一台设备的展示名与徽标（本地或远程）并持久化。
func (h *Hub) UpdateInstrumentMeta(ctx context.Context, id, label, badge string) (map[string]any, error) {
	rt, ok := h.runtime(id)
	if !ok {
		return nil, fmt.Errorf("unknown instrument %q", id)
	}
	rt.mutateMeta(func(r *Runtime) {
		if strings.TrimSpace(label) != "" {
			r.Label = label
		}
		switch {
		case strings.TrimSpace(badge) != "":
			r.Badge = badge
		case badge == "" && label != "":
			// 显式传空徽标 = 恢复默认（本地用节点名，远程用远程源徽标）。
			if r.Origin == originRemote {
				if rh, ok := h.remoteByID(r.ProviderID); ok {
					r.Badge = rh.badge
				}
			} else {
				r.Badge = h.configSnapshot().EffectiveNodeBadge()
			}
		}
	})
	meta := rt.metaSnapshot()
	if err := h.mutateConfig(func(cfg *config.Config) error {
		if rt.Origin == originRemote {
			for i := range cfg.Remotes {
				if cfg.Remotes[i].ID != rt.ProviderID {
					continue
				}
				upsertPick(&cfg.Remotes[i], rt.UpstreamID, meta.Label, meta.Badge)
			}
			return nil
		}
		for i := range cfg.Instruments {
			if cfg.Instruments[i].ID != id {
				continue
			}
			cfg.Instruments[i].Label = meta.Label
			cfg.Instruments[i].Badge = meta.Badge
		}
		return nil
	}); err != nil {
		return nil, err
	}
	for _, inst := range h.Instruments() {
		if inst["id"] == id {
			return inst, nil
		}
	}
	return nil, fmt.Errorf("unknown instrument %q", id)
}

// reloadRemote 停掉旧订阅、按新配置重建远程源并重新索引设备。
func (h *Hub) reloadRemote(ctx context.Context, rc config.RemoteHubConfig) error {
	h.removeRemote(rc.ID)
	h.removeRuntimesWithPrefix(rc.ID + ":")
	if !rc.Enabled {
		return nil
	}
	rh, err := h.buildRemote(ctx, rc)
	if err != nil {
		return err
	}
	h.addRemote(rh)
	return h.loadRemoteInstruments(ctx, rh)
}

func (h *Hub) remoteStatusByID(id string) map[string]any {
	for _, status := range h.RemotesStatus(context.Background()) {
		if status["id"] == id {
			return status
		}
	}
	return map[string]any{"id": id}
}

func upsertPick(rc *config.RemoteHubConfig, upstreamID, label, badge string) {
	for i := range rc.Instruments {
		if rc.Instruments[i].UpstreamID != upstreamID {
			continue
		}
		rc.Instruments[i].Enabled = true
		rc.Instruments[i].Label = label
		rc.Instruments[i].Badge = badge
		return
	}
	rc.Instruments = append(rc.Instruments, config.RemoteInstrumentPick{
		UpstreamID: upstreamID, Enabled: true, Label: label, Badge: badge,
	})
}
