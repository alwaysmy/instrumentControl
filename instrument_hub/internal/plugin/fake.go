package plugin

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"sync"
	"time"

	"github.com/alwaysmy/instrumentHub/internal/model"
)

// FakePSU 是内置的演示/回归用电源，同时充当能力声明的参考实现：
// 一台"单通道电源"的完整三档卡片、设置组、轮询与知识库引用长什么样。
type FakePSU struct {
	mu      sync.RWMutex
	voltage float64
	current float64
	limit   float64
	output  bool
}

func NewFakePSU() *FakePSU { return &FakePSU{limit: 1.0} }

func f64(v float64) *float64 { return &v }

func (f *FakePSU) Manifest() Manifest {
	return Manifest{
		ID: "fake-psu", Name: "Fake Power Supply", Version: "0.2.0", APIVersion: "1",
		Transports:  []string{"none"},
		StateFields: []string{"voltage_v", "current_a", "output_enabled", "current_limit_a"},
		Fields: []FieldSpec{
			{Key: "voltage_v", Label: "设定电压", Type: "number", Unit: "V", Importance: 100, Min: f64(0), Max: f64(30), Step: f64(0.01), Decimals: 3},
			{Key: "current_limit_a", Label: "限流", Type: "number", Unit: "A", Importance: 60, Min: f64(0), Max: f64(3), Step: f64(0.01), Decimals: 3},
			{Key: "voltage_readback_v", Label: "回读电压", Type: "number", Unit: "V", Importance: 90, ReadOnly: true, Decimals: 3},
			{Key: "current_a", Label: "回读电流", Type: "number", Unit: "A", Importance: 90, ReadOnly: true, Decimals: 3},
			{Key: "output_enabled", Label: "输出", Type: "boolean", Importance: 100},
		},
		Couplings: []Coupling{{
			ID: "single-channel", Type: "exclusive", Resources: []string{"channel:ch1"},
			Description: "单通道电源：电压/限流/输出共用一个通道资源",
		}},
		Operations: []Operation{
			{
				ID: "status", Label: "读取状态", Description: "回读设定值与实测值", Risk: "read_only",
				Resources: []string{"channel:ch1"}, Readback: []string{"voltage_v", "current_a", "output_enabled"},
				SettingsGroup: "basic",
			},
			{
				ID: "set_voltage", Label: "设定电压", Description: "设置输出电压设定值（不改输出开关）",
				Risk: "config", Resources: []string{"channel:ch1"},
				Parameters: map[string]ParamSpec{"voltage_v": {Type: "number", Required: true, Min: f64(0), Max: f64(30), Step: f64(0.01), Unit: "V"}},
				Readback:   []string{"voltage_v", "voltage_readback_v"}, SettingsGroup: "basic",
			},
			{
				ID: "set_current_limit", Label: "设定限流", Description: "设置限流值",
				Risk: "config", Resources: []string{"channel:ch1"},
				Parameters: map[string]ParamSpec{"current_limit_a": {Type: "number", Required: true, Min: f64(0), Max: f64(3), Step: f64(0.01), Unit: "A"}},
				Readback:   []string{"current_limit_a"}, SettingsGroup: "protection",
			},
			{
				ID: "set_output", Label: "输出开关", Description: "打开/关闭输出",
				Risk: "output", Confirm: true, Resources: []string{"channel:ch1"},
				Parameters:  map[string]ParamSpec{"on": {Type: "boolean", Required: true, Label: "输出"}},
				Readback:    []string{"output_enabled", "voltage_readback_v", "current_a"},
				SideEffects: []string{"energizes load"}, SettingsGroup: "basic",
			},
		},
		Cards: map[string]Card{
			// 小卡：电压设定（+实测）是脸面，输出键是唯一的动作，电流压成状态行。
			"small": {
				Supported: true, Layout: "compact",
				Fields: []string{"voltage_v", "voltage_readback_v", "current_a", "output_enabled"},
				Widgets: []Widget{
					{Type: "setpoint", ID: "v", Field: "voltage_v", SecondaryField: "voltage_readback_v", Operation: "set_voltage", Title: "电压", Zone: "main", Primary: true},
					{Type: "readback", ID: "current", Field: "current_a", Title: "电流", Zone: "main", Compact: true},
					{Type: "switch", ID: "out", Field: "output_enabled", Operation: "set_output", Title: "输出", Zone: "main"},
				},
			},
			// 中卡：两个可调项各占一行（电压 / 限流），电流在底栏。
			"medium": {
				Supported: true, Layout: "stack",
				Fields:     []string{"voltage_v", "current_limit_a", "voltage_readback_v", "current_a", "output_enabled"},
				Operations: []string{"set_voltage", "set_current_limit", "set_output"},
				Widgets: []Widget{
					{Type: "setpoint", ID: "v", Field: "voltage_v", SecondaryField: "voltage_readback_v", Operation: "set_voltage", Title: "电压", Zone: "main", Primary: true},
					{Type: "setpoint", ID: "limit", Field: "current_limit_a", Operation: "set_current_limit", Title: "限流", Zone: "main"},
					{Type: "switch", ID: "out", Field: "output_enabled", Operation: "set_output", Title: "输出", Zone: "main"},
					{Type: "readback", ID: "current", Field: "current_a", Title: "电流", Zone: "footer", Compact: true},
				},
			},
			// 大卡：左主值 + 趋势图，右侧全部设定项。
			"large": {
				Supported: true, Layout: "split",
				Fields:     []string{"voltage_v", "current_limit_a", "voltage_readback_v", "current_a", "output_enabled"},
				Operations: []string{"status", "set_voltage", "set_current_limit", "set_output"},
				Widgets: []Widget{
					{Type: "setpoint", ID: "v", Field: "voltage_v", SecondaryField: "voltage_readback_v", Operation: "set_voltage", Title: "电压", Zone: "main", Primary: true},
					{Type: "switch", ID: "out", Field: "output_enabled", Operation: "set_output", Title: "输出", Zone: "main"},
					{Type: "readback", ID: "current", Field: "current_a", Title: "电流", Zone: "footer", Compact: true},
					{Type: "chart", ID: "vout", Field: "voltage_readback_v", Title: "输出电压趋势", Zone: "main"},
					{Type: "setpoint", ID: "limit", Field: "current_limit_a", Operation: "set_current_limit", Title: "限流", Zone: "aside"},
				},
			},
		},
		Settings: []SettingsGroup{
			{ID: "basic", Label: "基本", Order: 10, Fields: []string{"voltage_v", "output_enabled"}, Operations: []string{"set_voltage", "set_output"}},
			{ID: "protection", Label: "保护", Order: 20, Fields: []string{"current_limit_a"}, Operations: []string{"set_current_limit"}},
		},
		Poll: PollSpec{
			Allowed: true, RecommendedMS: 2000, MinMS: 500,
			Fields:          []string{"voltage_readback_v", "current_a", "output_enabled"},
			ReleasePerQuery: true,
		},
		Knowledge: []KnowledgeRef{{
			ID: "fake-psu-basics", Title: "假电源能力说明", Path: "plugins/fake-psu/README.md",
		}},
	}
}

