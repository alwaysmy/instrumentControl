package instruments

import (
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/alwaysmy/instrumentHub/internal/device"
	"github.com/alwaysmy/instrumentHub/internal/model"
	"github.com/alwaysmy/instrumentHub/internal/plugin"
)

// SDS824XHD 是 Siglent SDS800X HD 系列四通道示波器的插件。
//
// 通信：VXI-11（transport.kind=visa + 原生 visa-helper）。
//
// 本机型的**命令形态坑**（AGENTS.md 铁律 10/13，2026-11-30 复验）：
//   - 只吃短形式：`ACQ:MDEP?` 通、`:ACQuire:MDEPth?` 超时；
//   - 耦合查询回 `C1:CPL D1M`（DC 1MΩ 复合码），**写**要用 `CHAN1:COUP AC`；
//     手册写的全拼 `:CHANnel1:COUPling` 在这台机器上不生效（写了回读不变）。
//   - **没有错误队列**：没有 `:SYST:ERR?`/`*CLS`/`*ESR?`；`SYST:ERR?` 是"无应答查询"，
//     会让后续每条应答整体错位一格。同步只能用 `*OPC?`。
//   - 写命令可能"写成功但设备没照做"（实测 `ACQ:TYPE AVERage,16` 回读仍是 NORMal，
//     且没有任何错误码）→ 必须回读比对，不符要如实报，不能当成功。
type SDS824XHD struct {
	mu    sync.Mutex
	cfg   device.Config
	conn  device.Conn
	model string
}

var sdsChannels = []string{"1", "2", "3", "4"}

// sdsTimeDivs 是 SDS800X HD 的时基档位（秒/格），用于校验与 UI 下拉。
var sdsTimeDivs = []float64{
	200e-12, 500e-12,
	1e-9, 2e-9, 5e-9, 10e-9, 20e-9, 50e-9, 100e-9, 200e-9, 500e-9,
	1e-6, 2e-6, 5e-6, 10e-6, 20e-6, 50e-6, 100e-6, 200e-6, 500e-6,
	1e-3, 2e-3, 5e-3, 10e-3, 20e-3, 50e-3, 100e-3, 200e-3, 500e-3,
	1, 2, 5, 10, 20, 50, 100, 200, 500, 1000,
}

var sdsCouplings = []string{"DC", "AC", "GND"}
var sdsTriggerModes = []string{"AUTO", "NORMAL", "SINGLE", "STOP"}
var sdsSlopes = []string{"RISING", "FALLING", "ALTERNATE"}

func NewSDS824XHD(cfg plugin.WorkerConfig) (plugin.Runtime, error) {
	transport, err := device.ParseConfig(cfg.Transport)
	if err != nil {
		return nil, err
	}
	if transport.TimeoutMS < 10000 {
		transport.TimeoutMS = 10000
	}
	// 惰性连接：离线设备也要能起插件并自报能力表。
	return &SDS824XHD{cfg: transport, model: "SDS824XHD"}, nil
}

