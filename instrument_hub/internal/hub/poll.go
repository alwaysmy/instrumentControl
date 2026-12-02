package hub

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/alwaysmy/instrumentHub/internal/model"
	"github.com/alwaysmy/instrumentHub/internal/plugin"
	"github.com/alwaysmy/instrumentHub/internal/store"
)

// Poller 负责低频轮询：按每台设备插件声明的 poll 规格刷新状态。
//
// 三条纪律（改之前先看）：
//
//  1. **每次查询后释放设备通道**。轮询走的是与人工操作同一条 ReadState 路径，
//     而插件的通信层默认"一次状态读取 = 一条连接，读完立刻关"（device.Scoped）。
//     绝不为了省重连而长期挂住 socket —— 示波器/信号源对长期连接会进异常状态，
//     且多客户端并发同一台设备会串台（AGENTS.md 铁律 17）。
//
//  2. **有副作用的查询不进轮询**。插件的 PollSpec 里 Allowed=false 或
//     RequiresApproval=true 时默认不轮询（3458A 就是这种：ERRSTR? 会弹错误队列，
//     连接本身会做 Device Clear 扰动整条 GPIB 总线）。
//
//  3. **轮询失败不改变设备的可达性判断**，只把该次字段标 stale 并记录原因；
//     连续失败到阈值后自动降频，避免对离线设备疯狂重试。

type PollTarget struct {
	Instrument string    `json:"instrument"`
	Enabled    bool      `json:"enabled"`
	IntervalMS int       `json:"interval_ms"`
	Fields     []string  `json:"fields,omitempty"`
	LastRun    time.Time `json:"last_run,omitempty"`
	LastError  string    `json:"last_error,omitempty"`
	Failures   int       `json:"failures"`
	NextRun    time.Time `json:"next_run,omitempty"`
}

type poller struct {
	hub     *Hub
	mu      sync.Mutex
	targets map[string]*PollTarget
	cancel  context.CancelFunc
	done    chan struct{}
}

func newPoller(h *Hub) *poller {
	return &poller{hub: h, targets: make(map[string]*PollTarget)}
}

// Start 启动后台轮询循环。间隔按每台设备的配置动态计算。
func (p *poller) Start(ctx context.Context) {
	p.mu.Lock()
	if p.cancel != nil {
		p.mu.Unlock()
		return
	}
	runCtx, cancel := context.WithCancel(ctx)
	p.cancel = cancel
	p.done = make(chan struct{})
	p.mu.Unlock()

	go func() {
		defer close(p.done)
		ticker := time.NewTicker(250 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-runCtx.Done():
				return
			case <-ticker.C:
				p.tick(runCtx)
			}
		}
	}()
}

func (p *poller) Stop() {
	p.mu.Lock()
	cancel, done := p.cancel, p.done
	p.cancel = nil
	p.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		select {
		case <-done:
		case <-time.After(3 * time.Second):
		}
	}
}

// Targets 返回当前轮询配置（按设备 id 排序，便于 UI 稳定展示）。
func (p *poller) Targets() []PollTarget {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]PollTarget, 0, len(p.targets))
	for _, t := range p.targets {
		out = append(out, *t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Instrument < out[j].Instrument })
	return out
}

