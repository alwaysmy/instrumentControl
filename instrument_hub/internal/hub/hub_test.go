package hub

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alwaysmy/instrumentHub/internal/config"
	"github.com/alwaysmy/instrumentHub/internal/model"
	"github.com/alwaysmy/instrumentHub/internal/store"
)

func testHub(t *testing.T) *Hub {
	t.Helper()
	cfg := config.Config{Version: 1, Listen: "127.0.0.1:8766", Token: "token", DataDir: t.TempDir(), Instruments: []config.InstrumentConfig{{ID: "fake-psu", Label: "Fake", Plugin: "fake-psu", Enabled: true}}}
	st, err := store.Open(filepath.Join(cfg.DataDir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	h, err := New(context.Background(), cfg, st)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })
	return h
}

func TestLeaseFencingAndIdempotency(t *testing.T) {
	ctx := context.Background()
	h := testHub(t)
	lease, err := h.Acquire(ctx, LeaseRequest{Actor: "agent-a", Instrument: "fake-psu", Resource: "instrument", Mode: model.LeaseExclusive, TTLSeconds: 30})
	if err != nil {
		t.Fatal(err)
	}
	req := ExecuteRequest{Actor: "agent-a", Operation: "fake-psu.set_output", Arguments: map[string]any{"on": true}, RequestID: "req-1", LeaseID: lease.ID, FencingToken: lease.FencingToken, Confirm: true}
	first, err := h.Execute(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	second, err := h.Execute(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if first.Seq != second.Seq || first.StateAfter["output_enabled"] != true {
		t.Fatalf("idempotency failed: %#v %#v", first, second)
	}
	req.RequestID = "req-2"
	req.FencingToken = "wrong"
	if _, err := h.Execute(ctx, req); err == nil {
		t.Fatal("expected fencing failure")
	}
}

func TestSharedLeaseCannotWrite(t *testing.T) {
	ctx := context.Background()
	h := testHub(t)
	lease, err := h.Acquire(ctx, LeaseRequest{Actor: "agent", Instrument: "fake-psu", Resource: "instrument", Mode: model.LeaseShared, TTLSeconds: 30})
	if err != nil {
		t.Fatal(err)
	}
	_, err = h.Execute(ctx, ExecuteRequest{Actor: "agent", Operation: "fake-psu.set_output", Arguments: map[string]any{"on": true}, RequestID: "shared-1", LeaseID: lease.ID, FencingToken: lease.FencingToken, Confirm: true})
	if err == nil || err.Error() != "exclusive_lease_required_for_write" {
		t.Fatalf("expected exclusive lease requirement, got %v", err)
	}
}

func TestConfirmAndLeaseRequired(t *testing.T) {
	ctx := context.Background()
	h := testHub(t)
	if _, err := h.Execute(ctx, ExecuteRequest{Actor: "agent", Operation: "fake-psu.set_output", Arguments: map[string]any{"on": true}, RequestID: "r"}); err == nil {
		t.Fatal("expected lease or confirm failure")
	}
	lease, err := h.Acquire(ctx, LeaseRequest{Actor: "agent", Instrument: "fake-psu", Resource: "instrument", TTLSeconds: 30})
	if err != nil {
		t.Fatal(err)
	}
	_, err = h.Execute(ctx, ExecuteRequest{Actor: "agent", Operation: "fake-psu.set_output", Arguments: map[string]any{"on": true}, RequestID: "r2", LeaseID: lease.ID, FencingToken: lease.FencingToken})
	if err == nil || err.Error() != "confirm_required" {
		t.Fatalf("expected confirm_required, got %v", err)
	}
}

// TestFencingTokenInvalidatedByNewLease 是 fencing 的核心回归：
// 同一资源上发了新租约后，旧租约的 token 必须立刻失效，否则"失联 agent 迟到的写命令"
// 会盖掉新持有者的设置。
func TestFencingTokenInvalidatedByNewLease(t *testing.T) {
	ctx := context.Background()
	h := testHub(t)

	first, err := h.Acquire(ctx, LeaseRequest{Actor: "agent-a", Instrument: "fake-psu", Resource: "instrument", Mode: model.LeaseExclusive, TTLSeconds: 60})
	if err != nil {
		t.Fatalf("acquire first: %v", err)
	}
	second, err := h.Acquire(ctx, LeaseRequest{Actor: "agent-a", Instrument: "fake-psu", Resource: "instrument", Mode: model.LeaseExclusive, TTLSeconds: 60})
	if err != nil {
		t.Fatalf("acquire second: %v", err)
	}
	if first.ID == second.ID {
		t.Fatal("second acquire should create a new lease")
	}

	// 旧 token 必须被拒
	_, err = h.Execute(ctx, ExecuteRequest{
		Actor: "agent-a", Operation: "fake-psu.set_voltage", Arguments: map[string]any{"voltage_v": 1.0},
		RequestID: "req-old", LeaseID: first.ID, FencingToken: first.FencingToken,
	})
	if err == nil {
		t.Fatal("stale fencing token should be rejected")
	}
	if !strings.Contains(err.Error(), "fencing") {
		t.Fatalf("unexpected error: %v", err)
	}

	// 新 token 必须通过
	if _, err := h.Execute(ctx, ExecuteRequest{
		Actor: "agent-a", Operation: "fake-psu.set_voltage", Arguments: map[string]any{"voltage_v": 2.0},
		RequestID: "req-new", LeaseID: second.ID, FencingToken: second.FencingToken,
	}); err != nil {
		t.Fatalf("current lease should be accepted: %v", err)
	}
}

// TestForceTakeoverPreemptsHolder 覆盖人类强占：force=true 能顶掉别人的租约，
// 被顶掉的 token 立刻失效，且留下 lease.preempted 事件。
func TestForceTakeoverPreemptsHolder(t *testing.T) {
	ctx := context.Background()
	h := testHub(t)

	held, err := h.Acquire(ctx, LeaseRequest{Actor: "agent-a", Instrument: "fake-psu", Resource: "instrument", Mode: model.LeaseExclusive, TTLSeconds: 60})
	if err != nil {
		t.Fatal(err)
	}
	// 未带 force 的他人租约申请必须被拒
	if _, err := h.Acquire(ctx, LeaseRequest{Actor: "agent-b", Instrument: "fake-psu", Resource: "instrument", Mode: model.LeaseExclusive, TTLSeconds: 60}); err == nil {
		t.Fatal("should reject without force")
	}
	taken, err := h.Acquire(ctx, LeaseRequest{Actor: "human", Instrument: "fake-psu", Resource: "instrument", Mode: model.LeaseExclusive, TTLSeconds: 60, Force: true})
	if err != nil {
		t.Fatalf("force takeover: %v", err)
	}
	if _, err := h.Execute(ctx, ExecuteRequest{
		Actor: "agent-a", Operation: "fake-psu.set_voltage", Arguments: map[string]any{"voltage_v": 1.0},
		RequestID: "req-a", LeaseID: held.ID, FencingToken: held.FencingToken,
	}); err == nil {
		t.Fatal("preempted lease must not be able to write")
	}
	if _, err := h.Execute(ctx, ExecuteRequest{
		Actor: "human", Operation: "fake-psu.set_voltage", Arguments: map[string]any{"voltage_v": 3.0},
		RequestID: "req-h", LeaseID: taken.ID, FencingToken: taken.FencingToken,
	}); err != nil {
		t.Fatalf("new holder should write: %v", err)
	}
}

// TestHubPrunesOnStartupAndSchedulesHourly 锁住 B11 的运行时接线：
//
//	裁剪不能只是"有个函数没人调"。启动时必须跑一次（清掉上次遗留的
//	波形转储），之后每小时跑一次。策略来自配置，且越界值被抬到安全下限。
func TestHubPrunesOnStartupAndSchedulesHourly(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	cfg := config.Config{
		Version: 1, Listen: "127.0.0.1:8766", Token: "t", DataDir: dir,
		Instruments:        []config.InstrumentConfig{{ID: "fake-psu", Label: "F", Plugin: "fake-psu", Enabled: true}},
		EventRetentionRows: 1000, // 最小合法值
		EventRetentionDays: 14,
	}
	st, err := store.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	// 先灌超过保留上限的事件（模拟"上一版留下的波形转储"）。
	const seed = 1200
	for i := 0; i < seed; i++ {
		if _, err := st.Commit(ctx, store.StateChange{
			Instrument: "fake-psu",
			Event:      model.Event{Type: "state.polled", Instrument: "fake-psu", Source: "test"},
			Audit:      map[string]any{"actor": "test", "operation": "state.polled"},
		}); err != nil {
			t.Fatal(err)
		}
	}

	h, err := New(ctx, cfg, st)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })

	latest, err := h.LatestSeq(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// 判据必须看**库里还剩多少**，不能只看 LatestEvents 的返回长度——
	// 那个函数自带 1000 条上限，无论裁没裁都会返回 1000 条（这条测试
	// 一开始就踩了这个坑：去掉裁剪它照样"通过"）。
	//
	// 正确判据：最老的存活 seq 必须已经被推高。灌了 seed 条、保留 keep 条，
	// 裁剪后最老的一条应当 ≥ seed-keep 附近；没裁剪则是 1。
	var oldest, count int64
	if err := st.DBForTest().QueryRowContext(ctx,
		`SELECT COALESCE(MIN(seq),0), COUNT(*) FROM events`).Scan(&oldest, &count); err != nil {
		t.Fatal(err)
	}
	if count > int64(cfg.EventRetentionRows)+50 {
		t.Fatalf("startup prune did not run: %d rows left (limit %d)", count, cfg.EventRetentionRows)
	}
	// seed=1200、keep=1000：裁剪后最老 seq 至少被推到 200 以上。
	if oldest < seed-int64(cfg.EventRetentionRows)-50 {
		t.Fatalf("oldest surviving seq = %d, want >= ~%d (prune should drop the oldest rows)",
			oldest, seed-int64(cfg.EventRetentionRows)-50)
	}
	// 保留的必须是最新的：最大 seq 仍是 latest。
	if count == 0 {
		t.Fatal("prune deleted everything")
	}
	var maxSeq int64
	if err := st.DBForTest().QueryRowContext(ctx, `SELECT MAX(seq) FROM events`).Scan(&maxSeq); err != nil {
		t.Fatal(err)
	}
	if maxSeq != latest {
		t.Fatalf("prune dropped the newest event: max %d, latest %d", maxSeq, latest)
	}
}

// TestHubPruneIntervalIsHourly 锁住"每小时一次"的调度（而不是只在启动时跑）。
func TestHubPruneIntervalIsHourly(t *testing.T) {
	if got := eventPruneInterval; got != time.Hour {
		t.Fatalf("event prune interval = %v, want 1h", got)
	}
}