func (s *SDS824XHD) Manifest() plugin.Manifest {
	fields := []plugin.FieldSpec{
		{Key: "idn", Label: "设备标识", Type: "string", ReadOnly: true, Hidden: true},
		{Key: "connection", Label: "连接", Type: "string", ReadOnly: true, Hidden: true},
		{Key: "timebase", Label: "时基", Type: "number", Unit: "s/div", Importance: 90, Min: f64(200e-12), Max: f64(1000), Group: "timebase", Decimals: 12},
		{Key: "trigger_delay", Label: "触发延时", Type: "number", Unit: "s", Importance: 55, Group: "timebase", Decimals: 12},
		{Key: "trigger_mode", Label: "触发模式", Type: "enum", Options: sdsTriggerModes, Importance: 85, Group: "trigger"},
		{Key: "trigger_source", Label: "触发源", Type: "enum", Options: []string{"C1", "C2", "C3", "C4", "EXT"}, Importance: 85, Group: "trigger"},
		{Key: "trigger_level", Label: "触发电平", Type: "number", Unit: "V", Importance: 80, Group: "trigger", Decimals: 6},
		{Key: "trigger_slope", Label: "触发边沿", Type: "enum", Options: sdsSlopes, Importance: 60, Group: "trigger"},
		{Key: "sample_rate", Label: "采样率", Type: "number", Unit: "Sa/s", ReadOnly: true, Importance: 70, Group: "acquisition"},
		{Key: "memory_depth", Label: "存储深度", Type: "string", ReadOnly: true, Importance: 45, Group: "acquisition"},
		{Key: "acquire_type", Label: "采集方式", Type: "enum", Options: []string{"NORMAL", "PEAK", "AVERAGE", "ERES"}, Importance: 55, Group: "acquisition"},
		{Key: "waveform_note", Label: "波形说明", Type: "string", ReadOnly: true, Hidden: true},
	}
	ops := []plugin.Operation{
		{
			ID: "set_timebase", Label: "设置时基", Risk: "config",
			Description: "设置水平时基（s/div）与触发延时。时基是整机参数，影响所有通道",
			Resources:   []string{"instrument"},
			Parameters: map[string]plugin.ParamSpec{
				"timebase": {Type: "number", Required: false, Label: "时基", Unit: "s/div", Min: f64(200e-12), Max: f64(1000)},
				"delay":    {Type: "number", Required: false, Label: "触发延时", Unit: "s"},
			},
			Readback:      []string{"timebase", "trigger_delay"},
			SettingsGroup: "timebase",
		},
		{
			ID: "set_trigger", Label: "设置触发", Risk: "config",
			Description: "设置触发模式/源/电平/边沿。触发源挂错通道是「无波形」的头号原因",
			Resources:   []string{"instrument"},
			Parameters: map[string]plugin.ParamSpec{
				"mode":   {Type: "enum", Required: false, Label: "模式", Options: sdsTriggerModes},
				"source": {Type: "enum", Required: false, Label: "源", Options: []string{"C1", "C2", "C3", "C4", "EXT"}},
				"level":  {Type: "number", Required: false, Label: "电平", Unit: "V"},
				"slope":  {Type: "enum", Required: false, Label: "边沿", Options: sdsSlopes},
			},
			Readback:      []string{"trigger_mode", "trigger_source", "trigger_level", "trigger_slope"},
			SettingsGroup: "trigger",
		},
		{
			ID: "set_acquire", Label: "设置采集方式", Risk: "config",
			Description: "NORMAL/PEAK/AVERAGE/ERES。注意：本机实测 AVERAGE 写入后回读仍是 NORMAL，会如实报「设备未照做」",
			Resources:   []string{"instrument"},
			Parameters: map[string]plugin.ParamSpec{
				"type":  {Type: "enum", Required: true, Label: "采集方式", Options: []string{"NORMAL", "PEAK", "AVERAGE", "ERES"}},
				"count": {Type: "number", Required: false, Label: "平均次数/位数", Min: f64(0)},
			},
			Readback:      []string{"acquire_type"},
			SettingsGroup: "acquisition",
		},
		{
			ID: "run", Label: "运行", Risk: "config",
			Description: "开始采集（:TRIGger:RUN；SDS 没有裸 :RUN）",
			Resources:   []string{"instrument"},
		},
		{
			ID: "stop", Label: "停止", Risk: "config",
			Description: "停止采集（:TRIGger:STOP）",
			Resources:   []string{"instrument"},
		},
		{
			ID: "single", Label: "单次采集", Risk: "config",
			Description: "单次触发采集",
			Resources:   []string{"instrument"},
		},
		{
			ID: "waveform", Label: "读取波形", Risk: "measure",
			Description: "STOP→读取 PREamble/WORD 波形→RUN。返回真实电压点；会短暂中断采集，不能在高频后台轮询",
			Resources:   []string{"instrument"},
			Parameters: map[string]plugin.ParamSpec{
				"channel": {Type: "enum", Required: false, Label: "通道", Options: []string{"C1", "C2", "C3", "C4"}},
				"points":  {Type: "number", Required: false, Label: "点数", Min: f64(100), Max: f64(5000)},
			},
			SideEffects:   []string{"briefly stops acquisition", "changes waveform source/point count"},
			SettingsGroup: "acquisition",
		},
		{
			ID: "measure", Label: "读取测量项", Risk: "read_only",
			Description: "读取高级测量槽 P1..P4 的类型与当前值（超屏/无信号时返回 ****）",
			Resources:   []string{"instrument"},
		},
		{
			ID: "read_measure", Label: "读取指定测量", Risk: "read_only",
			Description: "按槽位读取单个测量值",
			Resources:   []string{"instrument"},
			Parameters: map[string]plugin.ParamSpec{
				"slot": {Type: "number", Required: true, Label: "槽位", Min: f64(1), Max: f64(12)},
			},
		},
		{
			ID: "auto_scale", Label: "自动定标", Risk: "config",
			Description: "按 SCPI 闭环自动调整目标通道的垂直档位与偏置（不动其它通道，安全）",
			Resources:   []string{"instrument"},
			Parameters: map[string]plugin.ParamSpec{
				"channel": {Type: "number", Required: false, Label: "通道", Min: f64(1), Max: f64(4)},
			},
			Readback:      []string{"timebase"},
			SideEffects:   []string{"changes vertical scale and offset of target channel"},
			SettingsGroup: "acquisition",
		},
	}

	settings := []plugin.SettingsGroup{
		{ID: "timebase", Label: "时基", Order: 10, Fields: []string{"timebase", "trigger_delay"}, Operations: []string{"set_timebase"}},
		{ID: "trigger", Label: "触发", Order: 20, Fields: []string{"trigger_mode", "trigger_source", "trigger_level", "trigger_slope"}, Operations: []string{"set_trigger"}},
		{ID: "acquisition", Label: "采集", Order: 30, Fields: []string{"acquire_type", "sample_rate", "memory_depth"}, Operations: []string{"set_acquire", "auto_scale"}},
		{ID: "run", Label: "运行控制", Order: 40, Operations: []string{"run", "stop", "single"}},
	}

	// 小卡：示波器的"脸"是时基 + 触发状态，不是某个测量值。主值给时基
	// （带 s/div 单位最能表明"这是一台示波器"），触发模式/源压成状态行。
	cardSmall := plugin.Card{
		Supported: true, Layout: "compact",
		Fields: []string{"timebase", "trigger_mode", "trigger_source", "sample_rate"},
		Widgets: []plugin.Widget{
			{Type: "readback", ID: "tb", Field: "timebase", Title: "时基", Zone: "main", Primary: true},
			{Type: "text", ID: "tm", Field: "trigger_mode", Title: "触发", Zone: "main", Compact: true},
			{Type: "text", ID: "ts", Field: "trigger_source", Title: "源", Zone: "main", Compact: true},
			{Type: "readback", ID: "sr", Field: "sample_rate", Title: "采样率", Zone: "main", Compact: true},
		},
		Operations: []string{"run", "stop"},
	}
	// 中卡：波形是主体（给足高度），右侧只放最常用的三项设定。
	cardMedium := plugin.Card{
		Supported: true, Layout: "scope",
		Fields: []string{"timebase", "trigger_mode", "trigger_source", "trigger_level", "sample_rate"},
		Widgets: []plugin.Widget{
			{Type: "waveform", ID: "wave", Title: "波形", Zone: "main", Parameters: map[string]any{"channels": []string{"C1", "C2"}, "interval_ms": 700}},
			{Type: "setpoint", ID: "tm", Field: "trigger_mode", Operation: "set_trigger", Title: "触发模式", Zone: "aside"},
			{Type: "setpoint", ID: "ts", Field: "trigger_source", Operation: "set_trigger", Title: "触发源", Zone: "aside"},
			{Type: "setpoint", ID: "tb", Field: "timebase", Operation: "set_timebase", Title: "时基", Zone: "aside"},
			// 中卡：只放一个"屏幕"按钮（新标签页打开 VNC 直播），不占主区。
			{Type: "screen", ID: "screen-btn", Title: "屏幕", Zone: "aside", Compact: true, Parameters: map[string]any{"button": true}},
			{Type: "readback", ID: "sr", Field: "sample_rate", Title: "采样率", Zone: "footer", Compact: true},
			{Type: "text", ID: "tl", Field: "trigger_level", Title: "触发电平", Zone: "footer", Compact: true},
		},
		Operations: []string{"run", "stop", "set_trigger", "set_timebase", "waveform"},
	}
	// 大卡：四通道波形占满主区，侧栏是全部整机参数。
	cardLarge := plugin.Card{
		Supported: true, Layout: "scope",
		Fields: []string{"timebase", "trigger_delay", "trigger_mode", "trigger_source", "trigger_level",
			"trigger_slope", "sample_rate", "memory_depth", "acquire_type"},
		Widgets: []plugin.Widget{
			{Type: "waveform", ID: "wave", Title: "实时波形", Zone: "main", Parameters: map[string]any{"channels": []string{"C1", "C2", "C3", "C4"}, "interval_ms": 500}},
			// 大卡：屏幕直播默认放侧栏（高度克制），主区仍是波形。
			// 控件工具栏的"主区/侧栏"按钮可把屏幕换到主区并记住选择（vnc.js 负责 DOM 重排）。
			{Type: "screen", ID: "screen", Title: "屏幕", Zone: "aside", Parameters: map[string]any{"height": 190, "fps": 10}},
			{Type: "setpoint", ID: "tb", Field: "timebase", Operation: "set_timebase", Title: "时基", Zone: "aside"},
			{Type: "setpoint", ID: "tm", Field: "trigger_mode", Operation: "set_trigger", Title: "触发模式", Zone: "aside"},
			{Type: "setpoint", ID: "ts", Field: "trigger_source", Operation: "set_trigger", Title: "触发源", Zone: "aside"},
			{Type: "setpoint", ID: "tl", Field: "trigger_level", Operation: "set_trigger", Title: "触发电平", Zone: "aside"},
			{Type: "readback", ID: "sr", Field: "sample_rate", Title: "采样率", Zone: "footer", Compact: true},
			{Type: "text", ID: "sl", Field: "trigger_slope", Title: "边沿", Zone: "footer", Compact: true},
			{Type: "text", ID: "md", Field: "memory_depth", Title: "存储深度", Zone: "footer", Compact: true},
			{Type: "text", ID: "ac", Field: "acquire_type", Title: "采集", Zone: "footer", Compact: true},
		},
		Operations: []string{"run", "stop", "single", "set_trigger", "set_timebase", "set_acquire", "measure", "auto_scale", "waveform"},
	}

	// 通道字段与操作
	for _, ch := range sdsChannels {
		p := "ch" + ch
		fields = append(fields,
			plugin.FieldSpec{Key: p + "_display", Label: "显示 CH" + ch, Type: "boolean", Importance: 95, Group: p},
			plugin.FieldSpec{Key: p + "_scale", Label: "档位 CH" + ch, Type: "number", Unit: "V/div", Importance: 90, Min: f64(500e-6), Max: f64(10), Step: f64(1e-3), Group: p, Decimals: 6},
			plugin.FieldSpec{Key: p + "_offset", Label: "偏置 CH" + ch, Type: "number", Unit: "V", Importance: 80, Min: f64(-100), Max: f64(100), Step: f64(1e-3), Group: p, Decimals: 6},
			plugin.FieldSpec{Key: p + "_coupling", Label: "耦合 CH" + ch, Type: "enum", Options: sdsCouplings, Importance: 70, Group: p},
			plugin.FieldSpec{Key: p + "_attenuation", Label: "探头 CH" + ch, Type: "number", Unit: "×", Importance: 50, Group: p},
			plugin.FieldSpec{Key: p + "_pkpk", Label: "峰峰值 CH" + ch, Type: "number", Unit: "V", ReadOnly: true, Importance: 60, Group: p, Decimals: 6},
		)
		ops = append(ops,
			plugin.Operation{
				ID: "set_channel_ch" + ch, Label: "设置通道 CH" + ch, Risk: "config",
				Description: "设置显示/档位/偏置/耦合/探头。通道 OFF 时写档位会被设备静默忽略，所以先开通道再设参数",
				Resources:   []string{"channel:ch" + ch},
				Parameters: map[string]plugin.ParamSpec{
					"display":     {Type: "boolean", Required: false, Label: "显示"},
					"scale":       {Type: "number", Required: false, Label: "档位", Unit: "V/div", Min: f64(500e-6), Max: f64(10)},
					"offset":      {Type: "number", Required: false, Label: "偏置", Unit: "V", Min: f64(-100), Max: f64(100)},
					"coupling":    {Type: "enum", Required: false, Label: "耦合", Options: sdsCouplings},
					"attenuation": {Type: "number", Required: false, Label: "探头", Unit: "×", Min: f64(0.001), Max: f64(10000)},
				},
				Readback:      []string{p + "_display", p + "_scale", p + "_offset", p + "_coupling", p + "_attenuation"},
				SettingsGroup: p,
			},
			plugin.Operation{
				ID: "measure_ch" + ch, Label: "测量 CH" + ch, Risk: "measure",
				Description: "对指定通道做一次峰峰值/频率等测量（会改变测量配置）",
				Resources:   []string{"channel:ch" + ch},
				Parameters: map[string]plugin.ParamSpec{
					"type": {Type: "enum", Required: false, Label: "测量类型", Options: []string{"PKPK", "FREQ", "PERIOD", "RMS", "MEAN", "MAX", "MIN", "AMPL"}},
				},
				Readback:      []string{p + "_pkpk"},
				SideEffects:   []string{"changes measurement configuration"},
				SettingsGroup: p,
			},
			plugin.Operation{
				ID: "screenshot_ch" + ch, Label: "截图 CH" + ch, Risk: "read_only",
				Description: "取整屏截图（PNG 的 base64），用于 AI 视觉判断削顶/居中",
				Resources:   []string{"instrument"},
			},
		)
		settings = append(settings, plugin.SettingsGroup{
			ID: p, Label: "通道 " + ch, Order: 50 + len(settings),
			Fields:     []string{p + "_display", p + "_scale", p + "_offset", p + "_coupling", p + "_attenuation", p + "_pkpk"},
			Operations: []string{"set_channel_ch" + ch, "measure_ch" + ch},
		})
		// 中卡侧栏只放各通道峰峰值（最常看的量），通道完整参数在大卡与 ⚙ 里。
		cardMedium.Fields = append(cardMedium.Fields, p+"_pkpk")
		cardLarge.Fields = append(cardLarge.Fields, p+"_display", p+"_scale", p+"_offset", p+"_coupling", p+"_pkpk")
	}

	// VNC 读屏操作（实现在 sds_vnc.go；id 用 screenshot_* 前缀以命中 hub 的
	// 流操作分类，不写事件表）。
	ops = append(ops, sdsScreenOperation())

	return plugin.Manifest{
		ID: "sds824xhd", Name: "Siglent SDS824X HD", Version: "0.3.0", APIVersion: "1",
		Transports: []string{"visa"},
		Fields:     fields,
		Couplings: []plugin.Coupling{
			{ID: "timebase", Type: "whole-device", Resources: []string{"instrument"}, Description: "时基/触发/采集是整机参数，影响所有通道"},
			{ID: "ch1", Type: "exclusive", Resources: []string{"channel:ch1"}},
			{ID: "ch2", Type: "exclusive", Resources: []string{"channel:ch2"}},
			{ID: "ch3", Type: "exclusive", Resources: []string{"channel:ch3"}},
			{ID: "ch4", Type: "exclusive", Resources: []string{"channel:ch4"}},
		},
		Operations: ops,
		Cards:      map[string]plugin.Card{"small": cardSmall, "medium": cardMedium, "large": cardLarge},
		Settings:   settings,
		Poll: plugin.PollSpec{
			Allowed: true, RecommendedMS: 2000, MinMS: 1000,
			Fields:          []string{"timebase", "trigger_mode", "trigger_source", "trigger_level"},
			ReleasePerQuery: true,
			// 触发源未知时按整机算：查询会读整机状态，不是纯通道操作。
			SideEffects: []string{"reads whole-device acquisition state"},
		},
		Knowledge: []plugin.KnowledgeRef{
			{ID: "sds-commands", Title: "SDS SCPI 命令与实测基准", Path: "sds_control/commands.py"},
			{ID: "sds-library", Title: "SDS 控制库（波形/测量/截图）", Path: "sds_control/sds.py"},
		},
	}
}

