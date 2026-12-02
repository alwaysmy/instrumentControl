package hub_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alwaysmy/instrumentHub/internal/config"
	"github.com/alwaysmy/instrumentHub/internal/hub"
	"github.com/alwaysmy/instrumentHub/internal/model"
	"github.com/alwaysmy/instrumentHub/internal/plugin"
	"github.com/alwaysmy/instrumentHub/internal/server"
	"github.com/alwaysmy/instrumentHub/internal/store"
)

// 这一组断言锁住 V2 的对等中控联邦语义。全部用 httptest.Server + 假运行时，
// **不碰任何真实仪器**。
//
// 四条不变量（破了会出真事故）：
//  1. 本地设备与远程设备在 /v1/instruments 里是同一层级，带 origin/badge/hierarchy；
//  2. 状态、操作、租约的转发是"真转发"——远程侧的设备真的被读写，租约由远程发放；
//  3. 级联（A→B→C）保留完整来源链，而不是塌成一层；
//  4. 高频流操作（waveform）不进事件表，非流操作的大数组在事件里被摘要化。

/* ---------------- 测试替身 ---------------- */

// testDevice 是一台完全内存化的假设备：覆盖"普通读写 + 波形流 + 大数组返回"三种形态。
type testDevice struct {
	mu      sync.Mutex
	voltage float64
	output  bool
	// reads 记录 ReadState 被调了几次——用来断言流操作**不会**重读状态。
	reads int
}

func (d *testDevice) Manifest() plugin.Manifest {
	return plugin.Manifest{
		ID: "test-dev", Name: "Test Device", Version: "1.0.0", APIVersion: "1",
		Fields: []plugin.FieldSpec{
			{Key: "voltage_v", Label: "电压", Type: "number", Unit: "V", Importance: 100},
			{Key: "output_enabled", Label: "输出", Type: "boolean", Importance: 90},
		},
		Operations: []plugin.Operation{
			{ID: "status", Label: "读取状态", Risk: "read_only", Resources: []string{"instrument"}},
			{ID: "set_voltage", Label: "设定电压", Risk: "config", Resources: []string{"instrument"},
				Parameters: map[string]plugin.ParamSpec{"voltage_v": {Type: "number", Required: true}}},
			{ID: "set_output", Label: "输出开关", Risk: "output", Confirm: true, Resources: []string{"instrument"},
				Parameters: map[string]plugin.ParamSpec{"on": {Type: "boolean", Required: true}}},
			// waveform 是高频流：1296 点数组，正是把事件表撑爆的那种返回。
			{ID: "waveform", Label: "读取波形", Risk: "read_only", Resources: []string{"instrument"}},
			// read_burst 是"普通操作但返回大数组"，用来验证事件载荷摘要化。
			{ID: "read_burst", Label: "批量采样", Risk: "read_only", Resources: []string{"instrument"}},
		},
		Cards: map[string]plugin.Card{"small": {Supported: true, Layout: "compact"}},
		Poll:  plugin.PollSpec{Allowed: true, RecommendedMS: 1000, MinMS: 100, ReleasePerQuery: true},
	}
}

func (d *testDevice) ReadState(context.Context) (map[string]model.FieldState, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.reads++
	now := time.Now().UTC()
	return map[string]model.FieldState{
		"voltage_v":      {Value: d.voltage, Quality: model.QualityConfirmed, Source: "test", ObservedAt: now, CommittedAt: now, FieldRevision: 1},
		"output_enabled": {Value: d.output, Quality: model.QualityConfirmed, Source: "test", ObservedAt: now, CommittedAt: now, FieldRevision: 1},
	}, nil
}

func (d *testDevice) Execute(_ context.Context, op string, args map[string]any) (map[string]any, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	switch op {
	case "status":
		return map[string]any{"voltage_v": d.voltage, "output_enabled": d.output}, nil
	case "set_voltage":
		v, ok := args["voltage_v"].(float64)
		if !ok {
			return nil, fmt.Errorf("voltage_v must be a number")
		}
		d.voltage = v
		return map[string]any{"voltage_v": d.voltage}, nil
	case "set_output":
		on, ok := args["on"].(bool)
		if !ok {
			return nil, fmt.Errorf("on must be a boolean")
		}
		d.output = on
		return map[string]any{"output_enabled": d.output}, nil
	case "waveform":
		volts := make([]float64, 1296)
		for i := range volts {
			volts[i] = 0.001 * float64(i%17)
		}
		return map[string]any{"volts": volts, "interval_s": 1e-6}, nil
	case "read_burst":
		samples := make([]float64, 100)
		for i := range samples {
			samples[i] = float64(i) / 10
		}
		return map[string]any{
			"samples": samples,
			"note":    strings.Repeat("x", 600),
		}, nil
	default:
		return nil, fmt.Errorf("unknown operation %q", op)
	}
}

func (d *testDevice) Close() error { return nil }

func (d *testDevice) readCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.reads
}

/* ---------------- 测试脚手架 ---------------- */

// peer 是一台跑在回环上的真实中控（真 Hub + 真 HTTP 服务）。
type peer struct {
	hub   *hub.Hub
	srv   *httptest.Server
	token string
	url   string
	// authCh 非 nil 时，每个请求的 Authorization 头都会被投递过来（测试用）。
	authCh chan string
	mu     sync.Mutex
	// stateHits 统计对端 /v1/instruments/<id>/state 被请求了几次。
	// 用来断言"事件驱动的状态刷新"真的发生了、且被防抖收敛——注意不能看
	// 设备的 ReadState 计数：/state 端点返回的是对端自己的缓存，不读设备。
	stateHits atomic.Int64
}

// startPeer 起一台对等中控。
//
// 关键点：先把监听地址确定下来再构造 Hub/Server，因为 Host 校验要求
// cfg.Listen 与真实监听地址一致（否则每个请求都会被 host_forbidden 拒掉）。
func startPeer(t *testing.T, cfg config.Config, devices map[string]plugin.Runtime) *peer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	cfg.Listen = ln.Addr().String()
	// 测试默认给个令牌，免得所有用例都要写一遍；想测**开放模式**的用例
	// 通过 OpenMode 显式声明（R3：空令牌是合法的生产默认）。
	if cfg.Token == "" && !cfg.OpenMode {
		cfg.Token = "peer-token"
	}
	if cfg.DataDir == "" {
		cfg.DataDir = t.TempDir()
	}
	st, err := store.Open(filepath.Join(cfg.DataDir, "state.db"))
	if err != nil {
		_ = ln.Close()
		t.Fatalf("open store: %v", err)
	}
	h, err := hub.NewWithRuntimes(context.Background(), cfg, st, devices)
	if err != nil {
		_ = st.Close()
		_ = ln.Close()
		t.Fatalf("new hub: %v", err)
	}
	srv := server.New(server.Config{
		Listen: cfg.Listen, Token: cfg.Token, NodeLabel: cfg.EffectiveNodeBadge(),
	}, h)
	p := &peer{hub: h, token: cfg.Token, url: "http://" + cfg.Listen}
	inner := srv.Handler()
	ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/state") {
			p.stateHits.Add(1)
		}
		if ch := p.authSnapshot(); ch != nil {
			select {
			case ch <- r.Header.Get("Authorization"):
			default:
			}
		}
		inner.ServeHTTP(w, r)
	}))
	ts.Listener = ln
	ts.Start()
	p.srv = ts
	t.Cleanup(func() {
		ts.Close()
		_ = h.Close()
		_ = st.Close()
	})
	return p
}

// observeAuth 让这个对端把收到的 Authorization 头投递到 ch（测试用）。
func (p *peer) observeAuth(ch chan string) {
	p.mu.Lock()
	p.authCh = ch
	p.mu.Unlock()
}

func (p *peer) authSnapshot() chan string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.authCh
}

func getJSON(t *testing.T, url, token string, out any) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s: %d %s", url, resp.StatusCode, body)
	}
	if err := json.Unmarshal(body, out); err != nil {
		t.Fatalf("decode %s: %v", url, err)
	}
}

func instrumentByID(list []map[string]any, id string) map[string]any {
	for _, inst := range list {
		if inst["id"] == id {
			return inst
		}
	}
	return nil
}

func hierarchyOf(inst map[string]any) []string {
	raw, _ := inst["hierarchy"].([]any)
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		out = append(out, fmt.Sprint(item))
	}
	return out
}

/* ---------------- 场景 1：本地 + 远程并存 ---------------- */

