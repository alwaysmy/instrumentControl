package hub

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alwaysmy/instrumentHub/internal/config"
	"github.com/alwaysmy/instrumentHub/internal/model"
	"github.com/alwaysmy/instrumentHub/internal/plugin"
	"github.com/alwaysmy/instrumentHub/internal/store"
)

// humanOnlyPSU 是带 human_only 操作的测试替身：它不碰任何设备，
// 只用来验证宿主的"仅人类"闸门。
type humanOnlyPSU struct{ executed []string }

func (p *humanOnlyPSU) Manifest() plugin.Manifest {
	return plugin.Manifest{
		ID: "fake-psu", Name: "Fake", Version: "1", APIVersion: "1",
		Fields: []plugin.FieldSpec{{Key: "output_enabled", Label: "输出", Type: "boolean"}},
		Operations: []plugin.Operation{
			{ID: "reset", Label: "复位", Risk: "danger", Confirm: true, HumanOnly: true, Resources: []string{"instrument"}},
			{ID: "set_output", Label: "输出", Risk: "output", Confirm: true, Resources: []string{"instrument"},
				Parameters: map[string]plugin.ParamSpec{"on": {Type: "boolean", Required: true}}},
		},
	}
}

func (p *humanOnlyPSU) ReadState(context.Context) (map[string]model.FieldState, error) {
	return map[string]model.FieldState{"output_enabled": {Value: false, Quality: model.QualityConfirmed, Source: "fake"}}, nil
}

func (p *humanOnlyPSU) Execute(_ context.Context, op string, _ map[string]any) (map[string]any, error) {
	p.executed = append(p.executed, op)
	return map[string]any{"ok": true}, nil
}

func (p *humanOnlyPSU) Close() error { return nil }

func newHumanOnlyHub(t *testing.T, runtime plugin.Runtime) *Hub {
	t.Helper()
	cfg := config.Config{Version: 1, Listen: "127.0.0.1:8766", Token: "token", DataDir: t.TempDir(),
		Instruments: []config.InstrumentConfig{{ID: "fake-psu", Label: "Fake", Plugin: "fake-psu", Enabled: true}}}
	st, err := store.Open(filepath.Join(cfg.DataDir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	h, err := NewWithRuntimes(context.Background(), cfg, st, map[string]plugin.Runtime{"fake-psu": runtime})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })
	return h
}

// TestHumanOnlyRejectedForAgent 锁住"仅人类"闸门：
// agent 即使 confirm=true 也不能执行 human_only 操作，且**设备侧一行都没跑**。
func TestHumanOnlyRejectedForAgent(t *testing.T) {
	ctx := context.Background()
	psu := &humanOnlyPSU{}
	h := newHumanOnlyHub(t, psu)
	lease, err := h.Acquire(ctx, LeaseRequest{Actor: "agent", Instrument: "fake-psu", Resource: "instrument", Mode: model.LeaseExclusive, TTLSeconds: 60})
	if err != nil {
		t.Fatal(err)
	}
	_, err = h.Execute(ctx, ExecuteRequest{
		Actor: "agent", Operation: "fake-psu.reset", RequestID: "r1",
		LeaseID: lease.ID, FencingToken: lease.FencingToken, Confirm: true, Source: "agent",
	})
	if err == nil {
		t.Fatal("human_only operation must be rejected for agents")
	}
	if !strings.Contains(err.Error(), "human_only") {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(psu.executed) != 0 {
		t.Fatalf("device must not be touched, executed=%v", psu.executed)
	}

	// 人类在 UI 上可以执行（换 actor 要换租约：租约归属是 actor 级的）
	humanLease, err := h.Acquire(ctx, LeaseRequest{Actor: "human", Instrument: "fake-psu", Resource: "instrument", Mode: model.LeaseExclusive, TTLSeconds: 60, Force: true})
	if err != nil {
		t.Fatalf("human acquire: %v", err)
	}
	if _, err := h.Execute(ctx, ExecuteRequest{
		Actor: "human", Operation: "fake-psu.reset", RequestID: "r2",
		LeaseID: humanLease.ID, FencingToken: humanLease.FencingToken, Confirm: true, Source: "human",
	}); err != nil {
		t.Fatalf("human should be able to reset: %v", err)
	}
	if len(psu.executed) != 1 || psu.executed[0] != "reset" {
		t.Fatalf("expected reset to run once, got %v", psu.executed)
	}
}