// ensureConn 惰性连接并校验身份。
func (s *SDS824XHD) ensureConn(ctx context.Context) (device.Conn, error) {
	if s.conn != nil {
		return s.conn, nil
	}
	conn, err := device.Open(s.cfg)
	if err != nil {
		return nil, err
	}
	idnCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	idn, err := conn.Query(idnCtx, "*IDN?")
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("identity check failed: %w", err)
	}
	if !strings.Contains(idn, "SDS") {
		_ = conn.Close()
		return nil, fmt.Errorf("identity mismatch: %q is not a Siglent SDS scope", idn)
	}
	s.conn = conn
	return conn, nil
}

func (s *SDS824XHD) ReadState(ctx context.Context) (map[string]model.FieldState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.ensureConn(ctx); err != nil {
		return nil, err
	}
	sess, done, err := device.Scoped(ctx, s.conn)
	if err != nil {
		return nil, err
	}
	defer done()

	now := time.Now().UTC()
	fields := make(map[string]model.FieldState, 40)
	put := func(key string, value any) {
		fields[key] = model.FieldState{
			Value: value, Quality: model.QualityConfirmed, Source: "device",
			ObservedAt: now, FieldRevision: 1, ConnectionGeneration: "sds824xhd",
		}
	}

	idn, err := sess.Query(ctx, "*IDN?")
	if err != nil {
		return nil, err
	}
	put("idn", idn)

	if v, err := sess.Query(ctx, "TDIV?"); err == nil {
		if tb, err := parseSI(v); err == nil {
			put("timebase", tb)
		}
	}
	if v, err := sess.Query(ctx, "TRDL?"); err == nil {
		put("trigger_delay", parseFloat(v))
	}
	if v, err := sess.Query(ctx, "TRIG:MODE?"); err == nil {
		put("trigger_mode", normalizeTriggerMode(v))
	}
	if v, err := sess.Query(ctx, "TRIG:EDGE:SOUR?"); err == nil {
		put("trigger_source", shortState(v))
	}
	if v, err := sess.Query(ctx, "TRIG:EDGE:LEV?"); err == nil {
		put("trigger_level", parseFloat(v))
	}
	if v, err := sess.Query(ctx, "TRIG:EDGE:SLOP?"); err == nil {
		put("trigger_slope", normalizeSlope(v))
	}
	if v, err := sess.Query(ctx, "ACQ:SRAT?"); err == nil {
		put("sample_rate", parseFloat(v))
	}
	if v, err := sess.Query(ctx, "ACQ:MDEP?"); err == nil {
		put("memory_depth", shortState(v))
	}
	if v, err := sess.Query(ctx, "ACQ:TYPE?"); err == nil {
		put("acquire_type", normalizeAcquireType(v))
	}

	for _, ch := range sdsChannels {
		p := "ch" + ch
		if v, err := sess.Query(ctx, "C"+ch+":TRA?"); err == nil {
			put(p+"_display", kvBool(firstToken(v)))
		}
		if v, err := sess.Query(ctx, "C"+ch+":VDIV?"); err == nil {
			if scale, err := parseSI(v); err == nil {
				put(p+"_scale", scale)
			}
		}
		if v, err := sess.Query(ctx, "C"+ch+":OFST?"); err == nil {
			put(p+"_offset", parseFloat(v))
		}
		if v, err := sess.Query(ctx, "CHAN"+ch+":COUP?"); err == nil {
			put(p+"_coupling", normalizeCoupling(v))
		}
		if v, err := sess.Query(ctx, "C"+ch+":ATTN?"); err == nil {
			put(p+"_attenuation", parseFloat(v))
		}
	}
	put("connection", "ok")
	return fields, nil
}