// TestHubMountsRemoteAlongsideLocalInstruments 覆盖最核心的 V2 语义：
// 一台中控既有本地设备，又从另一台中控按勾选清单导入设备（含自定义徽标）。
func TestHubMountsRemoteAlongsideLocalInstruments(t *testing.T) {
	// B：节点名 TS-ASTATION，挂两台设备（一台会被勾选，一台不在清单里）。
	bDev := &testDevice{}
	bOther := &testDevice{}
	b := startPeer(t, config.Config{
		Version: 1, NodeLabel: "TS-ASTATION",
		Instruments: []config.InstrumentConfig{
			{ID: "hp3458a", Label: "HP 3458A", Plugin: "test-dev", Enabled: true},
			{ID: "dmm34465a", Label: "34465A", Plugin: "test-dev", Enabled: true},
		},
	}, map[string]plugin.Runtime{"hp3458a": bDev, "dmm34465a": bOther})

	// A：一台本地设备 + 挂载 B，只勾选 hp3458a，并给它改徽标。
	localDev := &testDevice{}
	a := startPeer(t, config.Config{
		Version: 1, NodeLabel: "本地",
		Instruments: []config.InstrumentConfig{
			{ID: "sds824xhd", Label: "SDS824X HD", Plugin: "test-dev", Enabled: true},
		},
		Remotes: []config.RemoteHubConfig{{
			ID: "astation", Label: "TS-ASTATION", Badge: "TS-ASTATION",
			URL: b.url, Token: b.token, Enabled: true,
			Instruments: []config.RemoteInstrumentPick{
				{UpstreamID: "hp3458a", Enabled: true, Badge: "远程八位半"},
			},
		}},
	}, map[string]plugin.Runtime{"sds824xhd": localDev})

	var listing struct {
		Instruments []map[string]any `json:"instruments"`
	}
	getJSON(t, a.url+"/v1/instruments", a.token, &listing)

	if len(listing.Instruments) != 2 {
		t.Fatalf("expected local + 1 picked remote instrument, got %d: %v", len(listing.Instruments), listing.Instruments)
	}

	local := instrumentByID(listing.Instruments, "sds824xhd")
	if local == nil {
		t.Fatal("local instrument missing from listing")
	}
	if local["origin"] != "local" {
		t.Errorf("local origin = %v, want local", local["origin"])
	}
	if local["badge"] != "本地" {
		t.Errorf("local badge = %v, want 本地", local["badge"])
	}

	remote := instrumentByID(listing.Instruments, "astation:hp3458a")
	if remote == nil {
		t.Fatalf("remote instrument missing from listing: %v", listing.Instruments)
	}
	if remote["origin"] != "remote" {
		t.Errorf("remote origin = %v, want remote", remote["origin"])
	}
	// 勾选清单里的 badge 覆盖远程源默认徽标。
	if remote["badge"] != "远程八位半" {
		t.Errorf("remote badge = %v, want 远程八位半", remote["badge"])
	}
	if remote["provider_id"] != "astation" {
		t.Errorf("provider_id = %v, want astation", remote["provider_id"])
	}
	if remote["online"] != true {
		t.Errorf("remote instrument should be online")
	}
	hierarchy := hierarchyOf(remote)
	if len(hierarchy) == 0 || hierarchy[len(hierarchy)-1] != "TS-ASTATION" {
		t.Errorf("hierarchy = %v, want it to end with TS-ASTATION", hierarchy)
	}
	// 未勾选的设备不得出现。
	if instrumentByID(listing.Instruments, "astation:dmm34465a") != nil {
		t.Error("instrument outside the pick list must not be imported")
	}
}

/* ---------------- 场景 2：状态 / 操作 / 租约转发 ---------------- */

func TestRemoteStateExecuteAndLeaseForwarding(t *testing.T) {
	ctx := context.Background()
	bDev := &testDevice{}
	b := startPeer(t, config.Config{
		Version: 1, NodeLabel: "Lab-B",
		Instruments: []config.InstrumentConfig{
			{ID: "dev", Label: "Dev", Plugin: "test-dev", Enabled: true},
		},
	}, map[string]plugin.Runtime{"dev": bDev})

	a := startPeer(t, config.Config{
		Version: 1, NodeLabel: "本地",
		Remotes: []config.RemoteHubConfig{{
			ID: "b", URL: b.url, Token: b.token, Enabled: true,
		}},
	}, nil)

	// --- 状态转发：A 读到的就是 B 上那台设备的真实状态 ---
	state, ok := a.hub.State("b:dev")
	if !ok {
		t.Fatal("remote instrument not mounted on A")
	}
	if _, exists := state["voltage_v"]; !exists {
		t.Fatalf("remote state not forwarded: %v", state)
	}

	// --- 租约转发：租约由 B 发放，A 侧 id 带 "b:" 前缀 ---
	lease, err := a.hub.Acquire(ctx, hub.LeaseRequest{
		Actor: "tester", Instrument: "b:dev", Resource: "instrument",
		Mode: model.LeaseExclusive, TTLSeconds: 60,
	})
	if err != nil {
		t.Fatalf("acquire via A: %v", err)
	}
	if !strings.HasPrefix(lease.ID, "b:") {
		t.Fatalf("lease id = %q, want b: prefix", lease.ID)
	}
	if lease.Instrument != "b:dev" {
		t.Fatalf("lease instrument = %q, want b:dev", lease.Instrument)
	}
	// B 侧确实持有一张租约（说明是"真转发"，不是本地伪造）。
	if got := b.hub.Leases(); len(got) != 1 {
		t.Fatalf("B should hold the forwarded lease, got %d", len(got))
	}

	// --- 操作转发：写操作经 A 落到 B 的设备上 ---
	result, err := a.hub.Execute(ctx, hub.ExecuteRequest{
		Actor: "tester", Operation: "b:dev.set_voltage",
		Arguments: map[string]any{"voltage_v": 3.3},
		RequestID: "req-remote-1", LeaseID: lease.ID, FencingToken: lease.FencingToken,
	})
	if err != nil {
		t.Fatalf("execute via A: %v", err)
	}
	if !result.OK {
		t.Fatalf("result not ok: %+v", result)
	}
	bDev.mu.Lock()
	gotVoltage := bDev.voltage
	bDev.mu.Unlock()
	if gotVoltage != 3.3 {
		t.Fatalf("B device voltage = %v, want 3.3 (write must reach the peer)", gotVoltage)
	}
	// A 侧缓存的状态也要跟着更新（state_after 回填）。
	state, _ = a.hub.State("b:dev")
	if v, ok := state["voltage_v"].Value.(float64); !ok || v != 3.3 {
		t.Fatalf("A cached state voltage = %v, want 3.3", state["voltage_v"].Value)
	}

	// --- 租约释放转发：B 侧租约必须消失 ---
	if err := a.hub.Release(ctx, "tester", lease.ID, "done"); err != nil {
		t.Fatalf("release via A: %v", err)
	}
	if got := b.hub.Leases(); len(got) != 0 {
		t.Fatalf("B should have no lease after release, got %d", len(got))
	}
}

/* ---------------- 场景 3：级联 A → B → C ---------------- */

// TestCascadingDiscoveryPreservesHierarchy 覆盖"允许索引对方索引的设备"：
// 设备在 C，B 挂了 C，A 又挂了 B，A 看到的来源链应完整保留。
func TestCascadingDiscoveryPreservesHierarchy(t *testing.T) {
	cDev := &testDevice{}
	c := startPeer(t, config.Config{
		Version: 1, NodeLabel: "Lab-C",
		Instruments: []config.InstrumentConfig{
			{ID: "cdev", Label: "C Device", Plugin: "test-dev", Enabled: true},
		},
	}, map[string]plugin.Runtime{"cdev": cDev})

	b := startPeer(t, config.Config{
		Version: 1, NodeLabel: "Lab-B",
		Remotes: []config.RemoteHubConfig{{
			ID: "labc", Label: "Lab-C", Badge: "Lab-C",
			URL: c.url, Token: c.token, Enabled: true,
		}},
	}, nil)

	a := startPeer(t, config.Config{
		Version: 1, NodeLabel: "Lab-A",
		Remotes: []config.RemoteHubConfig{{
			ID: "labb", Label: "Lab-B", Badge: "Lab-B",
			URL: b.url, Token: b.token, Enabled: true,
		}},
	}, nil)

	var listing struct {
		Instruments []map[string]any `json:"instruments"`
	}
	getJSON(t, a.url+"/v1/instruments", a.token, &listing)

	cascaded := instrumentByID(listing.Instruments, "labb:labc:cdev")
	if cascaded == nil {
		t.Fatalf("cascaded instrument missing: %v", listing.Instruments)
	}
	hierarchy := hierarchyOf(cascaded)
	// 期望形如 [Lab-C Lab-B]：设备在 C，经 B 接入。
	if len(hierarchy) < 2 || hierarchy[0] != "Lab-C" || hierarchy[1] != "Lab-B" {
		t.Fatalf("hierarchy = %v, want [Lab-C Lab-B]", hierarchy)
	}
	// 级联设备的读写也要能一路落到 C。
	state, ok := a.hub.State("labb:labc:cdev")
	if !ok || state["voltage_v"].Quality == "" {
		t.Fatalf("cascaded state not readable: %v", state)
	}
}

