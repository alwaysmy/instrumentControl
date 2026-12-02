package instruments

import (
	"context"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/alwaysmy/instrumentHub/internal/device"
	"github.com/alwaysmy/instrumentHub/internal/model"
	"github.com/alwaysmy/instrumentHub/internal/plugin"
)

// DMM34465A 是 Keysight Truevolt 34465A 六位半万用表的完整插件。
//
// 通信：LAN SCPI 就是带端口的 TCP（5025），不需要 VISA。这是"插件自己决定怎么连"
// 的典型例子——同一个插件也能配 VXI-11（transport.kind=visa），只是本机没必要。
//
// 手册可程控面覆盖：
//   - 十种测量功能（DCV/ACV/DCI/ACI/2W/4W 电阻/通断/二极管/频率/周期/电容/温度）
//   - 量程与分辨率、NPLC 积分时间、自动调零、2W/4W 端子
//   - 采样数 SAMPle:COUNt、触发源/触发次数/触发延时
//   - 数学运算：统计（MIN/MAX/AVER/PEAK/SDEV）、NULL、dB、dBm、极限
//   - 单次测量、按当前配置测量、取最近读数
//
// 实测依据（2026-11-30，本机 34465A A.03.02，raw TCP 5025）：每条命令都做过
// 写→回读，探针里出现过的超时命令（SENS:COUN? / SENS:PER:RANG? / SENS:FREQ:RANG? /
// VOLT:DC:NULL:OFFS? / CALC:AVER:PCO? / SYST:DISP:STAT?）都是**不存在的命令形式**，
// 已从实现里剔除。
type DMM34465A struct {
	mu    sync.Mutex
	cfg   device.Config
	conn  device.Conn
	last  map[string]model.FieldState
	model string
}

func NewDMM34465A(cfg plugin.WorkerConfig) (plugin.Runtime, error) {
	transport, err := device.ParseConfig(cfg.Transport)
	if err != nil {
		return nil, err
	}
	transport.TimeoutMS = 8000
	// 不在 initialize 里连设备：离线/未上电是常态，连不上不该让插件起不来
	// （否则 UI 连这台设备支持什么都看不到）。连接与身份校验推迟到首次 I/O。
	return &DMM34465A{cfg: transport, model: "34465A"}, nil
}

// f64 取 float64 指针，用于 FieldSpec/ParamSpec 的可选 min/max/step。
func f64(v float64) *float64 { return &v }

// measurementFunctions 把"用户能选的测量功能"映射到 CONF 命令与单位。
//
// 表驱动是刻意的：新增一个功能只加一行，不用改 UI 或宿主。
var measurementFunctions = []struct {
	Key      string
	Label    string
	Conf     string
	Unit     string
	Decimals int
}{
	{"volt_dc", "直流电压", "VOLT:DC", "V", 9},
	{"volt_ac", "交流电压", "VOLT:AC", "V", 7},
	{"curr_dc", "直流电流", "CURR:DC", "A", 9},
	{"curr_ac", "交流电流", "CURR:AC", "A", 7},
	{"res", "二线电阻", "RES", "Ω", 6},
	{"fres", "四线电阻", "FRES", "Ω", 7},
	{"freq", "频率", "FREQ", "Hz", 6},
	{"period", "周期", "PER", "s", 9},
	{"cap", "电容", "CAP", "F", 9},
	{"cont", "通断", "CONT", "Ω", 4},
	{"diod", "二极管", "DIOD", "V", 6},
	{"temp", "温度", "TEMP", "°C", 4},
}

func measurementKeys() []string {
	out := make([]string, 0, len(measurementFunctions))
	for _, fn := range measurementFunctions {
		out = append(out, fn.Key)
	}
	return out
}

func measurementLabel(key string) string {
	for _, fn := range measurementFunctions {
		if fn.Key == key {
			return fn.Label
		}
	}
	return key
}

