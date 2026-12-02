package instruments

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/alwaysmy/instrumentHub/internal/plugin"
)

// 这些断言锁住"卡片三档是信息架构差异，不是缩放"这条设计约束。
//
// 背景（2026-12-01 实测截图）：最初的小卡就是把中卡拉宽——一块大数字加两行
// 小字、大片空白；大卡则是把中卡文字拉宽，图表是空的；电源大卡的输出开关
// 甚至被静默丢弃（split 版面渲染时没传 actions）。修法是把三档做成不同的
// 版面骨架，并要求每档显式标出"头版值"（Primary）。
//
// 这里只断言 manifest 的结构性事实，不建立任何设备连接——Manifest() 是纯声明。
// 放在 instruments 包而不是 plugin 包，是为了能用各仪器的构造函数
// （plugin 包不能反过来 import instruments，会形成循环）。

func manifestOf(t *testing.T, id string) plugin.Manifest {
	t.Helper()
	var (
		rt  plugin.Runtime
		err error
	)
	cfg := plugin.WorkerConfig{
		ID: id, Label: id,
		// 构造函数会校验 transport，但 Manifest() 不需要真连接（惰性连接）。
		// 给一个不会被打开的占位 transport，测试全程不碰任何仪器。
		Transport: map[string]any{
			"kind":     "raw_tcp",
			"resource": "TCPIP0::127.0.0.1::1::SOCKET",
		},
	}
	switch id {
	case "fake-psu":
		rt = plugin.NewFakePSU()
	case "sds824xhd":
		rt, err = NewSDS824XHD(cfg)
	case "sdg2122x":
		rt, err = NewSDG2122X(cfg)
	case "dmm34465a":
		rt, err = NewDMM34465A(cfg)
	case "hp3458a":
		rt, err = NewHP3458A(cfg)
	default:
		t.Fatalf("unknown instrument %q", id)
	}
	if err != nil {
		t.Fatalf("%s: construct: %v", id, err)
	}
	defer rt.Close()
	m := rt.Manifest()
	if err := m.Validate(); err != nil {
		t.Fatalf("%s: manifest invalid: %v", id, err)
	}
	return m
}

func hasPrimary(c plugin.Card) bool {
	for _, w := range c.Widgets {
		if w.Primary {
			return true
		}
	}
	return false
}

func hasSwitch(c plugin.Card) bool {
	for _, w := range c.Widgets {
		if w.Type == "switch" {
			return true
		}
	}
	return false
}

func TestFakePSUCardTiersDiffer(t *testing.T) {
	m := manifestOf(t, "fake-psu")
	small, medium, large := m.Cards["small"], m.Cards["medium"], m.Cards["large"]

	if small.Layout == medium.Layout || medium.Layout == large.Layout {
		t.Fatalf("three tiers should use different layouts, got %s/%s/%s",
			small.Layout, medium.Layout, large.Layout)
	}
	if small.Layout != "compact" {
		t.Errorf("small should be compact, got %s", small.Layout)
	}
	if medium.Layout != "stack" {
		t.Errorf("medium should be stack, got %s", medium.Layout)
	}
	if large.Layout != "split" {
		t.Errorf("large should be split, got %s", large.Layout)
	}
	// 小卡必须标主值：不标时 UI 会退化成"第一个读数"，电源会错拿电流当脸面。
	if !hasPrimary(small) {
		t.Error("small card needs an explicit primary widget")
	}
	// 三档都必须提供开关（否则卡片上没有开关入口——这正是被修掉的缺陷）
	for size, card := range m.Cards {
		if !hasSwitch(card) {
			t.Errorf("card %s has no switch widget", size)
		}
	}
}

func TestSDSSmallCardIsRecognisable(t *testing.T) {
	m := manifestOf(t, "sds824xhd")
	small := m.Cards["small"]
	if !hasPrimary(small) {
		t.Fatal("SDS small card needs a primary widget")
	}
	// 主值不能是纯 text（渲染成 17px 小字，不像"脸面"）
	for _, w := range small.Widgets {
		if w.Primary && w.Type == "text" {
			t.Errorf("primary widget %q should be a readback, not text", w.ID)
		}
	}
	// 小卡至少要有两个状态项，否则和"一个大数字"没区别
	stats := 0
	for _, w := range small.Widgets {
		if w.Compact {
			stats++
		}
	}
	if stats < 2 {
		t.Errorf("SDS small card needs >=2 compact stats, got %d", stats)
	}
}

func TestSDSMediumWaveformHasRoom(t *testing.T) {
	// 中卡是示波器唯一"日常看波形"的档；没有波形控件这一档就没意义。
	m := manifestOf(t, "sds824xhd")
	var found bool
	for _, w := range m.Cards["medium"].Widgets {
		if w.Type == "waveform" {
			found = true
		}
	}
	if !found {
		t.Fatal("SDS medium card must carry the waveform widget")
	}
}

func TestSDGSmallCardUsesStrip(t *testing.T) {
	m := manifestOf(t, "sdg2122x")
	if got := m.Cards["small"].Layout; got != "strip" {
		t.Fatalf("SDG small card should use strip layout (one row per channel), got %s", got)
	}
	// strip 依赖从 id 尾数字/字段名取通道号；缺了通道号两通道会挤进同一行。
	for _, w := range m.Cards["small"].Widgets {
		hasCh := strings.Contains(w.ID, "1") || strings.Contains(w.ID, "2") ||
			strings.Contains(w.Field, "ch1_") || strings.Contains(w.Field, "ch2_")
		if !hasCh {
			t.Errorf("strip widget %q has no channel marker", w.ID)
		}
	}
}

func TestLargeCardDoesNotChartStaticSetpoint(t *testing.T) {
	// 频率是静态设定值，画"频率随时间"没有信息量，还会把频率本身挤掉
	// （实测：SDG 大卡只剩幅度 2Vpp，频率只在空图表里）。
	for _, id := range []string{"sdg2122x", "fake-psu"} {
		m := manifestOf(t, id)
		for _, w := range m.Cards["large"].Widgets {
			if w.Type == "chart" && strings.Contains(w.Field, "frequency") {
				t.Errorf("%s large card should not chart static setpoint %q", id, w.Field)
			}
		}
	}
}

func TestManifestsAreJSONSerialisable(t *testing.T) {
	// 能力表是跨进程契约（插件 initialize 的响应），必须能往返序列化。
	for _, id := range []string{"fake-psu", "sds824xhd", "sdg2122x", "dmm34465a", "hp3458a"} {
		m := manifestOf(t, id)
		raw, err := json.Marshal(m)
		if err != nil {
			t.Fatalf("%s: marshal: %v", id, err)
		}
		var back plugin.Manifest
		if err := json.Unmarshal(raw, &back); err != nil {
			t.Fatalf("%s: unmarshal: %v", id, err)
		}
		if back.ID != m.ID || len(back.Cards) != len(m.Cards) {
			t.Fatalf("%s: round-trip lost data", id)
		}
		if len(back.Operations) != len(m.Operations) {
			t.Fatalf("%s: round-trip lost operations", id)
		}
	}
}
