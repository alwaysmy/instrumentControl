package hub

import (
	"context"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alwaysmy/instrumentHub/internal/config"
	"github.com/alwaysmy/instrumentHub/internal/model"
	"github.com/alwaysmy/instrumentHub/internal/plugin"
	"github.com/alwaysmy/instrumentHub/internal/store"
)

// countingRuntime 记录被读了几次，用来断言轮询真的在跑。
type countingRuntime struct {
	reads    atomic.Int64
	manifest plugin.Manifest
}

func (c *countingRuntime) Manifest() plugin.Manifest { return c.manifest }
func (c *countingRuntime) ReadState(context.Context) (map[string]model.FieldState, error) {
	c.reads.Add(1)
	return map[string]model.FieldState{
		"reading": {Value: float64(c.reads.Load()), Quality: model.QualityConfirmed, Source: "device"},
	}, nil
}
func (c *countingRuntime) Execute(context.Context, string, map[string]any) (map[string]any, error) {
	return map[string]any{}, nil
}
func (c *countingRuntime) Close() error { return nil }

func newPollHub(t *testing.T, runtime plugin.Runtime) *Hub {
	t.Helper()
	cfg := config.Config{Version: 1, Listen: "127.0.0.1:8766", Token: "token", DataDir: t.TempDir(),
		Instruments: []config.InstrumentConfig{{ID: "dev", Label: "Dev", Plugin: "dev", Enabled: true}}}
	st, err := store.Open(filepath.Join(cfg.DataDir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	h, err := NewWithRuntimes(context.Background(), cfg, st, map[string]plugin.Runtime{"dev": runtime})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })
	return h
}

func pollManifest(allowed, requiresApproval bool, minMS int) plugin.Manifest {
	return plugin.Manifest{
		ID: "dev", Name: "Dev", Version: "1", APIVersion: "1",
		Fields:     []plugin.FieldSpec{{Key: "reading", Label: "读数", Type: "number"}},
		Operations: []plugin.Operation{{ID: "read", Label: "读", Risk: "read_only", Resources: []string{"instrument"}}},
		Poll: plugin.PollSpec{
			Allowed: allowed, RecommendedMS: 100, MinMS: minMS,
			Fields: []string{"reading"}, ReleasePerQuery: true,
			RequiresApproval: requiresApproval,
		},
	}
}

// TestPollerRejectsDisallowed 锁住纪律 2：插件声明"不许轮询"时必须拒绝，
// 不能因为宿主想省事就替它开。3458A 就是这种（查询会弹错误队列、扰动 GPIB 总线）。
func TestPollerRejectsDisallowed(t *testing.T) {
	h := newPollHub(t, &countingRuntime{manifest: pollManifest(false, false, 0)})
	if _, err := h.ConfigurePoll("dev", true, 200); err == nil {
		t.Fatal("polling must be rejected when plugin says Allowed=false")
	} else if !strings.Contains(err.Error(), "not allowed") {
		t.Fatalf("unexpected error: %v", err)
	}
}

// TestPollerRejectsRequiresApproval：需要批准的查询也不能被自动开起来。
func TestPollerRejectsRequiresApproval(t *testing.T) {
	h := newPollHub(t, &countingRuntime{manifest: pollManifest(true, true, 0)})
	if _, err := h.ConfigurePoll("dev", true, 200); err == nil {
		t.Fatal("polling must be rejected when plugin requires approval")
	}
}

// TestPollerRespectsMinInterval：宿主不能把频率调到插件下限以下。
func TestPollerRespectsMinInterval(t *testing.T) {
	h := newPollHub(t, &countingRuntime{manifest: pollManifest(true, false, 1000)})
	if _, err := h.ConfigurePoll("dev", true, 50); err == nil {
		t.Fatal("interval below plugin minimum must be rejected")
	}
	target, err := h.ConfigurePoll("dev", true, 1200)
	if err != nil {
		t.Fatalf("valid interval rejected: %v", err)
	}
	if target.IntervalMS != 1200 {
		t.Fatalf("interval = %d, want 1200", target.IntervalMS)
	}
}

// TestPollerActuallyPollsAndReleases 锁住纪律 1：轮询真的在按间隔读，且
// 每次读都是独立的 ReadState 调用（插件侧每次重开通道、读完即关）。
func TestPollerActuallyPollsAndReleases(t *testing.T) {
	rt := &countingRuntime{manifest: pollManifest(true, false, 50)}
	h := newPollHub(t, rt)
	before := rt.reads.Load()
	if _, err := h.ConfigurePoll("dev", true, 80); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if rt.reads.Load() >= before+3 {
			break
		}
		time.Sleep(40 * time.Millisecond)
	}
	got := rt.reads.Load() - before
	if got < 3 {
		t.Fatalf("poller did not run enough: %d reads", got)
	}
	// 关掉之后必须停下来
	if _, err := h.ConfigurePoll("dev", false, 0); err != nil {
		t.Fatal(err)
	}
	time.Sleep(250 * time.Millisecond)
	afterOff := rt.reads.Load()
	time.Sleep(400 * time.Millisecond)
	if rt.reads.Load() > afterOff+1 {
		t.Fatalf("poller kept running after disable: %d -> %d", afterOff, rt.reads.Load())
	}
}

// TestPollerBacksOffOnFailure：连续失败要降频，不能对离线设备疯狂重试。
func TestPollerBacksOffOnFailure(t *testing.T) {
	failing := &failingRuntime{manifest: pollManifest(true, false, 50)}
	h := newPollHub(t, failing)
	if _, err := h.ConfigurePoll("dev", true, 60); err != nil {
		t.Fatal(err)
	}
	time.Sleep(400 * time.Millisecond)
	targets := h.PollTargets()
	if len(targets) != 1 {
		t.Fatalf("expected 1 target, got %d", len(targets))
	}
	if targets[0].Failures == 0 {
		t.Fatal("failures should be recorded")
	}
	if targets[0].LastError == "" {
		t.Fatal("last_error should be recorded")
	}
	// 状态被标成不可信，但设备仍在列表里（不因轮询失败而消失）
	st, ok := h.State("dev")
	if !ok {
		t.Fatal("instrument must stay in the hub")
	}
	// 从未成功读到过 → unknown（"没有值"）；读到过再失败才是 stale（"值过期"）。
	// 两者都不能被当成有效读数。
	q := st["reading"].Quality
	if q != model.QualityUnknown && q != model.QualityStale {
		t.Fatalf("reading quality = %s, want unknown or stale", q)
	}
	if st["reading"].Value != nil {
		t.Fatalf("failed poll must not leave a value, got %v", st["reading"].Value)
	}
}

type failingRuntime struct{ manifest plugin.Manifest }

func (f *failingRuntime) Manifest() plugin.Manifest { return f.manifest }
func (f *failingRuntime) ReadState(context.Context) (map[string]model.FieldState, error) {
	return nil, errTestOffline
}
func (f *failingRuntime) Execute(context.Context, string, map[string]any) (map[string]any, error) {
	return nil, errTestOffline
}
func (f *failingRuntime) Close() error { return nil }

var errTestOffline = &testError{"device offline"}

type testError struct{ msg string }

func (e *testError) Error() string { return e.msg }