func (d *DMM34465A) Manifest() plugin.Manifest {
	return plugin.Manifest{
		ID: "dmm34465a", Name: "Keysight 34465A", Version: "0.3.0", APIVersion: "1",
		Transports: []string{"raw_tcp", "visa"},
		Fields: []plugin.FieldSpec{
			{Key: "reading", Label: "读数", Type: "number", Importance: 100, ReadOnly: true, Decimals: 9},
			{Key: "reading_hint", Label: "读数说明", Type: "string", ReadOnly: true, Hidden: true},
			{Key: "unit", Label: "单位", Type: "string", Importance: 90, ReadOnly: true, Hidden: true},
			{Key: "function", Label: "测量功能", Type: "enum", Importance: 95, Options: measurementKeys(), Group: "function"},
			{Key: "function_label", Label: "功能名称", Type: "string", Importance: 60, ReadOnly: true, Hidden: true},
			{Key: "range", Label: "量程", Type: "number", Unit: "V", Importance: 70, Group: "function", Decimals: 9},
			{Key: "range_auto", Label: "自动量程", Type: "boolean", Importance: 70, Group: "function"},
			{Key: "resolution", Label: "分辨率", Type: "number", Importance: 50, Group: "function", Decimals: 12},
			{Key: "nplc", Label: "积分时间", Type: "number", Unit: "PLC", Importance: 65, Min: f64(0.001), Max: f64(100), Step: f64(0.001), Group: "acquisition", Decimals: 3},
			{Key: "autozero", Label: "自动调零", Type: "enum", Options: []string{"ON", "OFF", "ONCE"}, Importance: 45, Group: "acquisition"},
			{Key: "sample_count", Label: "采样数", Type: "number", Importance: 55, Min: f64(1), Max: f64(100000), Step: f64(1), Group: "trigger"},
			{Key: "trigger_source", Label: "触发源", Type: "enum", Options: []string{"IMM", "BUS", "EXT"}, Importance: 50, Group: "trigger"},
			{Key: "trigger_count", Label: "触发次数", Type: "number", Importance: 45, Min: f64(1), Max: f64(100000), Step: f64(1), Group: "trigger"},
			{Key: "trigger_delay", Label: "触发延时", Type: "number", Unit: "s", Importance: 40, Min: f64(0), Group: "trigger", Decimals: 6},
			{Key: "trigger_delay_auto", Label: "自动触发延时", Type: "boolean", Importance: 30, Group: "trigger"},
			{Key: "math_enabled", Label: "统计", Type: "boolean", Importance: 45, Group: "math"},
			{Key: "math_count", Label: "统计样本数", Type: "number", Importance: 40, Min: f64(1), Max: f64(100000), Step: f64(1), Group: "math"},
			{Key: "stat_min", Label: "最小值", Type: "number", Importance: 50, ReadOnly: true, Group: "math", Decimals: 9},
			{Key: "stat_max", Label: "最大值", Type: "number", Importance: 50, ReadOnly: true, Group: "math", Decimals: 9},
			{Key: "stat_avg", Label: "平均值", Type: "number", Importance: 55, ReadOnly: true, Group: "math", Decimals: 9},
			{Key: "stat_sdev", Label: "标准差", Type: "number", Importance: 40, ReadOnly: true, Group: "math", Decimals: 9},
			{Key: "null_enabled", Label: "NULL 归零", Type: "boolean", Importance: 35, Group: "math"},
			{Key: "idn", Label: "设备标识", Type: "string", ReadOnly: true, Hidden: true},
			{Key: "options", Label: "选件", Type: "string", ReadOnly: true, Hidden: true},
			{Key: "error", Label: "错误队列", Type: "string", ReadOnly: true, Importance: 80},
			{Key: "connection", Label: "连接", Type: "string", ReadOnly: true, Hidden: true},
		},
		Couplings: []plugin.Coupling{{
			ID: "whole-device", Type: "whole-device", Resources: []string{"instrument"},
			Description: "34465A 是单通道仪表：测量功能/量程/触发/数学共用一台设备状态",
		}},
		Operations: []plugin.Operation{
			{
				ID: "read", Label: "单次测量", Risk: "measure",
				Description:   "按当前配置测量一次并返回读数（READ?）",
				Resources:     []string{"instrument"},
				Readback:      []string{"reading", "unit"},
				SettingsGroup: "measure",
			},
			{
				ID: "measure", Label: "指定功能测量", Risk: "measure",
				Description: "切换到指定功能并测量一次（MEAS:xxx?），会改变当前配置",
				Resources:   []string{"instrument"},
				Parameters: map[string]plugin.ParamSpec{
					"function": {Type: "enum", Label: "功能", Required: true, Options: measurementKeys()},
				},
				Readback:      []string{"reading", "function", "function_label", "unit"},
				SideEffects:   []string{"changes measurement configuration"},
				SettingsGroup: "measure",
			},
			{
				ID: "configure", Label: "配置测量", Risk: "config",
				Description: "设置测量功能、量程与分辨率（CONF:<func> [range[,res]]）",
				Resources:   []string{"instrument"},
				Parameters: map[string]plugin.ParamSpec{
					"function":   {Type: "enum", Label: "功能", Required: true, Options: measurementKeys()},
					"range":      {Type: "number", Label: "量程", Required: false, Min: f64(0)},
					"resolution": {Type: "number", Label: "分辨率", Required: false, Min: f64(0)},
				},
				Readback:      []string{"function", "range", "range_auto", "resolution"},
				SettingsGroup: "function",
			},
			{
				ID: "set_range", Label: "设置量程", Risk: "config",
				Description: "固定量程或恢复自动量程（SENS:<func>:RANG / RANG:AUTO）",
				Resources:   []string{"instrument"},
				Parameters: map[string]plugin.ParamSpec{
					"auto":  {Type: "boolean", Label: "自动量程", Required: true},
					"range": {Type: "number", Label: "量程", Required: false, Min: f64(0)},
				},
				Readback:      []string{"range", "range_auto"},
				SettingsGroup: "function",
			},
			{
				ID: "set_nplc", Label: "设置积分时间", Risk: "config",
				Description: "设置 NPLC（0.001~100）；影响噪声与速度",
				Resources:   []string{"instrument"},
				Parameters: map[string]plugin.ParamSpec{
					"nplc": {Type: "number", Label: "NPLC", Required: true, Min: f64(0.001), Max: f64(100)},
				},
				Readback:      []string{"nplc"},
				SettingsGroup: "acquisition",
			},
			{
				ID: "set_autozero", Label: "设置自动调零", Risk: "config",
				Description: "ON/OFF/ONCE",
				Resources:   []string{"instrument"},
				Parameters: map[string]plugin.ParamSpec{
					"mode": {Type: "enum", Label: "模式", Required: true, Options: []string{"ON", "OFF", "ONCE"}},
				},
				Readback:      []string{"autozero"},
				SettingsGroup: "acquisition",
			},
			{
				ID: "set_samples", Label: "设置采样数", Risk: "config",
				Description: "一次触发采集的读数个数（SAMP:COUN）；READ? 返回同样多个值",
				Resources:   []string{"instrument"},
				Parameters: map[string]plugin.ParamSpec{
					"count": {Type: "number", Label: "采样数", Required: true, Min: f64(1), Max: f64(100000)},
				},
				Readback:      []string{"sample_count"},
				SettingsGroup: "trigger",
			},
			{
				ID: "set_trigger", Label: "设置触发", Risk: "config",
				Description: "触发源/触发次数/触发延时（TRIG:SOUR / COUN / DEL）",
				Resources:   []string{"instrument"},
				Parameters: map[string]plugin.ParamSpec{
					"source": {Type: "enum", Label: "触发源", Required: false, Options: []string{"IMM", "BUS", "EXT"}},
					"count":  {Type: "number", Label: "触发次数", Required: false, Min: f64(1), Max: f64(100000)},
					"delay":  {Type: "number", Label: "延时", Unit: "s", Required: false, Min: f64(0)},
				},
				Readback:      []string{"trigger_source", "trigger_count", "trigger_delay", "trigger_delay_auto"},
				SettingsGroup: "trigger",
			},
			{
				ID: "set_math", Label: "设置统计", Risk: "config",
				Description: "开启/关闭统计并设置样本数（CALC:AVER:STAT / COUN）",
				Resources:   []string{"instrument"},
				Parameters: map[string]plugin.ParamSpec{
					"enabled": {Type: "boolean", Label: "启用", Required: true},
					"count":   {Type: "number", Label: "样本数", Required: false, Min: f64(1), Max: f64(100000)},
				},
				Readback:      []string{"math_enabled", "math_count"},
				SettingsGroup: "math",
			},
			{
				ID: "set_null", Label: "NULL 归零", Risk: "config",
				Description: "开启/关闭 NULL 相对测量（SENS:<func>:NULL:STAT）",
				Resources:   []string{"instrument"},
				Parameters: map[string]plugin.ParamSpec{
					"enabled": {Type: "boolean", Label: "启用", Required: true},
				},
				Readback:      []string{"null_enabled"},
				SettingsGroup: "math",
			},
			{
				ID: "last_reading", Label: "最近读数", Risk: "read_only",
				Description: "取最近一次读数，不触发新测量（DATA:LAST?）",
				Resources:   []string{"instrument"},
				Readback:    []string{"reading", "unit"},
			},
			{
				ID: "clear_errors", Label: "清错误队列", Risk: "config",
				Description:   "清空错误队列（*CLS）并回读确认",
				Resources:     []string{"instrument"},
				Readback:      []string{"error"},
				SettingsGroup: "diagnostics",
			},
			{
				ID: "self_test", Label: "自检", Risk: "danger",
				Description:   "运行设备自检（*TST?），耗时数秒；期间不要操作仪器",
				Resources:     []string{"instrument"},
				Confirm:       true,
				SideEffects:   []string{"blocks instrument for several seconds"},
				SettingsGroup: "diagnostics",
			},
		},
		Cards: map[string]plugin.Card{
			// 小卡：读数是脸面（放大），功能与量程压成状态行。
			"small": {
				Supported: true, Layout: "compact",
				Fields: []string{"reading", "function_label", "range"},
				Widgets: []plugin.Widget{
					{Type: "readback", ID: "reading", Field: "reading", Title: "读数", Zone: "main", Primary: true},
					{Type: "text", ID: "func", Field: "function_label", Title: "功能", Zone: "main", Compact: true},
					{Type: "text", ID: "range", Field: "range", Title: "量程", Zone: "main", Compact: true},
				},
			},
			// 中卡：大读数 + 功能/NPLC 两项最常改的设定。
			"medium": {
				Supported: true, Layout: "meter",
				Fields:     []string{"reading", "function", "range", "range_auto", "nplc", "sample_count", "error"},
				Operations: []string{"read", "configure", "set_range", "set_nplc"},
				Widgets: []plugin.Widget{
					{Type: "readback", ID: "reading", Field: "reading", Title: "读数", Zone: "main", Primary: true},
					{Type: "readback", ID: "avg", Field: "stat_avg", Title: "平均", Zone: "footer", Compact: true},
					{Type: "setpoint", ID: "func", Field: "function", Operation: "configure", Title: "功能", Zone: "aside"},
					{Type: "setpoint", ID: "nplc", Field: "nplc", Operation: "set_nplc", Title: "NPLC", Zone: "aside"},
				},
			},
			// 大卡：读数 + 统计 + 趋势图，侧栏放全部测量设定。
			"large": {
				Supported: true, Layout: "split",
				Fields: []string{
					"reading", "function", "range", "range_auto", "resolution", "nplc", "autozero",
					"sample_count", "trigger_source", "trigger_count", "trigger_delay",
					"math_enabled", "stat_min", "stat_max", "stat_avg", "stat_sdev", "null_enabled", "error",
				},
				Operations: []string{"read", "measure", "configure", "set_range", "set_nplc", "set_trigger", "set_math"},
				Widgets: []plugin.Widget{
					{Type: "readback", ID: "reading", Field: "reading", Title: "读数", Zone: "main", Primary: true},
					{Type: "readback", ID: "avg", Field: "stat_avg", Title: "平均", Zone: "footer", Compact: true},
					{Type: "readback", ID: "sdev", Field: "stat_sdev", Title: "标准差", Zone: "footer", Compact: true},
					{Type: "chart", ID: "trend", Field: "reading", Title: "读数趋势", Zone: "main"},
					{Type: "setpoint", ID: "func", Field: "function", Operation: "configure", Title: "功能", Zone: "aside"},
					{Type: "setpoint", ID: "nplc", Field: "nplc", Operation: "set_nplc", Title: "NPLC", Zone: "aside"},
				},
			},
		},
		Settings: []plugin.SettingsGroup{
			{ID: "measure", Label: "测量", Order: 10, Fields: []string{"reading", "unit"}, Operations: []string{"read", "measure", "last_reading"}},
			{ID: "function", Label: "功能与量程", Order: 20, Fields: []string{"function", "range", "range_auto", "resolution"}, Operations: []string{"configure", "set_range"}},
			{ID: "acquisition", Label: "采集", Order: 30, Fields: []string{"nplc", "autozero"}, Operations: []string{"set_nplc", "set_autozero"}},
			{ID: "trigger", Label: "触发", Order: 40, Fields: []string{"sample_count", "trigger_source", "trigger_count", "trigger_delay", "trigger_delay_auto"}, Operations: []string{"set_samples", "set_trigger"}},
			{ID: "math", Label: "数学运算", Order: 50, Fields: []string{"math_enabled", "math_count", "stat_min", "stat_max", "stat_avg", "stat_sdev", "null_enabled"}, Operations: []string{"set_math", "set_null"}},
			{ID: "diagnostics", Label: "诊断", Order: 90, Fields: []string{"error", "idn", "options"}, Operations: []string{"clear_errors", "self_test"}, Advanced: true, Danger: true},
		},
		Poll: plugin.PollSpec{
			Allowed: true, RecommendedMS: 1000, MinMS: 300,
			Fields:          []string{"reading", "error"},
			ReleasePerQuery: true,
		},
		Knowledge: []plugin.KnowledgeRef{{
			ID: "dmm-34465a", Title: "34465A SCPI 命令与实测基准", Path: "keysight_3446x/commands.py",
		}},
	}
}