func (s *SDS824XHD) Execute(ctx context.Context, op string, args map[string]any) (map[string]any, error) {
	// VNC 读屏**不经过 SCPI**：在建立/校验仪器连接之前直接返回。
	// 放在这里（而不是 switch 里）是刻意的——否则一次读屏会先开 VISA 会话，
	// 既违背"不占 SCPI"的设计，也会被 SCPI 会话的卡顿连累。
	if op == "screenshot_frame" {
		return s.screenFrame(ctx, args)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.ensureConn(ctx); err != nil {
		return nil, err
	}
	sess, done, err := device.Scoped(ctx, s.conn)
	if err != nil {
		return nil, err
	}
	defer done()

	switch {
	case op == "run":
		if err := sess.Write(ctx, ":TRIGger:RUN"); err != nil {
			return nil, err
		}
		return map[string]any{"running": true}, nil
	case op == "stop":
		if err := sess.Write(ctx, ":TRIGger:STOP"); err != nil {
			return nil, err
		}
		return map[string]any{"running": false}, nil
	case op == "single":
		if err := sess.Write(ctx, ":TRIGger:SINGle"); err != nil {
			return nil, err
		}
		return map[string]any{"single": true}, nil
	case op == "set_timebase":
		changed := false
		if v, ok := floatArg(args, "timebase"); ok {
			if err := sess.Write(ctx, "TIM:SCAL "+formatSI(v)); err != nil {
				return nil, err
			}
			changed = true
		}
		if v, ok := floatArg(args, "delay"); ok {
			if err := sess.Write(ctx, "TIM:DEL "+formatSI(v)); err != nil {
				return nil, err
			}
			changed = true
		}
		if !changed {
			return nil, fmt.Errorf("at least one of timebase/delay is required")
		}
		return s.readback(ctx, sess, []string{"timebase", "trigger_delay"})
	case op == "set_trigger":
		changed := false
		if v, ok := args["mode"].(string); ok && v != "" {
			mode, err := enumArg(args, "mode", sdsTriggerModes)
			if err != nil {
				return nil, err
			}
			if err := sess.Write(ctx, "TRIG:MODE "+scpiTriggerMode(mode)); err != nil {
				return nil, err
			}
			changed = true
		}
		if v, ok := args["source"].(string); ok && v != "" {
			src, err := enumArg(args, "source", []string{"C1", "C2", "C3", "C4", "EXT"})
			if err != nil {
				return nil, err
			}
			if err := sess.Write(ctx, "TRIG:EDGE:SOUR "+src); err != nil {
				return nil, err
			}
			changed = true
		}
		if v, ok := floatArg(args, "level"); ok {
			if err := sess.Write(ctx, "TRIG:EDGE:LEV "+formatSI(v)+"V"); err != nil {
				return nil, err
			}
			changed = true
		}
		if v, ok := args["slope"].(string); ok && v != "" {
			slope, err := enumArg(args, "slope", sdsSlopes)
			if err != nil {
				return nil, err
			}
			if err := sess.Write(ctx, "TRIG:EDGE:SLOP "+scpiSlope(slope)); err != nil {
				return nil, err
			}
			changed = true
		}
		if !changed {
			return nil, fmt.Errorf("at least one of mode/source/level/slope is required")
		}
		return s.readback(ctx, sess, []string{"trigger_mode", "trigger_source", "trigger_level", "trigger_slope"})
	case op == "set_acquire":
		kind, err := enumArg(args, "type", []string{"NORMAL", "PEAK", "AVERAGE", "ERES"})
		if err != nil {
			return nil, err
		}
		cmd := "ACQ:TYPE " + scpiAcquireType(kind)
		if count, ok := floatArg(args, "count"); ok {
			cmd += "," + formatInt(count)
		}
		if err := sess.Write(ctx, cmd); err != nil {
			return nil, err
		}
		out, err := s.readback(ctx, sess, []string{"acquire_type"})
		if err != nil {
			return nil, err
		}
		// 如实报"设备没照做"：SDS 没有错误队列，写成功不等于生效。
		if got, _ := out["acquire_type"].(string); !strings.EqualFold(got, kind) {
			return out, fmt.Errorf("device did not apply acquire type: requested %s, readback %s（SDS 无错误队列，无法判断原因；可能是分段采集开启或该模式不受支持）", kind, got)
		}
		return out, nil
	case op == "waveform":
		channel := "C1"
		if v, ok := args["channel"].(string); ok && v != "" {
			ch, err := enumArg(args, "channel", []string{"C1", "C2", "C3", "C4"})
			if err != nil {
				return nil, err
			}
			channel = ch
		}
		points := 1600
		if v, ok := floatArg(args, "points"); ok {
			points = int(v)
		}
		if points < 100 || points > 5000 {
			return nil, fmt.Errorf("points out of range 100..5000")
		}
		return s.readWaveform(ctx, sess, channel, points)

	case op == "measure":
		out := make(map[string]any)
		for _, slot := range []string{"1", "2", "3", "4"} {
			kind, _ := sess.Query(ctx, "MEAS:ADV:P"+slot+":TYPE?")
			value, _ := sess.Query(ctx, "MEAS:ADV:P"+slot+":VAL?")
			out["p"+slot] = map[string]any{"type": shortState(kind), "value": value}
		}
		return out, nil
	case op == "read_measure":
		slot, ok := floatArg(args, "slot")
		if !ok {
			return nil, fmt.Errorf("slot must be a number")
		}
		if slot < 1 || slot > 12 {
			return nil, fmt.Errorf("slot out of range 1..12")
		}
		n := formatInt(slot)
		kind, _ := sess.Query(ctx, "MEAS:ADV:P"+n+":TYPE?")
		value, err := sess.Query(ctx, "MEAS:ADV:P"+n+":VAL?")
		if err != nil {
			return nil, err
		}
		return map[string]any{"slot": slot, "type": shortState(kind), "value": strings.TrimSpace(value)}, nil
	case op == "auto_scale":
		ch := "1"
		if v, ok := floatArg(args, "channel"); ok {
			ch = formatInt(v)
		}
		// 只动目标通道（SCPI 闭环），不用 :AUTOSET —— 那是全局破坏性命令。
		if err := sess.Write(ctx, "C"+ch+":TRA ON"); err != nil {
			return nil, err
		}
		if err := sess.Write(ctx, "TRIG:EDGE:SOUR C"+ch); err != nil {
			return nil, err
		}
		if err := sess.Write(ctx, "TRIG:MODE AUTO"); err != nil {
			return nil, err
		}
		return map[string]any{"channel": ch, "note": "已开通道并切 AUTO 触发；垂直档位需按实际信号调整"}, nil
	}

	ch, action, ok := splitChannelOp(op)
	if !ok {
		return nil, fmt.Errorf("unknown operation %q", op)
	}
	switch action {
	case "set_channel":
		return s.setChannel(ctx, sess, ch, args)
	case "measure":
		kind := "PKPK"
		if v, ok := args["type"].(string); ok && v != "" {
			kind = strings.ToUpper(v)
		}
		// 用 SIMPle 组做单通道测量。手册（p.181-182）写明三条命令各司其职：
		//   :MEASure:SIMPle:SOURce <C1..C4>   —— 设源
		//   :MEASure:SIMPle:ITEM <type>,ON    —— 开测量项（**不带通道**）
		//   :MEASure:SIMPle:VALue? <type>     —— 取值（**只接类型**）
		// 写成 `VALue? C1,PKPK` 会超时（实测 VI_ERROR_TMO）——命令不能猜。
		if err := sess.Write(ctx, ":MEASure:MODE SIMPle"); err != nil {
			return nil, err
		}
		if err := sess.Write(ctx, ":MEASure:SIMPle:SOURce C"+ch); err != nil {
			return nil, err
		}
		if err := sess.Write(ctx, ":MEASure:SIMPle:ITEM "+kind+",ON"); err != nil {
			return nil, err
		}
		value, err := sess.Query(ctx, ":MEASure:SIMPle:VALue? "+kind)
		if err != nil {
			return nil, err
		}
		return map[string]any{"channel": ch, "type": kind, "value": strings.TrimSpace(value)}, nil
	case "screenshot":
		return s.screenshot(ctx, sess)
	default:
		return nil, fmt.Errorf("unknown operation %q", op)
	}
}

// readWaveform 按官方 WAVeform:PREamble + WAVeform:DATA 路径读取真实波形。
//
// 关键安全纪律：采集运行中反复 WAV:DATA? 会把 SDS824X HD 的采集引擎卡死
// （状态恒 Arm、0 字节、只有重启能救）。所以必须先 STOP，读完再按原状态 RUN。
// 整个过程持有插件互斥锁，人工写操作不会插进"停-读-跑"中间。
func (s *SDS824XHD) readWaveform(ctx context.Context, sess device.Conn, channel string, points int) (map[string]any, error) {
	status, _ := sess.Query(ctx, ":TRIGger:STATus?")
	wasRunning := !strings.EqualFold(strings.TrimSpace(status), "Stop")
	if wasRunning {
		if err := sess.Write(ctx, ":TRIGger:STOP"); err != nil {
			return nil, err
		}
		time.Sleep(350 * time.Millisecond)
	}
	defer func() {
		if wasRunning {
			_ = sess.Write(ctx, ":TRIGger:RUN")
			time.Sleep(120 * time.Millisecond)
		}
	}()

	// 备份并恢复波形读取参数，避免一次刷新改变用户设置。
	oldPoints, _ := sess.Query(ctx, "WAV:POIN?")
	oldWidth, _ := sess.Query(ctx, "WAV:WIDT?")
	defer func() {
		if oldPoints != "" {
			_ = sess.Write(ctx, "WAV:POIN "+oldPoints)
		}
		if oldWidth != "" {
			_ = sess.Write(ctx, "WAV:WIDT "+oldWidth)
		}
	}()

	if err := sess.Write(ctx, "WAV:SOUR "+channel); err != nil {
		return nil, err
	}
	if err := sess.Write(ctx, "WAV:WIDT WORD"); err != nil {
		return nil, err
	}
	if err := sess.Write(ctx, "WAV:POIN "+strconv.Itoa(points)); err != nil {
		return nil, err
	}
	if err := sess.Write(ctx, "WAV:STAR 0"); err != nil {
		return nil, err
	}

	pre, err := sess.QueryBlock(ctx, "WAV:PRE?", 4096)
	if err != nil {
		return nil, fmt.Errorf("read waveform preamble: %w", err)
	}
	if len(pre) < 0xB8 {
		return nil, fmt.Errorf("waveform preamble too short: %d bytes", len(pre))
	}
	vdiv := math.Float32frombits(binary.LittleEndian.Uint32(pre[0x9C:]))
	offset := math.Float32frombits(binary.LittleEndian.Uint32(pre[0xA0:]))
	codeScale := math.Float32frombits(binary.LittleEndian.Uint32(pre[0xA4:]))
	interval := math.Float32frombits(binary.LittleEndian.Uint32(pre[0xB0:]))
	if codeScale == 0 || interval <= 0 {
		return nil, fmt.Errorf("invalid preamble: code=%v interval=%v", codeScale, interval)
	}

	blob, err := sess.QueryBlock(ctx, "WAV:DATA?", points*2+1024)
	if err != nil {
		return nil, fmt.Errorf("read waveform data: %w", err)
	}
	if len(blob) < points*2 {
		return nil, fmt.Errorf("waveform data short: got %d bytes, want %d", len(blob), points*2)
	}
	blob = blob[:points*2]
	volts := make([]float64, points)
	minV, maxV := math.Inf(1), math.Inf(-1)
	for i := 0; i < points; i++ {
		raw := int16(binary.LittleEndian.Uint16(blob[i*2:]))
		v := float64(raw)/float64(codeScale)*float64(vdiv) - float64(offset)
		volts[i] = v
		if v < minV {
			minV = v
		}
		if v > maxV {
			maxV = v
		}
	}
	return map[string]any{
		"channel": channel, "points": points, "volts": volts,
		"interval_s": float64(interval), "time_span_s": float64(interval) * float64(points),
		"vdiv_v": float64(vdiv), "offset_v": float64(offset),
		"min_v": minV, "max_v": maxV, "captured_at": time.Now().UTC(),
		"was_running": wasRunning,
	}, nil
}

func (s *SDS824XHD) setChannel(ctx context.Context, sess device.Conn, ch string, args map[string]any) (map[string]any, error) {
	// 通道 OFF 时写 SCALe/OFFSet 会被设备静默忽略（无错误码），所以先开通道，
	// 设完参数再按请求关回去。这是 AGENTS.md 铁律 16c 的实测行为。
	displayArg, hasDisplay := args["display"].(bool)
	needEnable := false
	if hasDisplay && displayArg {
		needEnable = true
	}
	if !hasDisplay {
		needEnable = true
	}
	if needEnable {
		if err := sess.Write(ctx, "C"+ch+":TRA ON"); err != nil {
			return nil, err
		}
	}
	// 先 scale 后 offset：改 SCALe 会等比缩放 offset（设备主动改写以保持屏幕位置）。
	if v, ok := floatArg(args, "scale"); ok {
		if err := sess.Write(ctx, "C"+ch+":VDIV "+formatSI(v)+"V"); err != nil {
			return nil, err
		}
	}
	if v, ok := floatArg(args, "offset"); ok {
		if err := sess.Write(ctx, "C"+ch+":OFST "+formatSI(v)+"V"); err != nil {
			return nil, err
		}
	}
	if v, ok := args["coupling"].(string); ok && v != "" {
		cpl, err := enumArg(args, "coupling", sdsCouplings)
		if err != nil {
			return nil, err
		}
		// 写形式是短关键字 COUP（手册的全拼 COUPling 在这台机器上不生效）。
		if err := sess.Write(ctx, "CHAN"+ch+":COUP "+cpl); err != nil {
			return nil, err
		}
	}
	if v, ok := floatArg(args, "attenuation"); ok {
		if err := sess.Write(ctx, "C"+ch+":ATTN "+formatSI(v)); err != nil {
			return nil, err
		}
	}
	if hasDisplay && !displayArg {
		if err := sess.Write(ctx, "C"+ch+":TRA OFF"); err != nil {
			return nil, err
		}
	}
	p := "ch" + ch
	return s.readback(ctx, sess, []string{p + "_display", p + "_scale", p + "_offset", p + "_coupling", p + "_attenuation"})
}

func (s *SDS824XHD) screenshot(ctx context.Context, sess device.Conn) (map[string]any, error) {
	// PRIN? 返回位图块。SDS 的截图在 VXI-11 上带 TMC 头，helper 已按块长度读满。
	// PRIN? BMP 返回位图块（整屏 800x480 24bit ≈ 1.15MB）。
	// helper 的 READ 上限是 64KB，所以这里必须给足 maxBytes 让它循环读满。
	data, err := sess.QueryBlock(ctx, "PRIN? BMP", 8<<20)
	if err != nil {
		return nil, fmt.Errorf("screenshot: %w", err)
	}
	return map[string]any{
		"format": "bmp",
		"bytes":  len(data),
		"base64": encodeBase64(data),
		"note":   "BMP 可直接转 PNG 供视觉判断；无视觉能力时用像素分析",
	}, nil
}

func (s *SDS824XHD) readback(ctx context.Context, sess device.Conn, keys []string) (map[string]any, error) {
	if _, err := sess.Query(ctx, "*OPC?"); err != nil {
		return nil, fmt.Errorf("sync after write: %w", err)
	}
	out := make(map[string]any, len(keys))
	for _, key := range keys {
		switch {
		case key == "timebase":
			if v, err := sess.Query(ctx, "TDIV?"); err == nil {
				if tb, err := parseSI(v); err == nil {
					out[key] = tb
				}
			}
		case key == "trigger_delay":
			if v, err := sess.Query(ctx, "TRDL?"); err == nil {
				out[key] = parseFloat(v)
			}
		case key == "trigger_mode":
			if v, err := sess.Query(ctx, "TRIG:MODE?"); err == nil {
				out[key] = normalizeTriggerMode(v)
			}
		case key == "trigger_source":
			if v, err := sess.Query(ctx, "TRIG:EDGE:SOUR?"); err == nil {
				out[key] = shortState(v)
			}
		case key == "trigger_level":
			if v, err := sess.Query(ctx, "TRIG:EDGE:LEV?"); err == nil {
				out[key] = parseFloat(v)
			}
		case key == "trigger_slope":
			if v, err := sess.Query(ctx, "TRIG:EDGE:SLOP?"); err == nil {
				out[key] = normalizeSlope(v)
			}
		case key == "acquire_type":
			if v, err := sess.Query(ctx, "ACQ:TYPE?"); err == nil {
				out[key] = normalizeAcquireType(v)
			}
		default:
			ch, field := splitChannelField(key)
			if ch == "" {
				continue
			}
			switch field {
			case "display":
				if v, err := sess.Query(ctx, "C"+ch+":TRA?"); err == nil {
					out[key] = kvBool(firstToken(v))
				}
			case "scale":
				if v, err := sess.Query(ctx, "C"+ch+":VDIV?"); err == nil {
					if scale, err := parseSI(v); err == nil {
						out[key] = scale
					}
				}
			case "offset":
				if v, err := sess.Query(ctx, "C"+ch+":OFST?"); err == nil {
					out[key] = parseFloat(v)
				}
			case "coupling":
				if v, err := sess.Query(ctx, "CHAN"+ch+":COUP?"); err == nil {
					out[key] = normalizeCoupling(v)
				}
			case "attenuation":
				if v, err := sess.Query(ctx, "C"+ch+":ATTN?"); err == nil {
					out[key] = parseFloat(v)
				}
			}
		}
	}
	return out, nil
}

func (s *SDS824XHD) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.conn != nil {
		return s.conn.Close()
	}
	return nil
}

