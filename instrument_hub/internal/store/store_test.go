package store

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alwaysmy/instrumentHub/internal/model"
)

func TestCommitLoadAndReplay(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Now().UTC()
	event, err := st.Commit(ctx, StateChange{
		Instrument: "fake",
		Fields:     map[string]model.FieldState{"output_enabled": {Value: true, Quality: model.QualityConfirmed, Source: "test", ObservedAt: now, FieldRevision: 1, ConnectionGeneration: "g1"}},
		Event:      model.Event{Type: "state.changed", Instrument: "fake", Source: "test", Payload: map[string]any{"field": "output_enabled"}},
		Audit:      map[string]any{"actor": "test", "operation": "set_output"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if event.Seq == 0 || event.BootID != st.BootID() {
		t.Fatalf("bad event: %#v", event)
	}
	state, err := st.LoadState(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if state["fake"]["output_enabled"].Value != true {
		t.Fatalf("bad state: %#v", state)
	}
	events, err := st.EventsSince(ctx, 0, 10)
	if err != nil || len(events) != 1 || events[0].Seq != event.Seq {
		t.Fatalf("bad replay: %#v %v", events, err)
	}
}

func TestRequestIdempotencyRecord(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	rec := RequestRecord{RequestID: "r1", PayloadHash: "h1", State: "done", Result: map[string]any{"ok": true}, CreatedAt: time.Now().UTC()}
	if err := st.PutRequest(ctx, rec); err != nil {
		t.Fatal(err)
	}
	got, found, err := st.GetRequest(ctx, "r1")
	if err != nil || !found || got.PayloadHash != "h1" || got.Result["ok"] != true {
		t.Fatalf("bad request record: %#v %v %v", got, found, err)
	}
}

// TestLatestEventsReturnsNewest 锁住 B3 的存储层：since_seq=0 时必须拿**最新**的
// N 条，而不是最老的 N 条。旧实现是 `ORDER BY seq LIMIT n`，事件表一旦超过
// limit，回放就永远停在开天辟地那一段，最近的事件一条都到不了客户端。
func TestLatestEventsReturnsNewest(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	const total = 1200
	for i := 0; i < total; i++ {
		if _, err := st.Commit(ctx, StateChange{
			Instrument: "dev",
			Event:      model.Event{Type: "state.polled", Instrument: "dev", Source: "test"},
			Audit:      map[string]any{"actor": "test", "operation": "state.polled"},
		}); err != nil {
			t.Fatal(err)
		}
	}
	latest, err := st.LatestSeq(ctx)
	if err != nil {
		t.Fatal(err)
	}
	events, err := st.LatestEvents(ctx, 500)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 500 {
		t.Fatalf("LatestEvents returned %d, want 500", len(events))
	}
	// 必须是**最新**的 500 条，且按 seq 升序返回（客户端按顺序消费）。
	if events[len(events)-1].Seq != latest {
		t.Fatalf("last event seq = %d, want latest %d", events[len(events)-1].Seq, latest)
	}
	if events[0].Seq != latest-499 {
		t.Fatalf("first event seq = %d, want %d", events[0].Seq, latest-499)
	}
	for i := 1; i < len(events); i++ {
		if events[i].Seq <= events[i-1].Seq {
			t.Fatalf("LatestEvents not ascending at %d: %d then %d", i, events[i-1].Seq, events[i].Seq)
		}
	}
}

// TestPruneEventsKeepsNewestAndHonoursAge 锁住 B11：
//
//	events/audit 两张表只增不减。修 B3 之前灌进去的波形转储会永久占着
//	"全部"视图，而且库无限膨胀。策略：保留最新 N 行 + 丢弃早于 D 天的行，
//	两者都要，且不能误删"既在 N 之内又没过期"的行。
func TestPruneEventsKeepsNewestAndHonoursAge(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// 保留行数有下限（MinKeepRows），所以这里要灌得比下限多。
	const keep = MinKeepRows
	const total = keep + 200
	for i := 0; i < total; i++ {
		if _, err := st.Commit(ctx, StateChange{
			Instrument: "dev",
			Event:      model.Event{Type: "state.polled", Instrument: "dev", Source: "test"},
			Audit:      map[string]any{"actor": "test", "operation": "state.polled"},
		}); err != nil {
			t.Fatal(err)
		}
	}

	// 只按行数裁剪：保留最新 keep 行。
	removed, err := st.Prune(ctx, PrunePolicy{KeepRows: keep, MaxAgeDays: 0})
	if err != nil {
		t.Fatal(err)
	}
	if removed != total-keep {
		t.Fatalf("pruned %d rows, want %d", removed, total-keep)
	}
	latest, err := st.LatestSeq(ctx)
	if err != nil {
		t.Fatal(err)
	}
	events, err := st.EventsSince(ctx, 0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != keep {
		t.Fatalf("after prune have %d events, want %d", len(events), keep)
	}
	// 保留的必须是**最新**的 50 条：最后一条就是 latest。
	if events[len(events)-1].Seq != latest {
		t.Fatalf("kept newest seq = %d, want %d", events[len(events)-1].Seq, latest)
	}
	if events[0].Seq != latest-int64(keep)+1 {
		t.Fatalf("kept range starts at %d, want %d", events[0].Seq, latest-int64(keep)+1)
	}

	// 两张表都要裁（audit 与 events 同步）。
	var auditCount int
	if err := st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit`).Scan(&auditCount); err != nil {
		t.Fatal(err)
	}
	if auditCount != keep {
		t.Fatalf("audit table has %d rows, want %d (must prune in lockstep)", auditCount, keep)
	}
}

// TestPruneHonoursAge 锁住"按天数裁剪"这条策略：
// 行数没超限时，早于 MaxAgeDays 的行也要被丢掉。
func TestPruneHonoursAge(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	for i := 0; i < 10; i++ {
		if _, err := st.Commit(ctx, StateChange{
			Instrument: "dev",
			Event:      model.Event{Type: "state.polled", Instrument: "dev", Source: "test"},
			Audit:      map[string]any{"actor": "test", "operation": "state.polled"},
		}); err != nil {
			t.Fatal(err)
		}
	}
	// 把前 5 条的创建时间改到 30 天前（模拟陈旧行）。
	old := time.Now().UTC().Add(-30 * 24 * time.Hour).Format(time.RFC3339Nano)
	if _, err := st.db.ExecContext(ctx, `UPDATE events SET created_at=? WHERE seq<=5`, old); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.ExecContext(ctx, `UPDATE audit SET created_at=? WHERE seq<=5`, old); err != nil {
		t.Fatal(err)
	}

	removed, err := st.Prune(ctx, PrunePolicy{KeepRows: 1000, MaxAgeDays: 14})
	if err != nil {
		t.Fatal(err)
	}
	if removed != 5 {
		t.Fatalf("pruned %d rows, want 5 (age-based)", removed)
	}
	events, err := st.EventsSince(ctx, 0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 5 {
		t.Fatalf("after age prune have %d events, want 5", len(events))
	}
	if events[0].Seq != 6 {
		t.Fatalf("oldest kept seq = %d, want 6", events[0].Seq)
	}
}

// TestPruneRejectsUnsafePolicy：保留行数/天数低于下限时必须拒绝，
// 不能因为配置写错就把事件表清空。
func TestPruneRejectsUnsafePolicy(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	if _, err := st.Prune(ctx, PrunePolicy{KeepRows: 0, MaxAgeDays: 0}); err == nil {
		t.Fatal("KeepRows=0 must be rejected (would wipe the log)")
	}
	if _, err := st.Prune(ctx, PrunePolicy{KeepRows: MinKeepRows, MaxAgeDays: -1}); err == nil {
		t.Fatal("negative MaxAgeDays must be rejected")
	}
}

// TestBindIdentityRejectsSecondHub 是 R1 第二道闸的回归。
//
// data_dir 解析错（相对路径被进程 CWD 解析）会让多个 hub 打开同一个库，
// 运行期表现为"转发的写请求莫名 request_id conflict"。这里断言第二个
// 用不同身份打开同一个库的 hub 会在启动时被明确拒绝，而不是跑起来互相污染。
func TestBindIdentityRejectsSecondHub(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")

	first, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := first.BindIdentity("127.0.0.1:18851"); err != nil {
		t.Fatalf("first bind: %v", err)
	}
	// 同一身份重开（进程重启）必须允许。
	if err := first.BindIdentity("127.0.0.1:18851"); err != nil {
		t.Fatalf("rebinding the same identity must be allowed: %v", err)
	}
	_ = first.Close()

	second, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	err = second.BindIdentity("127.0.0.1:18852")
	if err == nil {
		t.Fatal("a second hub with a different identity must not share the same state database (R1)")
	}
	if !strings.Contains(err.Error(), "must not share one data_dir") {
		t.Fatalf("error should explain the misconfiguration, got: %v", err)
	}
}