// ensureConn 惰性连接并校验身份。地址若被 DHCP 分给别的设备，这里就拒绝，
// 绝不把 SCPI 发给未知设备。
func (d *DMM34465A) ensureConn(ctx context.Context) (device.Conn, error) {
	if d.conn != nil {
		return d.conn, nil
	}
	conn, err := device.Open(d.cfg)
	if err != nil {
		return nil, err
	}
	idnCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	idn, err := conn.Query(idnCtx, "*IDN?")
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("identity check failed: %w", err)
	}
	if !strings.Contains(idn, "3446") {
		_ = conn.Close()
		return nil, fmt.Errorf("identity mismatch: %q is not a Truevolt DMM", idn)
	}
	d.conn = conn
	return conn, nil
}

// ReadState 一次开一条连接读完所有字段，读完立刻关（轮询不长期占通道）。
func (d *DMM34465A) ReadState(ctx context.Context) (map[string]model.FieldState, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, err := d.ensureConn(ctx); err != nil {
		return nil, err
	}
	sess, done, err := device.Scoped(ctx, d.conn)
	if err != nil {
		return nil, err
	}
	defer done()

	now := time.Now().UTC()
	fields := make(map[string]model.FieldState, 24)
	put := func(key string, value any) {
		fields[key] = model.FieldState{
			Value: value, Quality: model.QualityConfirmed, Source: "device",
			ObservedAt: now, FieldRevision: 1, ConnectionGeneration: "dmm34465a",
		}
	}
	query := func(cmd string) (string, error) {
		return sess.Query(ctx, cmd)
	}

	idn, err := query("*IDN?")
	if err != nil {
		return nil, err
	}
	put("idn", idn)
	if opts, err := query("*OPT?"); err == nil {
		put("options", opts)
	}

	conf, err := query("CONF?")
	if err != nil {
		return nil, err
	}
	fn, rng, res := parseConf64(conf)
	put("function", fn)
	put("function_label", measurementLabel(fn))
	put("range", rng)
	put("resolution", res)
	put("unit", unitOf64(fn))

	if v, err := query("SENS:" + scpiFunc(fn) + ":RANG:AUTO?"); err == nil {
		put("range_auto", v == "1")
	}
	if v, err := query("SENS:" + scpiFunc(fn) + ":NPLC?"); err == nil {
		put("nplc", parseFloat(v))
	}
	if v, err := query("SENS:" + scpiFunc(fn) + ":ZERO:AUTO?"); err == nil {
		switch v {
		case "1":
			put("autozero", "ON")
		case "0":
			put("autozero", "OFF")
		default:
			put("autozero", v)
		}
	}
	if v, err := query("SENS:" + scpiFunc(fn) + ":NULL:STAT?"); err == nil {
		put("null_enabled", v == "1")
	}
	if v, err := query("SAMP:COUN?"); err == nil {
		put("sample_count", parseFloat(v))
	}
	if v, err := query("TRIG:SOUR?"); err == nil {
		put("trigger_source", v)
	}
	if v, err := query("TRIG:COUN?"); err == nil {
		put("trigger_count", parseFloat(v))
	}
	if v, err := query("TRIG:DEL?"); err == nil {
		put("trigger_delay", parseFloat(v))
	}
	if v, err := query("TRIG:DEL:AUTO?"); err == nil {
		put("trigger_delay_auto", v == "1")
	}
	if v, err := query("CALC:AVER:STAT?"); err == nil {
		put("math_enabled", v == "1")
	}
	if v, err := query("CALC:AVER:COUN?"); err == nil {
		put("math_count", parseFloat(v))
	}
	if v, err := query("CALC:AVER:MIN?"); err == nil {
		put("stat_min", parseFloat(v))
	}
	if v, err := query("CALC:AVER:MAX?"); err == nil {
		put("stat_max", parseFloat(v))
	}
	if v, err := query("CALC:AVER:AVER?"); err == nil {
		put("stat_avg", parseFloat(v))
	}
	if v, err := query("CALC:AVER:SDEV?"); err == nil {
		put("stat_sdev", parseFloat(v))
	}
	// 读数取最近一次，不触发新测量（查询无副作用）。
	//
	// 注意哨兵值：34465A 在"没有可用读数"时回 9.91E37（改过 CONF 之后就会这样）。
	// 把它当真实读数展示会让人以为测到了 9.9e37 V——必须标成 unknown 并说明原因。
	if v, err := query("DATA:LAST?"); err == nil {
		if reading, ok := parseReading(v); ok {
			put("reading", reading)
			put("reading_hint", "")
		} else {
			fields["reading"] = model.FieldState{
				Value: nil, Quality: model.QualityUnknown, Source: "device",
				ObservedAt: now, FieldRevision: 1, ConnectionGeneration: "dmm34465a",
			}
			fields["reading_hint"] = model.FieldState{
				Value: "无可用读数（改过测量配置或尚未测量）", Quality: model.QualityUnknown,
				Source: "system", ObservedAt: now, FieldRevision: 1, ConnectionGeneration: "dmm34465a",
			}
		}
	}

	// 错误队列放最后：上面任何一条命令有问题都会在这里浮出来。
	if v, err := query("SYST:ERR?"); err == nil {
		put("error", normalizeError(v))
	}
	put("connection", "ok")
	d.last = fields
	return fields, nil
}