// splitChannelField 把 `ch2_scale` 拆成 ("2", "scale")。
func splitChannelField(key string) (string, string) {
	if !strings.HasPrefix(key, "ch") {
		return "", ""
	}
	rest := key[2:]
	idx := strings.Index(rest, "_")
	if idx <= 0 {
		return "", ""
	}
	ch := rest[:idx]
	if ch != "1" && ch != "2" && ch != "3" && ch != "4" {
		return "", ""
	}
	return ch, rest[idx+1:]
}

// normalizeTriggerMode 把 SDS 的触发模式归一：`AUTO`/`NORMal`/`SINGle`/`STOP`。
func normalizeTriggerMode(resp string) string {
	text := shortState(resp)
	switch {
	case strings.HasPrefix(text, "AUTO"):
		return "AUTO"
	case strings.HasPrefix(text, "NORM"):
		return "NORMAL"
	case strings.HasPrefix(text, "SING"):
		return "SINGLE"
	case strings.HasPrefix(text, "STOP"):
		return "STOP"
	}
	return text
}

func scpiTriggerMode(mode string) string {
	switch mode {
	case "NORMAL":
		return "NORM"
	case "SINGLE":
		return "SING"
	}
	return mode
}

// normalizeSlope：`RISing`→`RISING`、`FALLing`→`FALLING`。
func normalizeSlope(resp string) string {
	text := shortState(resp)
	switch {
	case strings.HasPrefix(text, "RIS"):
		return "RISING"
	case strings.HasPrefix(text, "FALL"):
		return "FALLING"
	case strings.HasPrefix(text, "ALT"):
		return "ALTERNATE"
	}
	return text
}