func (f *FakePSU) ReadState(context.Context) (map[string]model.FieldState, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	now := time.Now().UTC()
	readback := f.voltage
	if f.output {
		readback = math.Round(f.voltage*1000) / 1000
	}
	return map[string]model.FieldState{
		"voltage_v":          {Value: f.voltage, Quality: model.QualityConfirmed, Source: "fake", ObservedAt: now, FieldRevision: 1, ConnectionGeneration: "fake-1"},
		"voltage_readback_v": {Value: readback, Quality: model.QualityConfirmed, Source: "fake", ObservedAt: now, FieldRevision: 1, ConnectionGeneration: "fake-1"},
		"current_a":          {Value: f.current, Quality: model.QualityConfirmed, Source: "fake", ObservedAt: now, FieldRevision: 1, ConnectionGeneration: "fake-1"},
		"current_limit_a":    {Value: f.limit, Quality: model.QualityConfirmed, Source: "fake", ObservedAt: now, FieldRevision: 1, ConnectionGeneration: "fake-1"},
		"output_enabled":     {Value: f.output, Quality: model.QualityConfirmed, Source: "fake", ObservedAt: now, FieldRevision: 1, ConnectionGeneration: "fake-1"},
	}, nil
}

func (f *FakePSU) Execute(_ context.Context, op string, args map[string]any) (map[string]any, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch op {
	case "status":
		return map[string]any{"voltage_v": f.voltage, "current_a": f.current, "output_enabled": f.output}, nil
	case "set_voltage":
		v, ok := numberArg(args, "voltage_v")
		if !ok {
			return nil, fmt.Errorf("voltage_v must be a number")
		}
		if v < 0 || v > 30 {
			return nil, fmt.Errorf("voltage_v out of range 0..30")
		}
		f.voltage = v
		if f.output {
			f.current = math.Min(v/10, f.limit)
		}
		return map[string]any{"voltage_v": f.voltage}, nil
	case "set_current_limit":
		v, ok := numberArg(args, "current_limit_a")
		if !ok {
			return nil, fmt.Errorf("current_limit_a must be a number")
		}
		if v < 0 || v > 3 {
			return nil, fmt.Errorf("current_limit_a out of range 0..3")
		}
		f.limit = v
		return map[string]any{"current_limit_a": f.limit}, nil
	case "set_output":
		on, ok := args["on"].(bool)
		if !ok {
			return nil, fmt.Errorf("on must be a boolean")
		}
		f.output = on
		if !on {
			f.current = 0
		} else {
			f.current = math.Min(f.voltage/10, f.limit)
		}
		return map[string]any{"output_enabled": f.output}, nil
	default:
		return nil, fmt.Errorf("unknown operation %q", op)
	}
}

func (f *FakePSU) Close() error { return nil }

func numberArg(args map[string]any, key string) (float64, bool) {
	switch v := args[key].(type) {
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