func (d *DMM34465A) Execute(ctx context.Context, op string, args map[string]any) (map[string]any, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, err := d.ensureConn(ctx); err != nil {
		return nil, err
	}
	sess, done, err := device.Scoped(ctx, d.conn)
	if err != nil {
		return nil, err
	}
	defer done()

	write := func(cmd string) error { return sess.Write(ctx, cmd) }
	query := func(cmd string) (string, error) { return sess.Query(ctx, cmd) }

	switch op {
	case "read":
		resp, err := query("READ?")
		if err != nil {
			return nil, err
		}
		if v, ok := parseReading(resp); ok {
			return map[string]any{"reading": v, "raw": resp}, nil
		}
		return nil, fmt.Errorf("no valid reading from device: %q", resp)

	case "last_reading":
		resp, err := query("DATA:LAST?")
		if err != nil {
			return nil, err
		}
		if v, ok := parseReading(resp); ok {
			return map[string]any{"reading": v, "raw": resp}, nil
		}
		return nil, fmt.Errorf("no valid reading from device: %q", resp)

	case "measure":
		fn, err := enumArg(args, "function", measurementKeys())
		if err != nil {
			return nil, err
		}
		resp, err := query("MEAS:" + scpiFunc(fn) + "?")
		if err != nil {
			return nil, err
		}
		if v, ok := parseReading(resp); ok {
			return map[string]any{"reading": v, "function": fn, "raw": resp}, nil
		}
		return nil, fmt.Errorf("no valid reading for %s: %q（9.9E37 = 超量程/开路/无信号）", fn, resp)

	case "configure":
		fn, err := enumArg(args, "function", measurementKeys())
		if err != nil {
			return nil, err
		}
		cmd := "CONF:" + scpiFunc(fn)
		parts := make([]string, 0, 2)
		if rng, ok := floatArg(args, "range"); ok {
			parts = append(parts, formatNum(rng))
		}
		if res, ok := floatArg(args, "resolution"); ok {
			if len(parts) == 0 {
				// 只给分辨率时必须先占位量程（DEF）
				parts = append(parts, "DEF")
			}
			parts = append(parts, formatNum(res))
		}
		if len(parts) > 0 {
			cmd += " " + strings.Join(parts, ",")
		}
		if err := write(cmd); err != nil {
			return nil, err
		}
		return d.readback(ctx, sess, []string{"function", "range", "resolution", "range_auto"})

	case "set_range":
		auto, ok := args["auto"].(bool)
		if !ok {
			return nil, fmt.Errorf("auto must be a boolean")
		}
		fn := d.currentFunction(ctx, sess)
		if auto {
			if err := write("SENS:" + scpiFunc(fn) + ":RANG:AUTO ON"); err != nil {
				return nil, err
			}
		} else {
			rng, ok := floatArg(args, "range")
			if !ok {
				return nil, fmt.Errorf("range is required when auto=false")
			}
			if err := write("SENS:" + scpiFunc(fn) + ":RANG " + formatNum(rng)); err != nil {
				return nil, err
			}
			if err := write("SENS:" + scpiFunc(fn) + ":RANG:AUTO OFF"); err != nil {
				return nil, err
			}
		}
		return d.readback(ctx, sess, []string{"range", "range_auto"})

	case "set_nplc":
		nplc, ok := floatArg(args, "nplc")
		if !ok {
			return nil, fmt.Errorf("nplc must be a number")
		}
		if nplc < 0.001 || nplc > 100 {
			return nil, fmt.Errorf("nplc out of range 0.001..100")
		}
		fn := d.currentFunction(ctx, sess)
		if err := write("SENS:" + scpiFunc(fn) + ":NPLC " + formatNum(nplc)); err != nil {
			return nil, err
		}
		return d.readback(ctx, sess, []string{"nplc"})

	case "set_autozero":
		mode, err := enumArg(args, "mode", []string{"ON", "OFF", "ONCE"})
		if err != nil {
			return nil, err
		}
		fn := d.currentFunction(ctx, sess)
		if err := write("SENS:" + scpiFunc(fn) + ":ZERO:AUTO " + strings.ToUpper(mode)); err != nil {
			return nil, err
		}
		return d.readback(ctx, sess, []string{"autozero"})

	case "set_samples":
		count, ok := floatArg(args, "count")
		if !ok {
			return nil, fmt.Errorf("count must be a number")
		}
		if count < 1 || count > 100000 {
			return nil, fmt.Errorf("count out of range 1..100000")
		}
		if err := write("SAMP:COUN " + formatInt(count)); err != nil {
			return nil, err
		}
		return d.readback(ctx, sess, []string{"sample_count"})

	case "set_trigger":
		changed := false
		if src, ok := args["source"].(string); ok && src != "" {
			upper := strings.ToUpper(src)
			if upper != "IMM" && upper != "BUS" && upper != "EXT" {
				return nil, fmt.Errorf("source must be IMM, BUS or EXT")
			}
			if err := write("TRIG:SOUR " + upper); err != nil {
				return nil, err
			}
			changed = true
		}
		if count, ok := floatArg(args, "count"); ok {
			if err := write("TRIG:COUN " + formatInt(count)); err != nil {
				return nil, err
			}
			changed = true
		}
		if delay, ok := floatArg(args, "delay"); ok {
			if err := write("TRIG:DEL " + formatNum(delay)); err != nil {
				return nil, err
			}
			changed = true
		}
		if !changed {
			return nil, fmt.Errorf("at least one of source/count/delay is required")
		}
		return d.readback(ctx, sess, []string{"trigger_source", "trigger_count", "trigger_delay", "trigger_delay_auto"})

	case "set_math":
		enabled, ok := args["enabled"].(bool)
		if !ok {
			return nil, fmt.Errorf("enabled must be a boolean")
		}
		if count, ok := floatArg(args, "count"); ok {
			if err := write("CALC:AVER:COUN " + formatInt(count)); err != nil {
				return nil, err
			}
		}
		state := "OFF"
		if enabled {
			state = "ON"
		}
		if err := write("CALC:AVER:STAT " + state); err != nil {
			return nil, err
		}
		return d.readback(ctx, sess, []string{"math_enabled", "math_count"})

	case "set_null":
		enabled, ok := args["enabled"].(bool)
		if !ok {
			return nil, fmt.Errorf("enabled must be a boolean")
		}
		fn := d.currentFunction(ctx, sess)
		state := "OFF"
		if enabled {
			state = "ON"
		}
		if err := write("SENS:" + scpiFunc(fn) + ":NULL:STAT " + state); err != nil {
			return nil, err
		}
		return d.readback(ctx, sess, []string{"null_enabled"})

	case "clear_errors":
		if err := write("*CLS"); err != nil {
			return nil, err
		}
		resp, err := query("SYST:ERR?")
		if err != nil {
			return nil, err
		}
		return map[string]any{"error": normalizeError(resp)}, nil

	case "self_test":
		resp, err := query("*TST?")
		if err != nil {
			return nil, err
		}
		return map[string]any{"self_test": resp, "passed": strings.HasPrefix(resp, "+0")}, nil

	default:
		return nil, fmt.Errorf("unknown operation %q", op)
	}
}