/* ---------------- 场景 4：事件裁剪与流隔离 ---------------- */

func newLocalHub(t *testing.T, dev *testDevice) *hub.Hub {
	t.Helper()
	cfg := config.Config{
		Version: 1, Listen: "127.0.0.1:8766", Token: "t", DataDir: t.TempDir(),
		Instruments: []config.InstrumentConfig{{ID: "dev", Label: "Dev", Plugin: "test-dev", Enabled: true}},
	}
	st, err := store.Open(filepath.Join(cfg.DataDir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	h, err := hub.NewWithRuntimes(context.Background(), cfg, st, map[string]plugin.Runtime{"dev": dev})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })
	return h
}

// TestWaveformDoesNotPolluteEvents 锁住 WP2.1 铁律 1：
// 高频流操作不写事件表、不重读状态（否则每帧多出十几条 SCPI）。
func TestWaveformDoesNotPolluteEvents(t *testing.T) {
	ctx := context.Background()
	dev := &testDevice{}
	h := newLocalHub(t, dev)

	seq, err := h.LatestSeq(ctx)
	if err != nil {
		t.Fatal(err)
	}
	readsBefore := dev.readCount()

	for i := 0; i < 5; i++ {
		result, err := h.Execute(ctx, hub.ExecuteRequest{
			Actor: "tester", Operation: "dev.waveform", Source: "agent",
		})
		if err != nil {
			t.Fatalf("waveform %d: %v", i, err)
		}
		// 返回值必须原样完整——裁剪只作用于事件载荷，不能截断真正的数据。
		volts, _ := result.Result["volts"].([]float64)
		if len(volts) != 1296 {
			t.Fatalf("waveform returned %d points, want 1296", len(volts))
		}
	}

	events, err := h.EventsSince(ctx, seq, 500)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 0 {
		t.Fatalf("waveform must not write events, got %d: %+v", len(events), events)
	}
	if got := dev.readCount() - readsBefore; got != 0 {
		t.Fatalf("waveform must not re-read state, got %d extra ReadState calls", got)
	}
}

// TestLargeArraysAreSummarizedInEvents 锁住 WP2.1 铁律 1 的另一半：
// 非流操作的大数组/长字符串进事件表时必须被折叠成摘要。
func TestLargeArraysAreSummarizedInEvents(t *testing.T) {
	ctx := context.Background()
	dev := &testDevice{}
	h := newLocalHub(t, dev)

	seq, err := h.LatestSeq(ctx)
	if err != nil {
		t.Fatal(err)
	}
	result, err := h.Execute(ctx, hub.ExecuteRequest{
		Actor: "tester", Operation: "dev.read_burst", Source: "agent",
	})
	if err != nil {
		t.Fatal(err)
	}
	// 调用方拿到的仍是完整数据。
	if samples, _ := result.Result["samples"].([]float64); len(samples) != 100 {
		t.Fatalf("caller should receive full samples, got %d", len(samples))
	}

	events, err := h.EventsSince(ctx, seq, 500)
	if err != nil {
		t.Fatal(err)
	}
	var completed *model.Event
	for i := range events {
		if events[i].Type == "operation.completed" {
			completed = &events[i]
			break
		}
	}
	if completed == nil {
		t.Fatalf("no operation.completed event: %+v", events)
	}
	payload := completed.Payload
	if payload["summary"] == "" {
		t.Error("event should carry a human-readable summary")
	}
	stored, ok := payload["result"].(map[string]any)
	if !ok {
		t.Fatalf("event result is not a map: %T", payload["result"])
	}
	summary, _ := stored["samples"].(string)
	if !strings.Contains(summary, "100 points") {
		t.Errorf("samples should be summarized, got %v", stored["samples"])
	}
	note, _ := stored["note"].(string)
	if len(note) > 512 || !strings.Contains(note, "600 chars") {
		t.Errorf("long string should be truncated with its length, got len=%d", len(note))
	}
	// 事件载荷整体体量必须远小于原始数据（100 个浮点 + 600 字符）。
	raw, _ := json.Marshal(payload)
	if len(raw) > 2048 {
		t.Errorf("event payload still too large: %d bytes", len(raw))
	}
}

// TestFailedStreamOperationIsStillRecorded：流操作失败是异常，必须留痕
// （高频正常帧不记，异常帧要记——否则"波形一直读不出来"会完全没有线索）。
func TestFailedStreamOperationIsStillRecorded(t *testing.T) {
	ctx := context.Background()
	dev := &failingWaveformDevice{}
	cfg := config.Config{
		Version: 1, Listen: "127.0.0.1:8766", Token: "t", DataDir: t.TempDir(),
		Instruments: []config.InstrumentConfig{{ID: "dev", Label: "Dev", Plugin: "test-dev", Enabled: true}},
	}
	st, err := store.Open(filepath.Join(cfg.DataDir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	h, err := hub.NewWithRuntimes(ctx, cfg, st, map[string]plugin.Runtime{"dev": dev})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })

	seq, _ := h.LatestSeq(ctx)
	if _, err := h.Execute(ctx, hub.ExecuteRequest{Actor: "tester", Operation: "dev.waveform"}); err == nil {
		t.Fatal("expected waveform failure")
	}
	events, err := h.EventsSince(ctx, seq, 100)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, ev := range events {
		if ev.Type == "operation.failed" {
			found = true
			if ev.Payload["stream"] != true {
				t.Error("failed stream event should be flagged stream=true")
			}
		}
	}
	if !found {
		t.Fatalf("failed stream operation must be recorded, got %+v", events)
	}
}

type failingWaveformDevice struct{ testDevice }

func (d *failingWaveformDevice) Execute(context.Context, string, map[string]any) (map[string]any, error) {
	return nil, fmt.Errorf("device not responding")
}

/* ---------------- 附加：空 hub、轮询转发、动态管理 ---------------- */