func scpiSlope(slope string) string {
	switch slope {
	case "RISING":
		return "RIS"
	case "FALLING":
		return "FALL"
	case "ALTERNATE":
		return "ALT"
	}
	return slope
}

// normalizeAcquireType：`NORMal`→`NORMAL`、`AVERage,16`→`AVERAGE`、`ERES,0.5`→`ERES`。
func normalizeAcquireType(resp string) string {
	text := shortState(resp)
	if idx := strings.Index(text, ","); idx >= 0 {
		text = text[:idx]
	}
	switch {
	case strings.HasPrefix(text, "NORM"):
		return "NORMAL"
	case strings.HasPrefix(text, "PEAK"):
		return "PEAK"
	case strings.HasPrefix(text, "AVER"):
		return "AVERAGE"
	case strings.HasPrefix(text, "ERES"):
		return "ERES"
	}
	return text
}

func scpiAcquireType(kind string) string {
	switch kind {
	case "NORMAL":
		return "NORM"
	case "AVERAGE":
		return "AVER"
	}
	return kind
}

// normalizeCoupling 解析 `C1:CPL D1M`：D1M = DC + 1MΩ。
//
// 耦合查询回的是"耦合+阻抗"复合码（D1M/A1M/G1M），不是单纯的 DC/AC/GND。
func normalizeCoupling(resp string) string {
	text := shortState(resp)
	if idx := strings.Index(text, " "); idx >= 0 {
		text = strings.TrimSpace(text[idx+1:])
	}
	if text == "" {
		return ""
	}
	switch text[0] {
	case 'D':
		return "DC"
	case 'A':
		return "AC"
	case 'G':
		return "GND"
	}
	return text
}