// readback 做"写→同步→回读"里的后两步：*OPC? 同步后逐字段回读。
func (d *DMM34465A) readback(ctx context.Context, sess device.Conn, keys []string) (map[string]any, error) {
	if _, err := sess.Query(ctx, "*OPC?"); err != nil {
		return nil, fmt.Errorf("sync after write: %w", err)
	}
	out := make(map[string]any, len(keys))
	for _, key := range keys {
		cmd := map[string]string{
			"function":           "CONF?",
			"range":              "",
			"range_auto":         "",
			"resolution":         "",
			"nplc":               "",
			"autozero":           "",
			"sample_count":       "SAMP:COUN?",
			"trigger_source":     "TRIG:SOUR?",
			"trigger_count":      "TRIG:COUN?",
			"trigger_delay":      "TRIG:DEL?",
			"trigger_delay_auto": "TRIG:DEL:AUTO?",
			"math_enabled":       "CALC:AVER:STAT?",
			"math_count":         "CALC:AVER:COUN?",
			"null_enabled":       "",
		}[key]
		// function/range/resolution 三者同源于一条 CONF?：只查一次，避免拼出
		// `SENS:VOLT:DC:` 这种残命令（那会静默超时，比报错更难查）。
		if key == "function" || key == "range" || key == "resolution" {
			if _, done := out["function"]; !done {
				conf, err := sess.Query(ctx, "CONF?")
				if err != nil {
					return nil, fmt.Errorf("readback CONF?: %w", err)
				}
				fn, rng, res := parseConf64(conf)
				out["function"] = fn
				out["range"] = rng
				out["resolution"] = res
			}
			continue
		}
		if cmd == "" {
			fn := d.currentFunction(ctx, sess)
			cmd = "SENS:" + scpiFunc(fn) + ":" + map[string]string{
				"range":        "RANG?",
				"range_auto":   "RANG:AUTO?",
				"nplc":         "NPLC?",
				"autozero":     "ZERO:AUTO?",
				"null_enabled": "NULL:STAT?",
			}[key]
		}
		resp, err := sess.Query(ctx, cmd)
		if err != nil {
			return nil, fmt.Errorf("readback %s: %w", key, err)
		}
		switch key {
		case "range_auto", "trigger_delay_auto", "math_enabled", "null_enabled":
			out[key] = resp == "1"
		case "autozero":
			switch resp {
			case "1":
				out[key] = "ON"
			case "0":
				out[key] = "OFF"
			default:
				out[key] = resp
			}
		case "trigger_source":
			out[key] = resp
		case "sample_count", "math_count", "trigger_count":
			out[key] = parseFloat(resp)
		default:
			out[key] = parseFloat(resp)
		}
	}
	return out, nil
}