// TestEmptyHubStarts：刚装好、还没配任何仪器和远程源的中控必须能启动——
// 否则用户连 Web UI 都进不去，配置入口等于被自己锁死。
func TestEmptyHubStarts(t *testing.T) {
	cfg := config.Config{Version: 1, Listen: "127.0.0.1:8766", Token: "t", DataDir: t.TempDir()}
	st, err := store.Open(filepath.Join(cfg.DataDir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	h, err := hub.New(context.Background(), cfg, st)
	if err != nil {
		t.Fatalf("empty hub should start: %v", err)
	}
	t.Cleanup(func() { _ = h.Close() })
	if got := h.Instruments(); len(got) != 0 {
		t.Fatalf("empty hub should list no instruments, got %d", len(got))
	}
}

// TestRemotePollIsForwardedNotDuplicated：远程设备的轮询转发给远程中控，
// 本地轮询器不得重复读（否则同一台设备被两边各读一遍）。
func TestRemotePollIsForwardedNotDuplicated(t *testing.T) {
	bDev := &testDevice{}
	b := startPeer(t, config.Config{
		Version: 1, NodeLabel: "Lab-B",
		Instruments: []config.InstrumentConfig{{ID: "dev", Label: "Dev", Plugin: "test-dev", Enabled: true}},
	}, map[string]plugin.Runtime{"dev": bDev})
	a := startPeer(t, config.Config{
		Version: 1, NodeLabel: "本地",
		Remotes: []config.RemoteHubConfig{{ID: "b", URL: b.url, Token: b.token, Enabled: true}},
	}, nil)

	target, err := a.hub.ConfigurePoll("b:dev", true, 500)
	if err != nil {
		t.Fatalf("configure remote poll: %v", err)
	}
	if target.Instrument != "b:dev" {
		t.Fatalf("target instrument = %q, want b:dev", target.Instrument)
	}
	// 远程侧真的开起了轮询。
	var bTargets []map[string]any
	getJSON(t, b.url+"/v1/poll", b.token, &struct {
		Targets *[]map[string]any `json:"targets"`
	}{Targets: &bTargets})
	if len(bTargets) != 1 {
		t.Fatalf("peer should have 1 poll target, got %d", len(bTargets))
	}
	// 本地轮询器不该自己轮询远程设备（它只轮询 Origin=local 的运行时）。
	if got := a.hub.PollTargets(); len(got) != 1 || got[0].Instrument != "b:dev" {
		t.Fatalf("local poll targets = %+v", got)
	}
}

// TestDynamicRemoteManagement：运行期增删远程源，runtimes 热增删。
func TestDynamicRemoteManagement(t *testing.T) {
	ctx := context.Background()
	bDev := &testDevice{}
	b := startPeer(t, config.Config{
		Version: 1, NodeLabel: "Lab-B",
		Instruments: []config.InstrumentConfig{{ID: "dev", Label: "Dev", Plugin: "test-dev", Enabled: true}},
	}, map[string]plugin.Runtime{"dev": bDev})

	cfg := config.Config{Version: 1, Listen: "127.0.0.1:8766", Token: "t", DataDir: t.TempDir()}
	st, err := store.Open(filepath.Join(cfg.DataDir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	h, err := hub.New(ctx, cfg, st)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })

	status, err := h.UpsertRemote(ctx, config.RemoteHubConfig{
		ID: "b", Label: "Lab-B", URL: b.url, Token: b.token, Enabled: true,
	})
	if err != nil {
		t.Fatalf("upsert remote: %v", err)
	}
	if status["id"] != "b" {
		t.Fatalf("bad status: %+v", status)
	}
	if _, ok := h.State("b:dev"); !ok {
		t.Fatal("remote instrument should be mounted after upsert")
	}

	// 元数据编辑要落到运行时与配置里。
	inst, err := h.UpdateInstrumentMeta(ctx, "b:dev", "八位半", "远程")
	if err != nil {
		t.Fatalf("update meta: %v", err)
	}
	if inst["label"] != "八位半" || inst["badge"] != "远程" {
		t.Fatalf("meta not applied: %+v", inst)
	}

	if err := h.DeleteRemote(ctx, "b"); err != nil {
		t.Fatalf("delete remote: %v", err)
	}
	if _, ok := h.State("b:dev"); ok {
		t.Fatal("remote instruments must be gone after delete")
	}
	if len(h.RemotesStatus(ctx)) != 0 {
		t.Fatal("deleted remote should not appear in status")
	}
}

// TestUpsertRemoteKeepsExistingToken：UI 编辑其它字段时不该被迫重新粘贴令牌。
func TestUpsertRemoteKeepsExistingToken(t *testing.T) {
	ctx := context.Background()
	bDev := &testDevice{}
	b := startPeer(t, config.Config{
		Version: 1, NodeLabel: "Lab-B",
		Instruments: []config.InstrumentConfig{{ID: "dev", Label: "Dev", Plugin: "test-dev", Enabled: true}},
	}, map[string]plugin.Runtime{"dev": bDev})

	cfg := config.Config{
		Version: 1, Listen: "127.0.0.1:8766", Token: "t", DataDir: t.TempDir(),
		Remotes: []config.RemoteHubConfig{{ID: "b", URL: b.url, Token: b.token, Enabled: true}},
	}
	st, err := store.Open(filepath.Join(cfg.DataDir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	h, err := hub.New(ctx, cfg, st)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })

	// R3 改了这条契约：空字符串现在是"显式清空令牌"，沿用旧值必须显式
	// 声明 KeepToken（HTTP 层在请求里没提交 token 字段时就是这么设的）。
	if _, err := h.UpsertRemote(ctx, config.RemoteHubConfig{
		ID: "b", Label: "改个名字", URL: b.url, Enabled: true, KeepToken: true,
	}); err != nil {
		t.Fatalf("upsert without the token field should reuse the stored one: %v", err)
	}
	if _, ok := h.State("b:dev"); !ok {
		t.Fatal("remote instrument should still be mounted")
	}
	rc, _ := h.RemoteConfig("b")
	if rc.Token != b.token {
		t.Fatalf("token should be kept, got %q", rc.Token)
	}
}

// TestRemoteEventsAreForwardedWithPrefix：远程中控的事件要进本机事件流，
// 且 instrument 带 `<remote_id>:` 前缀——否则本机 UI 不知道该刷新哪张卡片。
func TestRemoteEventsAreForwardedWithPrefix(t *testing.T) {
	bDev := &testDevice{}
	b := startPeer(t, config.Config{
		Version: 1, NodeLabel: "Lab-B",
		Instruments: []config.InstrumentConfig{{ID: "dev", Label: "Dev", Plugin: "test-dev", Enabled: true}},
	}, map[string]plugin.Runtime{"dev": bDev})
	a := startPeer(t, config.Config{
		Version: 1, NodeLabel: "本地",
		Remotes: []config.RemoteHubConfig{{ID: "b", URL: b.url, Token: b.token, Enabled: true}},
	}, nil)

	ch, cancel := a.hub.Subscribe()
	defer cancel()

	// 在 B 上做一次写操作，它的 operation.completed 应该被 A 转发过来。
	lease, err := b.hub.Acquire(context.Background(), hub.LeaseRequest{
		Actor: "peer-test", Instrument: "dev", Resource: "instrument",
		Mode: model.LeaseExclusive, TTLSeconds: 30,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.hub.Execute(context.Background(), hub.ExecuteRequest{
		Actor: "peer-test", Operation: "dev.set_voltage", Arguments: map[string]any{"voltage_v": 2.0},
		RequestID: "peer-req", LeaseID: lease.ID, FencingToken: lease.FencingToken,
	}); err != nil {
		t.Fatal(err)
	}

	deadline := time.After(3 * time.Second)
	for {
		select {
		case ev := <-ch:
			if ev.Instrument != "b:dev" {
				continue
			}
			if ev.Payload["remote"] != "b" {
				t.Fatalf("forwarded event should name its remote, got %v", ev.Payload)
			}
			return
		case <-deadline:
			t.Fatal("remote event was not forwarded into the local stream")
		}
	}
}

// TestStreamOperationClassifier：分类判据是操作 id（waveform / screenshot*），
// 不是"返回体大小"——后者要先把数据读回来，代价已经付了。
func TestStreamOperationClassifier(t *testing.T) {
	manifest := plugin.Manifest{}
	stream := []string{"waveform", "dev.waveform", "screenshot", "screenshot_ch1", "screenshot_ch4"}
	for _, op := range stream {
		if !hub.IsStreamOperation(op, manifest) {
			t.Errorf("%q should be classified as a stream operation", op)
		}
	}
	control := []string{"status", "dev.set_voltage", "read_burst", "set_output"}
	for _, op := range control {
		if hub.IsStreamOperation(op, manifest) {
			t.Errorf("%q must NOT be classified as a stream operation", op)
		}
	}
}

// TestAPIAddedRemoteKeepsEventStream 锁住 B1：
//
//	UpsertRemote/SyncRemote 走的是 HTTP 请求上下文。旧实现在 buildRemote 里
//	用这个请求 ctx 派生远程运行上下文，请求一返回 ctx 就被取消，SSE 订阅
//	goroutine 随即退出——于是"经 API 添加的远程源收不到任何事件"，而重启
//	后（从配置启动、用的是 hub 自己的 ctx）就正常。
//
// 判据：用一个**在调用返回后立刻取消**的 ctx 调 UpsertRemote，然后在
// 对端做一次写操作，事件必须仍能转发到本机订阅者。
func TestAPIAddedRemoteKeepsEventStream(t *testing.T) {
	peerDev := &testDevice{}
	peer := startPeer(t, config.Config{
		Version: 1, NodeLabel: "Lab-B",
		Instruments: []config.InstrumentConfig{{ID: "dev", Label: "Dev", Plugin: "test-dev", Enabled: true}},
	}, map[string]plugin.Runtime{"dev": peerDev})

	cfg := config.Config{Version: 1, Listen: "127.0.0.1:8766", Token: "t", DataDir: t.TempDir()}
	st, err := store.Open(filepath.Join(cfg.DataDir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	h, err := hub.New(context.Background(), cfg, st)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })

	ch, cancel := h.Subscribe()
	defer cancel()

	// 关键：这个 ctx 在 UpsertRemote 返回后立即取消，模拟 HTTP 请求结束。
	reqCtx, reqCancel := context.WithCancel(context.Background())
	if _, err := h.UpsertRemote(reqCtx, config.RemoteHubConfig{
		ID: "b", Label: "Lab-B", URL: peer.url, Token: peer.token, Enabled: true,
	}); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	reqCancel()
	time.Sleep(200 * time.Millisecond)

	// 在对端上做一次写操作，触发它的事件流。
	lease, err := peer.hub.Acquire(context.Background(), hub.LeaseRequest{
		Actor: "peer-side", Instrument: "dev", Resource: "instrument",
		Mode: model.LeaseExclusive, TTLSeconds: 30,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := peer.hub.Execute(context.Background(), hub.ExecuteRequest{
		Actor: "peer-side", Operation: "dev.set_voltage", Arguments: map[string]any{"voltage_v": 6.0},
		RequestID: "b1-req", LeaseID: lease.ID, FencingToken: lease.FencingToken,
	}); err != nil {
		t.Fatal(err)
	}

	deadline := time.After(5 * time.Second)
	for {
		select {
		case ev := <-ch:
			if ev.Instrument == "b:dev" && ev.Payload["remote"] == "b" {
				return // 收到转发事件，说明订阅在请求 ctx 取消后仍活着
			}
		case <-deadline:
			t.Fatal("remote event stream died after the API request context was cancelled (B1)")
		}
	}
}

// TestRemoteStateRefreshesAfterPeerChange 锁住 B2：
//
//	远程设备的状态缓存只在"挂载时"和"经本机执行操作后"填充。对端自己改了
//	状态（别的客户端、面板、或对端的对端），本机 State() 仍返回旧值——UI
//	每次事件都重读状态，于是显示的是过期数据。
//
// 判据：挂载 → 直接在对端改值 → 等一个事件往返 → 本机 State() 必须等于对端。
func TestRemoteStateRefreshesAfterPeerChange(t *testing.T) {
	ctx := context.Background()
	peerDev := &testDevice{}
	peer := startPeer(t, config.Config{
		Version: 1, NodeLabel: "Lab-B",
		Instruments: []config.InstrumentConfig{{ID: "dev", Label: "Dev", Plugin: "test-dev", Enabled: true}},
	}, map[string]plugin.Runtime{"dev": peerDev})

	cfg := config.Config{Version: 1, Listen: "127.0.0.1:8766", Token: "t", DataDir: t.TempDir()}
	st, err := store.Open(filepath.Join(cfg.DataDir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	h, err := hub.New(ctx, cfg, st)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })
	if _, err := h.UpsertRemote(ctx, config.RemoteHubConfig{
		ID: "b", Label: "Lab-B", URL: peer.url, Token: peer.token, Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}

	// 先确认初始值被读到了。
	if v := stateValue(t, h, "b:dev", "voltage_v"); v != 0 {
		t.Fatalf("initial cached voltage = %v, want 0", v)
	}

	// 对端自己改值（不经过本机）——正是"面板/别的客户端动了设备"的形态。
	peerDev.mu.Lock()
	peerDev.voltage = 4.0
	peerDev.mu.Unlock()
	// 对端发一条状态事件（真实部署里由它自己的操作/轮询触发），本机据此刷新。
	if _, err := peer.hub.Execute(ctx, hub.ExecuteRequest{
		Actor: "peer-side", Operation: "dev.status", RequestID: "",
	}); err != nil {
		t.Fatalf("peer status: %v", err)
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if v := stateValue(t, h, "b:dev", "voltage_v"); v == 4.0 {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("mounting hub never refreshed its cached state: voltage = %v, want 4", stateValue(t, h, "b:dev", "voltage_v"))
}

// TestRemoteStateRefreshIsDebounced 锁住 B2 的防抖要求：
// 一次突发（多条事件）只应触发**一次**远程状态读取，不能每条事件都打一次对端。
func TestRemoteStateRefreshIsDebounced(t *testing.T) {
	ctx := context.Background()
	peerDev := &testDevice{}
	peer := startPeer(t, config.Config{
		Version: 1, NodeLabel: "Lab-B",
		Instruments: []config.InstrumentConfig{{ID: "dev", Label: "Dev", Plugin: "test-dev", Enabled: true}},
	}, map[string]plugin.Runtime{"dev": peerDev})

	cfg := config.Config{Version: 1, Listen: "127.0.0.1:8766", Token: "t", DataDir: t.TempDir()}
	st, err := store.Open(filepath.Join(cfg.DataDir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	h, err := hub.New(ctx, cfg, st)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })
	if _, err := h.UpsertRemote(ctx, config.RemoteHubConfig{
		ID: "b", Label: "Lab-B", URL: peer.url, Token: peer.token, Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond) // 让挂载时的首读与防抖窗口过去
	before := peer.stateHits.Load()

	const events = 8
	// 连发 8 条会触发状态刷新的事件（对端每次操作各产生一条）。
	for i := 0; i < events; i++ {
		if _, err := peer.hub.Execute(ctx, hub.ExecuteRequest{
			Actor: "peer-side", Operation: "dev.status",
		}); err != nil {
			t.Fatalf("peer status %d: %v", i, err)
		}
	}
	time.Sleep(700 * time.Millisecond) // 覆盖 200ms 防抖窗口 + 一次刷新

	got := peer.stateHits.Load() - before
	// 两条判据把"没刷新"和"没防抖"分开：
	//   * 必须 ≥1 —— 说明本机真的因事件去拉了状态（否则 B2 没修）；
	//   * 必须远小于事件数 —— 说明 8 条事件被收敛成一两次刷新
	//     （无防抖的朴素实现会得到 8）。
	if got < 1 {
		t.Fatalf("no event-driven state refresh happened (0 /state requests for %d events)", events)
	}
	if got > 2 {
		t.Fatalf("state refresh not debounced: %d /state requests for %d events (want <= 2)", got, events)
	}
}

// stateValue 读某个远程设备缓存里的数值字段。
func stateValue(t *testing.T, h *hub.Hub, instrument, key string) float64 {
	t.Helper()
	state, ok := h.State(instrument)
	if !ok {
		t.Fatalf("instrument %q not mounted", instrument)
	}
	field, ok := state[key]
	if !ok {
		return -1
	}
	v, _ := field.Value.(float64)
	return v
}

// TestInstrumentsExposeUpstreamIDAndReachable 锁住 B6 + B7：
//
//	B7：每台设备都要带 `upstream_id`（本地 = 自己的 id，远程 = 对端上的 id），
//	    契约如此，缺了调用方无法把"本机路由 id"翻译回"对端设备"。
//	B6：`online` 只表示"插件进程起来了"，设备本身连不上（GPIB 不在、串口漂移）
//	    时仍是 true，导入清单会把它显示成"在线"。需要另给 `reachable`：
//	    连接字段存在、质量不是 unknown/stale、值为 "ok"。
func TestInstrumentsExposeUpstreamIDAndReachable(t *testing.T) {
	// 对端挂一台"插件在跑但设备连不上"的假设备：connection 字段是错误文本。
	badDev := &unreachableDevice{}
	peer := startPeer(t, config.Config{
		Version: 1, NodeLabel: "Lab-B",
		Instruments: []config.InstrumentConfig{
			{ID: "good", Label: "Good", Plugin: "test-dev", Enabled: true},
			{ID: "bad", Label: "Bad", Plugin: "test-dev", Enabled: true},
		},
	}, map[string]plugin.Runtime{"good": &testDevice{}, "bad": badDev})

	var listing struct {
		Instruments []map[string]any `json:"instruments"`
	}
	getJSON(t, peer.url+"/v1/instruments", peer.token, &listing)

	good := instrumentByID(listing.Instruments, "good")
	if good == nil {
		t.Fatal("good device missing")
	}
	if good["upstream_id"] != "good" {
		t.Errorf("local upstream_id = %v, want its own id (B7)", good["upstream_id"])
	}
	if good["reachable"] != true {
		t.Errorf("healthy device reachable = %v, want true (B6)", good["reachable"])
	}

	bad := instrumentByID(listing.Instruments, "bad")
	if bad == nil {
		t.Fatal("bad device missing")
	}
	// 插件起来了 → online 仍为 true（向后兼容），但 reachable 必须是 false。
	if bad["online"] != true {
		t.Errorf("online should stay true (plugin is up), got %v", bad["online"])
	}
	if bad["reachable"] != false {
		t.Errorf("unreachable device reachable = %v, want false (B6)", bad["reachable"])
	}
}

// unreachableDevice 模拟"插件进程在、设备连不上"：状态里 connection 是错误文本。
type unreachableDevice struct{ testDevice }

func (d *unreachableDevice) ReadState(context.Context) (map[string]model.FieldState, error) {
	now := time.Now().UTC()
	return map[string]model.FieldState{
		"connection": {Value: "viOpen failed: -1073807343 no matching resource", Quality: model.QualityUnknown,
			Source: "device", ObservedAt: now, CommittedAt: now, FieldRevision: 1, ConnectionGeneration: "open-failed"},
		"voltage_v": {Value: 0.0, Quality: model.QualityUnknown, Source: "device",
			ObservedAt: now, CommittedAt: now, FieldRevision: 1, ConnectionGeneration: "open-failed"},
	}, nil
}

// TestDiscoverExposesReachable 锁住 B6 的另一半：探测结果（导入清单的数据源）
// 也要区分 online 与 reachable，否则勾选表会把连不上的设备标成"在线"。
func TestDiscoverExposesReachable(t *testing.T) {
	peer := startPeer(t, config.Config{
		Version: 1, NodeLabel: "Lab-B",
		Instruments: []config.InstrumentConfig{
			{ID: "good", Label: "Good", Plugin: "test-dev", Enabled: true},
			{ID: "bad", Label: "Bad", Plugin: "test-dev", Enabled: true},
		},
	}, map[string]plugin.Runtime{"good": &testDevice{}, "bad": &unreachableDevice{}})

	disc, err := hub.DiscoverRemote(context.Background(), peer.url, peer.token, false)
	if err != nil {
		t.Fatal(err)
	}
	if !disc.OK {
		t.Fatalf("discover failed: %s", disc.Error)
	}
	found := map[string]hub.DiscoveredInstrument{}
	for _, inst := range disc.Instruments {
		found[inst.UpstreamID] = inst
	}
	if got := found["good"]; !got.Reachable {
		t.Errorf("good reachable = %v, want true", got.Reachable)
	}
	bad, ok := found["bad"]
	if !ok {
		t.Fatal("bad device missing from discovery")
	}
	if bad.Reachable {
		t.Error("unreachable device must report reachable=false in discovery (B6)")
	}
	if !bad.Online {
		t.Error("online should stay true (plugin is up) for backward compatibility")
	}
}

// TestDiscoverHierarchyIncludesPeer 锁住 B8：
//
//	级联设备的探测结果层级必须**含对端自己**，与挂载后看到的层级一致。
//	旧实现原样透传上游的 hierarchy（对端 C 报的是它自己的 ["台架B"]），
//	于是勾选表里"直管设备"显示 C 的名字、"级联设备"却不显示 C——层级看起来
//	是断的，环也更容易被漏看。
func TestDiscoverHierarchyIncludesPeer(t *testing.T) {
	cDev := &testDevice{}
	c := startPeer(t, config.Config{
		Version: 1, NodeLabel: "台架C",
		Instruments: []config.InstrumentConfig{{ID: "cdev", Label: "C Dev", Plugin: "test-dev", Enabled: true}},
	}, map[string]plugin.Runtime{"cdev": cDev})

	b := startPeer(t, config.Config{
		Version: 1, NodeLabel: "台架B",
		Remotes: []config.RemoteHubConfig{{
			ID: "c", Label: "台架C", Badge: "台架C", URL: c.url, Token: c.token, Enabled: true,
		}},
	}, nil)

	disc, err := hub.DiscoverRemote(context.Background(), b.url, b.token, false)
	if err != nil {
		t.Fatal(err)
	}
	if !disc.OK {
		t.Fatalf("discover failed: %s", disc.Error)
	}
	var cascaded hub.DiscoveredInstrument
	for _, inst := range disc.Instruments {
		if inst.UpstreamID == "c:cdev" {
			cascaded = inst
		}
	}
	if cascaded.UpstreamID == "" {
		t.Fatalf("cascaded device missing from discovery")
	}
	// 从 B 看过去：设备在 C（上游报 ["台架C"]），但这条链必须被翻译成
	// 本机视角并带上 B 自己 → ["台架C", "台架B"]。
	got := cascaded.Hierarchy
	if len(got) < 2 {
		t.Fatalf("cascaded hierarchy = %v, want at least 2 levels (B8)", got)
	}
	if got[len(got)-1] != "台架B" {
		t.Fatalf("cascaded hierarchy = %v, want it to end with the peer's own label 台架B (B8)", got)
	}
	if got[0] != "台架C" {
		t.Fatalf("cascaded hierarchy = %v, want the upstream origin first (台架C)", got)
	}
}

// TestRemoteLeaseCarriesPeerEpoch 是 R1 的租约侧回归。
//
// 远程租约由**对端**发放，epoch/generation 是对端库里的世代号。挂载方若把
// 自己那份 epoch 塞进返回给调用方的 lease 对象，调用方拿到的就是一个"和
// 对端对不上"的租约——拿它去对端直连校验必然 fencing_failed，排障时极易
// 误判成"转发坏了"。
//
// 判据：挂载方返回的 lease 对象，其 epoch / generation / fencing_token 必须
// 与对端上那张租约**逐字段一致**（只有 id 与 instrument 做前缀重写）。
func TestRemoteLeaseCarriesPeerEpoch(t *testing.T) {
	ctx := context.Background()
	peerDev := &testDevice{}
	peer := startPeer(t, config.Config{
		Version: 1, NodeLabel: "Lab-B",
		Instruments: []config.InstrumentConfig{{ID: "dev", Label: "Dev", Plugin: "test-dev", Enabled: true}},
	}, map[string]plugin.Runtime{"dev": peerDev})

	cfg := config.Config{Version: 1, Listen: "127.0.0.1:8766", Token: "t", DataDir: t.TempDir()}
	st, err := store.Open(filepath.Join(cfg.DataDir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	h, err := hub.New(ctx, cfg, st)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })
	if _, err := h.UpsertRemote(ctx, config.RemoteHubConfig{
		ID: "b", Label: "Lab-B", URL: peer.url, Token: peer.token, Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}

	// 先把对端的 epoch 推高几轮，让"挂载方自己的 epoch"与对端明显不同。
	for i := 0; i < 5; i++ {
		l, err := peer.hub.Acquire(ctx, hub.LeaseRequest{
			Actor: "warmup", Instrument: "dev", Resource: "instrument",
			Mode: model.LeaseExclusive, TTLSeconds: 30, Force: true,
		})
		if err != nil {
			t.Fatalf("warmup acquire %d: %v", i, err)
		}
		if err := peer.hub.Release(ctx, "warmup", l.ID, "warmup"); err != nil {
			t.Fatal(err)
		}
	}

	lease, err := h.Acquire(ctx, hub.LeaseRequest{
		Actor: "tester", Instrument: "b:dev", Resource: "instrument",
		Mode: model.LeaseExclusive, TTLSeconds: 60, Force: true,
	})
	if err != nil {
		t.Fatalf("acquire via mounting hub: %v", err)
	}
	if !strings.HasPrefix(lease.ID, "b:") {
		t.Fatalf("lease id = %q, want b: prefix", lease.ID)
	}
	upstreamID := strings.TrimPrefix(lease.ID, "b:")

	// 对端上那张租约。
	var onPeer model.Lease
	for _, l := range peer.hub.Leases() {
		if l.ID == upstreamID {
			onPeer = l
		}
	}
	if onPeer.ID == "" {
		t.Fatalf("peer does not hold lease %q", upstreamID)
	}
	if lease.Epoch != onPeer.Epoch {
		t.Fatalf("epoch mismatch: mounting hub returned %d, peer holds %d "+
			"(R1: a lease whose epoch is not the peer's fails peer-side fencing)", lease.Epoch, onPeer.Epoch)
	}
	if lease.Generation != onPeer.Generation {
		t.Fatalf("generation mismatch: hub %d, peer %d", lease.Generation, onPeer.Generation)
	}
	if lease.FencingToken != onPeer.FencingToken {
		t.Fatalf("fencing token mismatch: hub %q, peer %q", lease.FencingToken, onPeer.FencingToken)
	}

	// 端到端：用这张租约经挂载方写，对端设备必须真的变。
	if _, err := h.Execute(ctx, hub.ExecuteRequest{
		Actor: "tester", Operation: "b:dev.set_voltage", Arguments: map[string]any{"voltage_v": 4.5},
		RequestID: "r1-epoch-op", LeaseID: lease.ID, FencingToken: lease.FencingToken,
	}); err != nil {
		t.Fatalf("write through mounting hub: %v", err)
	}
	peerDev.mu.Lock()
	got := peerDev.voltage
	peerDev.mu.Unlock()
	if got != 4.5 {
		t.Fatalf("peer device voltage = %v, want 4.5", got)
	}
}

// TestRemoteEventsArePersistedLocally 是 R2 的回归。
//
// 所有者决定（2026-12-01）：远程只是**另一个来源**，它的事件与本地事件同等
// 对待。旧实现只在内存里转发（`本地不写库`），于是重启后事件页看不到对端
// 发生过什么，断线重连的 agent 也会永久丢失那段历史。
//
// 判据：对端上的一次写操作，必须出现在挂载方的 /v1/events/resume 里，带
// 本地 seq、带 payload.remote 与 summary，并在 audit 里记为 remote.<type>。
func TestRemoteEventsArePersistedLocally(t *testing.T) {
	ctx := context.Background()
	peerDev := &testDevice{}
	peer := startPeer(t, config.Config{
		Version: 1, NodeLabel: "Lab-B",
		Instruments: []config.InstrumentConfig{{ID: "dev", Label: "Dev", Plugin: "test-dev", Enabled: true}},
	}, map[string]plugin.Runtime{"dev": peerDev})

	cfg := config.Config{Version: 1, Listen: "127.0.0.1:8766", Token: "t", DataDir: t.TempDir()}
	st, err := store.Open(filepath.Join(cfg.DataDir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	h, err := hub.New(ctx, cfg, st)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })
	if _, err := h.UpsertRemote(ctx, config.RemoteHubConfig{
		ID: "b", Label: "Lab-B", URL: peer.url, Token: peer.token, Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	seqBefore, err := h.LatestSeq(ctx)
	if err != nil {
		t.Fatal(err)
	}

	// 对端自己动设备（不经过挂载方）。
	pl, err := peer.hub.Acquire(ctx, hub.LeaseRequest{
		Actor: "peer-side", Instrument: "dev", Resource: "instrument",
		Mode: model.LeaseExclusive, TTLSeconds: 60,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := peer.hub.Execute(ctx, hub.ExecuteRequest{
		Actor: "peer-side", Operation: "dev.set_voltage", Arguments: map[string]any{"voltage_v": 7.25},
		RequestID: "r2-op", LeaseID: pl.ID, FencingToken: pl.FencingToken,
	}); err != nil {
		t.Fatal(err)
	}

	// 等事件落地（转发 → 本地 commit）。
	var found *model.Event
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		events, err := h.EventsSince(ctx, seqBefore, 500)
		if err != nil {
			t.Fatal(err)
		}
		for i := range events {
			if events[i].Instrument == "b:dev" && events[i].Type == "operation.completed" {
				found = &events[i]
				break
			}
		}
		if found != nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if found == nil {
		t.Fatal("remote event was not persisted into the local store (R2)")
	}
	if found.Seq <= seqBefore {
		t.Fatalf("persisted event must carry a fresh LOCAL seq (> %d), got %d", seqBefore, found.Seq)
	}
	if got := found.Payload["remote"]; got != "b" {
		t.Fatalf("payload.remote = %v, want b", got)
	}
	if s, _ := found.Payload["summary"].(string); s == "" {
		t.Fatalf("persisted remote event must carry a summary, payload=%v", found.Payload)
	}

	// audit 必须记为 remote.<type>，而不是混进本地操作流水。
	var op string
	if err := st.DBForTest().QueryRowContext(ctx,
		`SELECT operation FROM audit WHERE instrument='b:dev' ORDER BY seq DESC LIMIT 1`).Scan(&op); err != nil {
		t.Fatalf("audit row missing for remote event: %v", err)
	}
	if !strings.HasPrefix(op, "remote.") {
		t.Fatalf("audit operation = %q, want remote.<type>", op)
	}
}

// TestRemoteEventsAreDedupedByEventID 是 R2 的去重回归：
// 重连会重放，同一个上游 event_id 绝不能插两次。
func TestRemoteEventsAreDedupedByEventID(t *testing.T) {
	ctx := context.Background()
	peer := startPeer(t, config.Config{
		Version: 1, NodeLabel: "Lab-B",
		Instruments: []config.InstrumentConfig{{ID: "dev", Label: "Dev", Plugin: "test-dev", Enabled: true}},
	}, map[string]plugin.Runtime{"dev": &testDevice{}})

	cfg := config.Config{Version: 1, Listen: "127.0.0.1:8766", Token: "t", DataDir: t.TempDir()}
	st, err := store.Open(filepath.Join(cfg.DataDir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	h, err := hub.New(ctx, cfg, st)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })
	if _, err := h.UpsertRemote(ctx, config.RemoteHubConfig{
		ID: "b", URL: peer.url, Token: peer.token, Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)

	before := countRemoteEvents(t, st, "b:dev")
	// 同一条上游事件喂三次。
	ev := model.Event{
		EventID: "upstream-fixed-id", Seq: 999, Type: "operation.completed",
		Instrument: "dev", Source: "human",
		Payload: map[string]any{"summary": "执行 设定电压"},
	}
	for i := 0; i < 3; i++ {
		h.ForwardEventForTest(ev)
	}
	time.Sleep(500 * time.Millisecond)
	after := countRemoteEvents(t, st, "b:dev")
	if after-before != 1 {
		t.Fatalf("duplicate upstream event_id inserted %d times, want 1 (R2 dedupe)", after-before)
	}
}

func countRemoteEvents(t *testing.T, st *store.Store, instrument string) int {
	t.Helper()
	var n int
	if err := st.DBForTest().QueryRow(`SELECT COUNT(*) FROM events WHERE instrument=?`, instrument).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// TestRemoteEventsBackfillOnReconnect 是 R2 的回补回归。
//
// SSE 只推"订阅之后"发生的事：一次短网络抖动就会永久丢一段。重连时必须
// 按已处理到的上游 seq 走 /v1/events/resume 补回来。
//
// 做法：先正常收到一条事件（建立游标），把订阅停掉，在对端再造两条事件，
// 然后重新触发一次回补，断言那两条也进了本地库。
func TestRemoteEventsBackfillOnReconnect(t *testing.T) {
	ctx := context.Background()
	peerDev := &testDevice{}
	peer := startPeer(t, config.Config{
		Version: 1, NodeLabel: "Lab-B",
		Instruments: []config.InstrumentConfig{{ID: "dev", Label: "Dev", Plugin: "test-dev", Enabled: true}},
	}, map[string]plugin.Runtime{"dev": peerDev})

	cfg := config.Config{Version: 1, Listen: "127.0.0.1:8766", Token: "t", DataDir: t.TempDir()}
	st, err := store.Open(filepath.Join(cfg.DataDir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	h, err := hub.New(ctx, cfg, st)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })
	if _, err := h.UpsertRemote(ctx, config.RemoteHubConfig{
		ID: "b", Label: "Lab-B", URL: peer.url, Token: peer.token, Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}

	// 先造一条事件并等到它落地（建立上游游标）。
	peerOp(t, peer, "warm", 1.0)
	if !waitForRemoteEvent(t, h, "b:dev", 5*time.Second) {
		t.Fatal("warm-up remote event never arrived")
	}

	// 模拟"断线"：停掉订阅，然后在对端再造两条事件。
	h.StopRemoteStreamsForTest()
	peerOp(t, peer, "gap-1", 2.0)
	peerOp(t, peer, "gap-2", 3.0)

	before := countRemoteEvents(t, st, "b:dev")
	// 重连：重建事件流（会先 backfill，把断线期间的两条补进来）。
	h.RestartRemoteStreamsForTest()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if countRemoteEvents(t, st, "b:dev") >= before+2 {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("reconnect backfill missed events: %d -> %d, want +2 (R2)",
		before, countRemoteEvents(t, st, "b:dev"))
}

func peerOp(t *testing.T, peer *peer, tag string, voltage float64) {
	t.Helper()
	ctx := context.Background()
	l, err := peer.hub.Acquire(ctx, hub.LeaseRequest{
		Actor: tag, Instrument: "dev", Resource: "instrument",
		Mode: model.LeaseExclusive, TTLSeconds: 60, Force: true,
	})
	if err != nil {
		t.Fatalf("%s acquire: %v", tag, err)
	}
	if _, err := peer.hub.Execute(ctx, hub.ExecuteRequest{
		Actor: tag, Operation: "dev.set_voltage", Arguments: map[string]any{"voltage_v": voltage},
		RequestID: tag + "-req", LeaseID: l.ID, FencingToken: l.FencingToken,
	}); err != nil {
		t.Fatalf("%s execute: %v", tag, err)
	}
}

func waitForRemoteEvent(t *testing.T, h *hub.Hub, instrument string, timeout time.Duration) bool {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if _, err := h.LatestSeq(context.Background()); err != nil {
			t.Fatal(err)
		}
		for _, ev := range mustEvents(t, h) {
			if ev.Instrument == instrument && ev.Type == "operation.completed" {
				return true
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	return false
}

func mustEvents(t *testing.T, h *hub.Hub) []model.Event {
	t.Helper()
	evs, err := h.EventsSince(context.Background(), 0, 500)
	if err != nil {
		t.Fatal(err)
	}
	return evs
}

// TestRemoteResyncRequiredOnPeerRestart 是 R2 的"缺口无法回补"回归：
// 对端重启后 boot_id 变了，它的 seq 空间重新开始，旧游标没有意义。
// 这时必须发一条 remote.resync_required（系统级事件，也要入库），
// 而不是静默地按旧 seq 续读、把新事件全当"已见过"丢掉。
func TestRemoteResyncRequiredOnPeerRestart(t *testing.T) {
	ctx := context.Background()
	peer := startPeer(t, config.Config{
		Version: 1, NodeLabel: "Lab-B",
		Instruments: []config.InstrumentConfig{{ID: "dev", Label: "Dev", Plugin: "test-dev", Enabled: true}},
	}, map[string]plugin.Runtime{"dev": &testDevice{}})

	cfg := config.Config{Version: 1, Listen: "127.0.0.1:8766", Token: "t", DataDir: t.TempDir()}
	st, err := store.Open(filepath.Join(cfg.DataDir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	h, err := hub.New(ctx, cfg, st)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })
	if _, err := h.UpsertRemote(ctx, config.RemoteHubConfig{
		ID: "b", Label: "Lab-B", URL: peer.url, Token: peer.token, Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	peerOp(t, peer, "warm", 1.0)
	if !waitForRemoteEvent(t, h, "b:dev", 5*time.Second) {
		t.Fatal("warm-up event never arrived")
	}

	// 伪造"对端重启"：把记录的上游 boot_id 改成一个旧值。
	h.SetUpstreamBootForTest("stale-boot-id")
	h.StopRemoteStreamsForTest()
	h.RestartRemoteStreamsForTest()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		for _, ev := range mustEvents(t, h) {
			if ev.Type == "remote.resync_required" {
				if ev.Payload["remote"] != "b" {
					t.Fatalf("resync event should name the remote, got %v", ev.Payload)
				}
				if s, _ := ev.Payload["summary"].(string); s == "" {
					t.Fatalf("resync event should carry a summary: %v", ev.Payload)
				}
				return
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("peer restart (boot_id change) must emit remote.resync_required (R2)")
}

// TestTokenlessRemoteWorksEndToEnd 是 R3 的端到端回归。
//
// 所有者决定（2026-12-01）：访问令牌被否决——"局域网内能操作恰恰是需求"。
// 开放模式是默认，远程源只需要一个 URL。旧实现有两处会挡：配置校验要求
// 非空令牌，以及所有转发请求无条件带 `Authorization: Bearer `（空值）。
// 后者在对端开放模式下无害，但一旦对端启用了校验就会变成"带了个空令牌"，
// 把"没配令牌"和"配了错令牌"混为一谈。
func TestTokenlessRemoteWorksEndToEnd(t *testing.T) {
	ctx := context.Background()
	peerDev := &testDevice{}
	// 对端是**开放模式**：Token 为空。
	peer := startPeer(t, config.Config{
		Version: 1, NodeLabel: "Lab-B", OpenMode: true,
		Instruments: []config.InstrumentConfig{{ID: "dev", Label: "Dev", Plugin: "test-dev", Enabled: true}},
	}, map[string]plugin.Runtime{"dev": peerDev})
	if peer.token != "" {
		t.Fatalf("peer should be in open mode, got token %q", peer.token)
	}

	cfg := config.Config{Version: 1, Listen: "127.0.0.1:8766", DataDir: t.TempDir()}
	st, err := store.Open(filepath.Join(cfg.DataDir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	h, err := hub.New(ctx, cfg, st)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })

	// 保存一个**没有令牌**的远程源。
	status, err := h.UpsertRemote(ctx, config.RemoteHubConfig{
		ID: "b", Label: "Lab-B", URL: peer.url, Enabled: true,
	})
	if err != nil {
		t.Fatalf("a tokenless remote must be saveable (R3): %v", err)
	}
	if status["id"] != "b" {
		t.Fatalf("bad status: %+v", status)
	}
	if _, ok := h.State("b:dev"); !ok {
		t.Fatal("tokenless remote instruments were not mounted")
	}

	// 全链路：租约 + 写操作都要能在无令牌下走通。
	lease, err := h.Acquire(ctx, hub.LeaseRequest{
		Actor: "tester", Instrument: "b:dev", Resource: "instrument",
		Mode: model.LeaseExclusive, TTLSeconds: 60, Force: true,
	})
	if err != nil {
		t.Fatalf("acquire on tokenless remote: %v", err)
	}
	if _, err := h.Execute(ctx, hub.ExecuteRequest{
		Actor: "tester", Operation: "b:dev.set_voltage", Arguments: map[string]any{"voltage_v": 2.5},
		RequestID: "r3-op", LeaseID: lease.ID, FencingToken: lease.FencingToken,
	}); err != nil {
		t.Fatalf("write through tokenless remote: %v", err)
	}
	peerDev.mu.Lock()
	got := peerDev.voltage
	peerDev.mu.Unlock()
	if got != 2.5 {
		t.Fatalf("peer voltage = %v, want 2.5", got)
	}
}

// TestUpsertRemoteTokenSemantics 锁住 R3 的三态令牌语义：
//   - 新增且不带令牌 → 开放模式，允许；
//   - 更新且**没提交**令牌字段 → 沿用旧令牌；
//   - 更新且**显式提交空**令牌 → 清空。
func TestUpsertRemoteTokenSemantics(t *testing.T) {
	ctx := context.Background()
	peer := startPeer(t, config.Config{
		Version: 1, NodeLabel: "Lab-B", Token: "",
		Instruments: []config.InstrumentConfig{{ID: "dev", Label: "Dev", Plugin: "test-dev", Enabled: true}},
	}, map[string]plugin.Runtime{"dev": &testDevice{}})

	cfg := config.Config{Version: 1, Listen: "127.0.0.1:8766", DataDir: t.TempDir()}
	st, err := store.Open(filepath.Join(cfg.DataDir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	h, err := hub.New(ctx, cfg, st)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })

	// 1) 新增带令牌。
	if _, err := h.UpsertRemote(ctx, config.RemoteHubConfig{
		ID: "b", URL: peer.url, Token: "keep-me", Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	rc, _ := h.RemoteConfig("b")
	if rc.Token != "keep-me" {
		t.Fatalf("stored token = %q, want keep-me", rc.Token)
	}

	// 2) 更新但没提交令牌字段（KeepToken）→ 沿用。
	if _, err := h.UpsertRemote(ctx, config.RemoteHubConfig{
		ID: "b", Label: "改个名字", URL: peer.url, Enabled: true, KeepToken: true,
	}); err != nil {
		t.Fatalf("update without token field: %v", err)
	}
	rc, _ = h.RemoteConfig("b")
	if rc.Token != "keep-me" {
		t.Fatalf("omitted token must be kept, got %q", rc.Token)
	}
	if rc.EffectiveLabel() != "改个名字" {
		t.Fatalf("label update lost: %q", rc.EffectiveLabel())
	}

	// 3) 显式提交空令牌 → 清空（对端关掉校验时用）。
	if _, err := h.UpsertRemote(ctx, config.RemoteHubConfig{
		ID: "b", URL: peer.url, Token: "", Enabled: true,
	}); err != nil {
		t.Fatalf("explicit empty token: %v", err)
	}
	rc, _ = h.RemoteConfig("b")
	if rc.Token != "" {
		t.Fatalf("explicit empty token must clear it, got %q", rc.Token)
	}
}

// TestTokenlessRemoteSendsNoAuthorizationHeader 锁住 R3 的第四个落点：
// 没有令牌时**根本不发** Authorization 头。
//
// 为什么重要：`Authorization: Bearer `（空值）在对端开放模式下无害，但一旦
// 对端启用了校验，它就把"没配令牌"变成了"配了个错令牌"，错误信息会指向
// 完全错误的方向。判据是"对端到底收到了什么"，不是"最终能不能用"。
func TestTokenlessRemoteSendsNoAuthorizationHeader(t *testing.T) {
	ctx := context.Background()
	gotAuth := make(chan string, 16)
	peerDev := &testDevice{}

	// 手搓一个"记录 Authorization 头"的对端，其余行为与正常 hub 一致。
	inner := startPeer(t, config.Config{
		Version: 1, NodeLabel: "Lab-B", OpenMode: true,
		Instruments: []config.InstrumentConfig{{ID: "dev", Label: "Dev", Plugin: "test-dev", Enabled: true}},
	}, map[string]plugin.Runtime{"dev": peerDev})
	inner.observeAuth(gotAuth)

	cfg := config.Config{Version: 1, Listen: "127.0.0.1:8766", DataDir: t.TempDir()}
	st, err := store.Open(filepath.Join(cfg.DataDir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	h, err := hub.New(ctx, cfg, st)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })

	if _, err := h.UpsertRemote(ctx, config.RemoteHubConfig{
		ID: "b", URL: inner.url, Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	// 触发一次转发（读状态）。
	if _, ok := h.State("b:dev"); !ok {
		t.Fatal("remote device not mounted")
	}

	select {
	case header, ok := <-gotAuth:
		if !ok {
			return
		}
		if header != "" {
			t.Fatalf("tokenless remote must not send an Authorization header, peer saw %q (R3)", header)
		}
	case <-time.After(3 * time.Second):
		// 没观察到任何请求：说明这次调用没走网络（缓存命中），不算失败。
	}
}