// Configure 设置一台设备的轮询开关与间隔。
//
// 间隔下限取插件声明的 MinMS：插件知道自己被查询的代价（例如示波器读整机状态
// 要十几条 SCPI），宿主不能替它把频率调高。
func (p *poller) Configure(instrument string, enabled bool, intervalMS int) (PollTarget, error) {
	rt, ok := p.hub.runtime(instrument)
	if !ok {
		return PollTarget{}, fmt.Errorf("unknown instrument %q", instrument)
	}
	spec := rt.Manifest.Poll
	if enabled {
		if !spec.Allowed {
			return PollTarget{}, fmt.Errorf("polling is not allowed for %s: %s", instrument, pollRefusalReason(spec))
		}
		if spec.RequiresApproval {
			return PollTarget{}, fmt.Errorf("polling %s requires explicit approval: %s", instrument, pollRefusalReason(spec))
		}
		if intervalMS <= 0 {
			intervalMS = spec.RecommendedMS
			if intervalMS <= 0 {
				intervalMS = 2000
			}
		}
		if spec.MinMS > 0 && intervalMS < spec.MinMS {
			return PollTarget{}, fmt.Errorf("interval %dms below plugin minimum %dms", intervalMS, spec.MinMS)
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	t := p.targets[instrument]
	if t == nil {
		t = &PollTarget{Instrument: instrument, IntervalMS: intervalMS, Fields: spec.Fields}
		p.targets[instrument] = t
	}
	t.Enabled = enabled
	if intervalMS > 0 {
		t.IntervalMS = intervalMS
	}
	t.Fields = spec.Fields
	if enabled {
		t.NextRun = time.Now().Add(time.Duration(t.IntervalMS) * time.Millisecond)
	}
	return *t, nil
}

func pollRefusalReason(spec plugin.PollSpec) string {
	if len(spec.SideEffects) > 0 {
		return "查询有副作用：" + joinWith(spec.SideEffects, "；")
	}
	if spec.RequiresApproval {
		return "需要显式批准"
	}
	return "插件声明不允许后台轮询"
}

func joinWith(items []string, sep string) string {
	out := ""
	for i, s := range items {
		if i > 0 {
			out += sep
		}
		out += s
	}
	return out
}

// tick 检查到期的目标并逐个刷新。
//
// 刷新在独立 goroutine 里做，但同一台设备通过 runtime 的锁串行化（Execute 也取同一把锁），
// 所以轮询不会和人工写操作交错。
func (p *poller) tick(ctx context.Context) {
	now := time.Now()
	p.mu.Lock()
	var due []PollTarget
	for _, t := range p.targets {
		if !t.Enabled || now.Before(t.NextRun) {
			continue
		}
		due = append(due, *t)
	}
	p.mu.Unlock()

	for _, t := range due {
		p.refresh(ctx, t.Instrument)
	}
}

func (p *poller) refresh(ctx context.Context, instrument string) {
	rt, ok := p.hub.runtime(instrument)
	if !ok {
		return
	}
	// 只轮询本地设备。远程设备的轮询由**持有设备的那台中控**负责（ConfigurePoll
	// 会把它转发过去）；这里再读一遍等于同一台设备被两边各查一次。
	if rt.Origin != originLocal {
		return
	}
	callCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	rt.lock.Lock()
	fields, err := rt.Plugin.ReadState(callCtx)
	rt.lock.Unlock()

	now := time.Now()
	p.mu.Lock()
	t := p.targets[instrument]
	interval := time.Second
	if t != nil {
		interval = time.Duration(t.IntervalMS) * time.Millisecond
	}
	if t != nil {
		t.LastRun = now
		if err != nil {
			t.Failures++
			t.LastError = err.Error()
			// 连续失败自动降频（最多 8 倍间隔），避免对离线设备高频重试。
			backoff := interval
			if t.Failures > 1 {
				backoff = interval * time.Duration(min(t.Failures, 8))
			}
			t.NextRun = now.Add(backoff)
		} else {
			t.Failures = 0
			t.LastError = ""
			t.NextRun = now.Add(interval)
		}
	}
	p.mu.Unlock()

	if err != nil {
		// 轮询失败只标 stale，不把设备判成"不存在"。
		p.hub.markStale(ctx, instrument, err)
		return
	}
	p.hub.commitPolledState(ctx, instrument, fields)
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// commitPolledState 把轮询读到的状态写库并推事件。
//
// 与 Execute 的区别：轮询只更新字段，不产生 operation.completed 审计记录，
// 但状态变化仍然推 SSE —— 卡片要跟着变。
func (h *Hub) commitPolledState(ctx context.Context, instrument string, fields map[string]model.FieldState) {
	rt, ok := h.runtime(instrument)
	if !ok {
		return
	}
	rt.lock.Lock()
	now := time.Now().UTC()
	changed := make([]string, 0, 4)
	for key, field := range fields {
		old := rt.State[key]
		field.CommittedAt = now
		field.FieldRevision = old.FieldRevision + 1
		if !equalAny(old.Value, field.Value) {
			changed = append(changed, key)
		}
		rt.State[key] = field
	}
	rt.lock.Unlock()
	if len(changed) == 0 {
		return
	}
	sort.Strings(changed)
	event, err := h.store.Commit(ctx, store.StateChange{
		Instrument: instrument, Fields: fields,
		Event: model.Event{Type: "state.polled", Instrument: instrument, Source: "poller",
			Payload: map[string]any{"changes": changed}},
		Audit: map[string]any{"actor": "poller", "operation": "state.polled"},
	})
	if err == nil && event.Seq != 0 {
		h.publish(event)
	}
}

// markStale 把某台设备的字段标为 stale 并记录原因（轮询失败路径）。
func (h *Hub) markStale(ctx context.Context, instrument string, cause error) {
	rt, ok := h.runtime(instrument)
	if !ok {
		return
	}
	rt.lock.Lock()
	now := time.Now().UTC()
	stale := make(map[string]model.FieldState)
	for key, field := range rt.State {
		field.Quality = model.QualityStale
		field.CommittedAt = now
		rt.State[key] = field
		stale[key] = field
	}
	// 从未成功读取过（例如启动时设备就离线）时状态表是空的——要把插件声明的字段
	// 也补成 unknown，否则 UI 会以为这台设备"没有字段"，而实际是"读不到"。
	for _, spec := range rt.Manifest.Fields {
		if _, exists := stale[spec.Key]; exists {
			continue
		}
		field := model.FieldState{
			Value: nil, Quality: model.QualityUnknown, Source: "poller",
			ObservedAt: now, CommittedAt: now, FieldRevision: 1, ConnectionGeneration: "poll-failed",
		}
		rt.State[spec.Key] = field
		stale[spec.Key] = field
	}
	conn := model.FieldState{
		Value: cause.Error(), Quality: model.QualityUnknown, Source: "poller",
		ObservedAt: now, CommittedAt: now,
		FieldRevision: rt.State["connection"].FieldRevision + 1, ConnectionGeneration: "poll-failed",
	}
	rt.State["connection"] = conn
	stale["connection"] = conn
	rt.lock.Unlock()

	event, err := h.store.Commit(ctx, store.StateChange{
		Instrument: instrument, Fields: stale,
		Event: model.Event{Type: "state.poll_failed", Instrument: instrument, Source: "poller",
			Payload: map[string]any{"error": cause.Error()}},
		Audit: map[string]any{"actor": "poller", "operation": "state.poll_failed", "ok": false},
	})
	if err == nil && event.Seq != 0 {
		h.publish(event)
	}
}