func (d *DMM34465A) currentFunction(ctx context.Context, sess device.Conn) string {
	conf, err := sess.Query(ctx, "CONF?")
	if err != nil {
		return "volt_dc"
	}
	fn, _, _ := parseConf64(conf)
	return fn
}

func (d *DMM34465A) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.conn != nil {
		return d.conn.Close()
	}
	return nil
}

// scpiFunc 把内部功能键映射成 SCPI 的 <function> 段。
//
// 注意 :CONF:VOLT:DC 是冒号嵌套；写成 ":CONF VOLT:DC" 会报 -102 语法错。
func scpiFunc(key string) string {
	for _, fn := range measurementFunctions {
		if fn.Key == key {
			return fn.Conf
		}
	}
	return "VOLT:DC"
}

func unitOf64(key string) string {
	for _, fn := range measurementFunctions {
		if fn.Key == key {
			return fn.Unit
		}
	}
	return ""
}

var confPattern = regexp.MustCompile(`^\s*"?([A-Z:]+)(?:\s+([^,]+)(?:,([^"]+))?)?"?`)

// parseConf 解析 CONF? 的响应：`"VOLT +1.00000000E-01,+1.00000000E-08"`。
func parseConf64(resp string) (fn string, rng float64, res float64) {
	m := confPattern.FindStringSubmatch(strings.TrimSpace(resp))
	if m == nil {
		return "volt_dc", 0, 0
	}
	scpi := strings.ToUpper(m[1])
	fn = "volt_dc"
	for _, cand := range measurementFunctions {
		if cand.Conf == scpi {
			fn = cand.Key
			break
		}
	}
	// CONF? 对 TEMP 会返回 `TEMP FRTD,85,<range>,<res>` 四段，量程在第 3 段。
	if scpi == "TEMP" {
		parts := strings.Split(strings.Trim(resp, `"`), ",")
		if len(parts) >= 4 {
			rng = parseFloat(parts[2])
			res = parseFloat(parts[3])
			return fn, rng, res
		}
	}
	rng = parseFloat(m[2])
	res = parseFloat(m[3])
	return fn, rng, res
}

var numberPattern = regexp.MustCompile(`[-+]?(?:\d+\.?\d*|\.\d+)(?:[EeDd][-+]?\d+)?`)

// parseFloat 从带单位/引号/回显头的响应里取第一个数；无数字返回 0。
//
// 必须先进 stripHeader：`C1:OFST 0.00E+00V` 若不剥头，numberPattern 会抓到
// 通道号 `1`（实测踩过：四个通道的偏置/探头全变成 1/2/3/4）。
func parseFloat(text string) float64 {
	m := numberPattern.FindString(stripHeader(text))
	if m == "" {
		return 0
	}
	return parseFloatStrict(m)
}

func parseFloatStrict(text string) float64 {
	text = strings.ReplaceAll(strings.ReplaceAll(text, "D", "E"), "d", "e")
	v, err := strconv.ParseFloat(text, 64)
	if err != nil {
		return 0
	}
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	return v
}

// noReadingSentinel 是 34465A 的"无可用读数"哨兵值（手册：9.91E37）。
const noReadingSentinel = 9.91e37

// parseReading 解析 DATA:LAST? 的响应并识别哨兵值。
// 返回 ok=false 表示"设备没有可用读数"，调用方必须把它标成 unknown 而不是数值。
func parseReading(resp string) (float64, bool) {
	text := strings.TrimSpace(resp)
	if text == "" || strings.Contains(text, "9.91E+37") || strings.Contains(text, "9.91e+37") {
		return 0, false
	}
	v := parseFloat(text)
	if math.Abs(v) >= noReadingSentinel*0.99 {
		return 0, false
	}
	return v, true
}

// normalizeError 把 `+0,"No error"` 归一成空串，便于 UI 判断"无错误"。
func normalizeError(resp string) string {
	text := strings.TrimSpace(resp)
	if text == "" || strings.HasPrefix(text, "+0,") {
		return ""
	}
	return text
}

func formatNum(v float64) string {
	return strconv.FormatFloat(v, 'E', -1, 64)
}

func formatInt(v float64) string {
	return strconv.FormatInt(int64(math.Round(v)), 10)
}

func floatArg(args map[string]any, key string) (float64, bool) {
	switch v := args[key].(type) {
	case float64:
		return v, true
	case int:
		return float64(v), true
	case int64:
		return float64(v), true
	}
	return 0, false
}

func enumArg(args map[string]any, key string, options []string) (string, error) {
	text, ok := args[key].(string)
	if !ok {
		return "", fmt.Errorf("%s must be a string", key)
	}
	for _, opt := range options {
		if strings.EqualFold(opt, text) {
			return opt, nil
		}
	}
	return "", fmt.Errorf("%s=%q not in %v", key, text, options)
}
