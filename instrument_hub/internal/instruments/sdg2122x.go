package instruments

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/alwaysmy/instrumentHub/internal/device"
	"github.com/alwaysmy/instrumentHub/internal/model"
	"github.com/alwaysmy/instrumentHub/internal/plugin"
)

// SDG2122X 是 Siglent SDG2000X 系列双通道函数/任意波形发生器的插件。
//
// 通信：本机 5025 raw socket **可连不应答**（仓库既有记录，2026-11-30 复验一致），
// 所以走 VXI-11（transport.kind=visa + 原生 visa-helper）。这是"插件自己决定怎么连"
// 的另一个例子：同一个插件换台机器改成 raw_tcp 也能跑，不用改代码。
//
// 命令形态（Siglent 特性，见 sdg_control/commands.py）：
//   - 通道写作 C1/C2；
//   - 参数是**逗号键值对**：`C1:BSWV WVTP,SINE,FRQ,1000HZ,AMP,1.0V`；
//   - 查询响应带回显头：`C1:BSWV WVTP,SINE,FRQ,1.000000E+03HZ,...`；
//   - 没有子参数式查询（`C1:BSWV WVTP?` 实测超时）→ 只能整体查再取键。
type SDG2122X struct {
	mu    sync.Mutex
	cfg   device.Config
	conn  device.Conn
	model string
}

// sdgChannels 是通道清单。两通道的通道级操作按它生成。
var sdgChannels = []string{"1", "2"}

func NewSDG2122X(cfg plugin.WorkerConfig) (plugin.Runtime, error) {
	transport, err := device.ParseConfig(cfg.Transport)
	if err != nil {
		return nil, err
	}
	if transport.TimeoutMS < 8000 {
		transport.TimeoutMS = 8000
	}
	// 惰性连接：离线设备也要能起插件并自报能力表（否则 UI 看不到它）。
	return &SDG2122X{cfg: transport, model: "SDG2122X"}, nil
}

// waveTypes 是 SDG 支持的基础波形（BSWV WVTP 的取值）。
var sdgWaveTypes = []string{"SINE", "SQUARE", "RAMP", "PULSE", "NOISE", "ARB", "DC"}

func (s *SDG2122X) Manifest() plugin.Manifest {
	fields := []plugin.FieldSpec{
		{Key: "idn", Label: "设备标识", Type: "string", ReadOnly: true, Hidden: true},
		{Key: "error", Label: "错误队列", Type: "string", ReadOnly: true, Importance: 80},
		{Key: "connection", Label: "连接", Type: "string", ReadOnly: true, Hidden: true},
		{Key: "counter_freq", Label: "频率计", Type: "number", Unit: "Hz", ReadOnly: true, Importance: 55, Group: "counter"},
	}
	ops := []plugin.Operation{
		{
			ID: "counter", Label: "读取频率计", Risk: "read_only",
			Description:   "查询内置频率计（FCNT?）；无输入时 FRQ=0 属正常",
			Resources:     []string{"instrument"},
			Readback:      []string{"counter_freq"},
			SettingsGroup: "counter",
		},
		{
			ID: "clear_errors", Label: "清错误队列", Risk: "config",
			Description: "清空并回读错误队列", Resources: []string{"instrument"},
			Readback: []string{"error"}, SettingsGroup: "diagnostics",
		},
	}
	settings := []plugin.SettingsGroup{
		{ID: "counter", Label: "频率计", Order: 80, Fields: []string{"counter_freq"}, Operations: []string{"counter"}},
		{ID: "diagnostics", Label: "诊断", Order: 90, Fields: []string{"idn", "error"}, Operations: []string{"clear_errors"}, Advanced: true},
	}
	cardSmall := plugin.Card{Supported: true}
	cardMedium := plugin.Card{Supported: true}
	cardLarge := plugin.Card{Supported: true}
	var smallWidgets, medWidgets, largeWidgets []plugin.Widget

	for _, ch := range sdgChannels {
		p := "ch" + ch
		f := func(key string) string { return p + "_" + key }

		fields = append(fields,
			plugin.FieldSpec{Key: f("output"), Label: "输出 CH" + ch, Type: "boolean", Importance: 100, Group: p},
			plugin.FieldSpec{Key: f("wave_type"), Label: "波形 CH" + ch, Type: "enum", Options: sdgWaveTypes, Importance: 95, Group: p},
			plugin.FieldSpec{Key: f("frequency"), Label: "频率 CH" + ch, Type: "number", Unit: "Hz", Importance: 90, Min: f64(1e-6), Max: f64(200e6), Step: f64(0.001), Group: p, Decimals: 6},
			plugin.FieldSpec{Key: f("amplitude"), Label: "幅度 CH" + ch, Type: "number", Unit: "Vpp", Importance: 90, Min: f64(0), Max: f64(20), Step: f64(0.001), Group: p, Decimals: 4},
			plugin.FieldSpec{Key: f("offset"), Label: "偏置 CH" + ch, Type: "number", Unit: "V", Importance: 75, Min: f64(-10), Max: f64(10), Step: f64(0.001), Group: p, Decimals: 4},
			plugin.FieldSpec{Key: f("phase"), Label: "相位 CH" + ch, Type: "number", Unit: "°", Importance: 50, Min: f64(-360), Max: f64(360), Step: f64(0.01), Group: p, Decimals: 2},
			plugin.FieldSpec{Key: f("load"), Label: "负载 CH" + ch, Type: "enum", Options: []string{"HZ", "50"}, Importance: 70, Group: p},
			plugin.FieldSpec{Key: f("duty"), Label: "占空比 CH" + ch, Type: "number", Unit: "%", Importance: 40, Min: f64(0), Max: f64(100), Step: f64(0.1), Group: p, Decimals: 2},
			plugin.FieldSpec{Key: f("polarity"), Label: "极性 CH" + ch, Type: "enum", Options: []string{"NORMAL", "INVERT"}, Importance: 35, Group: p},
		)

		ops = append(ops,
			plugin.Operation{
				ID: "set_output_ch" + ch, Label: "输出开关 CH" + ch, Risk: "output", Confirm: true,
				Description: "打开/关闭 CH" + ch + " 输出。expect_load 声明当前负载（HZ 高阻 / 50Ω），不符立即拒绝——SDG 的幅度设定值与负载强相关",
				Resources:   []string{"channel:ch" + ch},
				Parameters: map[string]plugin.ParamSpec{
					"on":          {Type: "boolean", Required: true, Label: "输出"},
					"expect_load": {Type: "enum", Required: true, Label: "当前负载", Options: []string{"HZ", "50"}, Help: "仅校验不设置"},
				},
				Readback:      []string{f("output"), f("load"), f("amplitude")},
				SideEffects:   []string{"energizes output", "changes signal at load"},
				SettingsGroup: p,
			},
			plugin.Operation{
				ID: "set_wave_ch" + ch, Label: "设置波形 CH" + ch, Risk: "config",
				Description: "设置波形类型/频率/幅度/偏置/相位/占空比（BSWV 键值对）。耦合参数在同一条消息里发，避免中间态",
				Resources:   []string{"channel:ch" + ch},
				Parameters: map[string]plugin.ParamSpec{
					"wave_type": {Type: "enum", Required: false, Label: "波形", Options: sdgWaveTypes},
					"frequency": {Type: "number", Required: false, Label: "频率", Unit: "Hz", Min: f64(1e-6), Max: f64(200e6)},
					"amplitude": {Type: "number", Required: false, Label: "幅度", Unit: "Vpp", Min: f64(0), Max: f64(20)},
					"offset":    {Type: "number", Required: false, Label: "偏置", Unit: "V", Min: f64(-10), Max: f64(10)},
					"phase":     {Type: "number", Required: false, Label: "相位", Unit: "°", Min: f64(-360), Max: f64(360)},
					"duty":      {Type: "number", Required: false, Label: "占空比", Unit: "%", Min: f64(0), Max: f64(100)},
				},
				Readback:      []string{f("wave_type"), f("frequency"), f("amplitude"), f("offset"), f("phase"), f("duty")},
				SideEffects:   []string{"changes live output if enabled"},
				SettingsGroup: p,
			},
			plugin.Operation{
				ID: "set_load_ch" + ch, Label: "设置负载 CH" + ch, Risk: "config",
				Description: "设置输出负载（HZ 高阻 / 50Ω）。改负载会改变实际输出幅度",
				Resources:   []string{"channel:ch" + ch},
				Parameters: map[string]plugin.ParamSpec{
					"load": {Type: "enum", Required: true, Label: "负载", Options: []string{"HZ", "50"}},
				},
				Readback:      []string{f("load")},
				SideEffects:   []string{"changes effective amplitude"},
				SettingsGroup: p,
			},
			plugin.Operation{
				ID: "set_polarity_ch" + ch, Label: "设置极性 CH" + ch, Risk: "config",
				Description: "设置输出极性（NORMAL / INVERT）",
				Resources:   []string{"channel:ch" + ch},
				Parameters: map[string]plugin.ParamSpec{
					"polarity": {Type: "enum", Required: true, Label: "极性", Options: []string{"NORMAL", "INVERT"}},
				},
				Readback:      []string{f("polarity")},
				SettingsGroup: p,
			},
		)

		// 小卡：每通道一个主值（频率）+ 幅度状态 + 开关。不放大空框。
		smallWidgets = append(smallWidgets,
			plugin.Widget{Type: "readback", ID: "freq" + ch, Field: f("frequency"), Title: "CH" + ch, Primary: ch == "1"},
			plugin.Widget{Type: "readback", ID: "amp" + ch, Field: f("amplitude"), Title: "幅度", Compact: true},
			plugin.Widget{Type: "switch", ID: "out" + ch, Field: f("output"), Operation: "set_output_ch" + ch, Title: "CH" + ch},
		)
		// 中卡：三项可调按自然高度排列，开关在底。
		medWidgets = append(medWidgets,
			plugin.Widget{Type: "setpoint", ID: "freq" + ch, Field: f("frequency"), Operation: "set_wave_ch" + ch, Title: "CH" + ch + " 频率", Primary: ch == "1"},
			plugin.Widget{Type: "setpoint", ID: "wave" + ch, Field: f("wave_type"), Operation: "set_wave_ch" + ch, Title: "波形"},
			plugin.Widget{Type: "setpoint", ID: "amp" + ch, Field: f("amplitude"), Operation: "set_wave_ch" + ch, Title: "幅度"},
			plugin.Widget{Type: "switch", ID: "out" + ch, Field: f("output"), Operation: "set_output_ch" + ch, Title: "CH" + ch + " 输出"},
		)
		// 大卡：每通道给出完整可调面板。**不画频率趋势图**——频率是静态设定值，
		// 画"随时间变化的频率"没有信息量，还会把最重要的频率本身挤成一张空图
		// （上一版就是这样：大卡上只剩幅度 2Vpp，频率只在空图表里）。
		largeWidgets = append(largeWidgets,
			plugin.Widget{Type: "setpoint", ID: "freq" + ch, Field: f("frequency"), Operation: "set_wave_ch" + ch, Title: "CH" + ch + " 频率", Primary: ch == "1"},
			plugin.Widget{Type: "setpoint", ID: "amp" + ch, Field: f("amplitude"), Operation: "set_wave_ch" + ch, Title: "幅度"},
			plugin.Widget{Type: "setpoint", ID: "ofst" + ch, Field: f("offset"), Operation: "set_wave_ch" + ch, Title: "偏置"},
			plugin.Widget{Type: "setpoint", ID: "wave" + ch, Field: f("wave_type"), Operation: "set_wave_ch" + ch, Title: "波形"},
			plugin.Widget{Type: "switch", ID: "out" + ch, Field: f("output"), Operation: "set_output_ch" + ch, Title: "CH" + ch + " 输出"},
		)

		settings = append(settings,
			plugin.SettingsGroup{ID: p, Label: "通道 " + ch, Order: 10 + len(settings), Fields: []string{
				f("output"), f("wave_type"), f("frequency"), f("amplitude"), f("offset"),
				f("phase"), f("load"), f("duty"), f("polarity"),
			}, Operations: []string{"set_output_ch" + ch, "set_wave_ch" + ch, "set_load_ch" + ch, "set_polarity_ch" + ch}},
		)
	}

	cardSmall.Layout = "strip"
	cardSmall.Fields = []string{"ch1_output", "ch1_frequency", "ch1_amplitude", "ch2_output", "ch2_frequency", "ch2_amplitude"}
	cardSmall.Widgets = smallWidgets
	cardSmall.Operations = []string{"set_output_ch1", "set_output_ch2"}
	cardMedium.Layout = "channels"
	cardMedium.Fields = []string{
		"ch1_output", "ch1_wave_type", "ch1_frequency", "ch1_amplitude",
		"ch2_output", "ch2_wave_type", "ch2_frequency", "ch2_amplitude",
	}
	cardMedium.Widgets = medWidgets
	cardMedium.Operations = []string{"set_output_ch1", "set_wave_ch1", "set_output_ch2", "set_wave_ch2"}
	cardLarge.Layout = "channels"
	cardLarge.Fields = append(append([]string{}, cardMedium.Fields...),
		"ch1_offset", "ch1_phase", "ch1_load", "ch2_offset", "ch2_phase", "ch2_load", "counter_freq", "error")
	cardLarge.Widgets = largeWidgets
	cardLarge.Operations = []string{
		"set_output_ch1", "set_wave_ch1", "set_load_ch1", "set_polarity_ch1",
		"set_output_ch2", "set_wave_ch2", "set_load_ch2", "set_polarity_ch2",
	}

	return plugin.Manifest{
		ID: "sdg2122x", Name: "Siglent SDG2122X", Version: "0.3.0", APIVersion: "1",
		Transports: []string{"visa", "raw_tcp"},
		Fields:     fields,
		Couplings: []plugin.Coupling{
			{ID: "ch1", Type: "exclusive", Resources: []string{"channel:ch1"}, Description: "CH1 波形/幅度/负载共用通道资源"},
			{ID: "ch2", Type: "exclusive", Resources: []string{"channel:ch2"}, Description: "CH2 波形/幅度/负载共用通道资源"},
		},
		Operations: ops,
		Cards:      map[string]plugin.Card{"small": cardSmall, "medium": cardMedium, "large": cardLarge},
		Settings:   settings,
		Poll: plugin.PollSpec{
			Allowed: true, RecommendedMS: 2000, MinMS: 800,
			Fields:          []string{"ch1_output", "ch1_frequency", "ch1_amplitude", "ch2_output", "ch2_frequency", "ch2_amplitude", "error"},
			ReleasePerQuery: true,
		},
		Knowledge: []plugin.KnowledgeRef{
			{ID: "sdg-commands", Title: "SDG SCPI 命令与实测基准", Path: "sdg_control/commands.py"},
			{ID: "sdg-library", Title: "SDG 控制库（参数写法/负载校验）", Path: "sdg_control/sdg.py"},
		},
	}
}

// ensureConn 惰性连接并校验身份。
func (s *SDG2122X) ensureConn(ctx context.Context) (device.Conn, error) {
	if s.conn != nil {
		return s.conn, nil
	}
	conn, err := device.Open(s.cfg)
	if err != nil {
		return nil, err
	}
	idnCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	idn, err := conn.Query(idnCtx, "*IDN?")
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("identity check failed: %w", err)
	}
	if !strings.Contains(idn, "SDG") {
		_ = conn.Close()
		return nil, fmt.Errorf("identity mismatch: %q is not a Siglent SDG generator", idn)
	}
	s.conn = conn
	return conn, nil
}

func (s *SDG2122X) ReadState(ctx context.Context) (map[string]model.FieldState, error) {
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
	fields := make(map[string]model.FieldState, 24)
	put := func(key string, value any) {
		fields[key] = model.FieldState{
			Value: value, Quality: model.QualityConfirmed, Source: "device",
			ObservedAt: now, FieldRevision: 1, ConnectionGeneration: "sdg2122x",
		}
	}

	idn, err := sess.Query(ctx, "*IDN?")
	if err != nil {
		return nil, err
	}
	put("idn", idn)

	for _, ch := range sdgChannels {
		p := "ch" + ch
		// 输出状态：`C1:OUTP ON,LOAD,HZ,PLRT,NORM,...`
		outp, err := sess.Query(ctx, "C"+ch+":OUTP?")
		if err != nil {
			return nil, fmt.Errorf("read C%s output: %w", ch, err)
		}
		on, kv := parseOutputState(outp)
		put(p+"_output", on)
		if load, ok := kv["LOAD"]; ok {
			put(p+"_load", strings.ToUpper(strings.TrimSpace(load)))
		}
		if plrt, ok := kv["PLRT"]; ok {
			put(p+"_polarity", normalizePolarity(plrt))
		}
		// 基础波形：一条 BSWV? 拿全部参数（Siglent 不支持子参数查询）
		bswv, err := sess.Query(ctx, "C"+ch+":BSWV?")
		if err != nil {
			return nil, fmt.Errorf("read C%s waveform: %w", ch, err)
		}
		w := parseKV(bswv)
		if v, ok := w["WVTP"]; ok {
			put(p+"_wave_type", strings.ToUpper(strings.TrimSpace(v)))
		}
		put(p+"_frequency", kvNumber(w, "FRQ"))
		put(p+"_amplitude", kvNumber(w, "AMP"))
		put(p+"_offset", kvNumber(w, "OFST"))
		put(p+"_phase", kvNumber(w, "PHSE"))
		if duty := kvNumber(w, "DUTY"); duty > 0 {
			put(p+"_duty", duty)
		} else if width := kvNumber(w, "WIDTH"); width > 0 {
			put(p+"_duty", width)
		}
	}

	// 频率计：无输入时 FRQ=0HZ（正常，不是故障）
	if raw, err := sess.Query(ctx, "FCNT?"); err == nil {
		put("counter_freq", kvNumber(parseKV(raw), "FRQ"))
	}
	if raw, err := sess.Query(ctx, ":SYST:ERR?"); err == nil {
		put("error", normalizeError(raw))
	}
	put("connection", "ok")
	return fields, nil
}

func (s *SDG2122X) Execute(ctx context.Context, op string, args map[string]any) (map[string]any, error) {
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

	ch, action, ok := splitChannelOp(op)
	if !ok {
		switch op {
		case "counter":
			raw, err := sess.Query(ctx, "FCNT?")
			if err != nil {
				return nil, err
			}
			return map[string]any{"counter_freq": kvNumber(parseKV(raw), "FRQ"), "raw": raw}, nil
		case "clear_errors":
			if err := sess.Write(ctx, "*CLS"); err != nil {
				return nil, err
			}
			raw, err := sess.Query(ctx, ":SYST:ERR?")
			if err != nil {
				return nil, err
			}
			return map[string]any{"error": normalizeError(raw)}, nil
		default:
			return nil, fmt.Errorf("unknown operation %q", op)
		}
	}

	switch action {
	case "set_output":
		on, ok := args["on"].(bool)
		if !ok {
			return nil, fmt.Errorf("on must be a boolean")
		}
		// 负载校验：SDG 的 AMP 设定值与负载强相关（HZ 下即 Vpp，50Ω 下实际减半）。
		// 声明值与实际不符时拒绝——这是仓库既有纪律，不能省。
		expect, err := enumArg(args, "expect_load", []string{"HZ", "50"})
		if err != nil {
			return nil, err
		}
		outp, err := sess.Query(ctx, "C"+ch+":OUTP?")
		if err != nil {
			return nil, err
		}
		_, outpKV := parseOutputState(outp)
		actual := strings.ToUpper(strings.TrimSpace(outpKV["LOAD"]))
		if actual != expect {
			return nil, fmt.Errorf("load mismatch: expect_load=%s but device LOAD=%s（HZ=高阻, 50=50Ω；请先确认实际负载）", expect, actual)
		}
		state := "OFF"
		if on {
			state = "ON"
		}
		if err := sess.Write(ctx, "C"+ch+":OUTP "+state); err != nil {
			return nil, err
		}
		return s.readback(ctx, sess, ch, []string{"output", "load", "amplitude"})

	case "set_wave":
		params := make([]string, 0, 12)
		if v, ok := args["wave_type"].(string); ok && v != "" {
			wave, err := enumArg(args, "wave_type", sdgWaveTypes)
			if err != nil {
				return nil, err
			}
			params = append(params, "WVTP", strings.ToUpper(wave))
		}
		if v, ok := floatArg(args, "frequency"); ok {
			params = append(params, "FRQ", formatSI(v)+"HZ")
		}
		if v, ok := floatArg(args, "amplitude"); ok {
			params = append(params, "AMP", formatSI(v)+"V")
		}
		if v, ok := floatArg(args, "offset"); ok {
			params = append(params, "OFST", formatSI(v)+"V")
		}
		if v, ok := floatArg(args, "phase"); ok {
			params = append(params, "PHSE", formatSI(v))
		}
		if v, ok := floatArg(args, "duty"); ok {
			params = append(params, "DUTY", formatSI(v))
		}
		if len(params) == 0 {
			return nil, fmt.Errorf("at least one waveform parameter is required")
		}
		// 耦合参数必须在**同一条消息**里发（AGENTS.md 铁律 8）：分开发会产生非预期中间态。
		if err := sess.Write(ctx, "C"+ch+":BSWV "+strings.Join(params, ",")); err != nil {
			return nil, err
		}
		return s.readback(ctx, sess, ch, []string{"wave_type", "frequency", "amplitude", "offset", "phase", "duty"})

	case "set_load":
		load, err := enumArg(args, "load", []string{"HZ", "50"})
		if err != nil {
			return nil, err
		}
		if err := sess.Write(ctx, "C"+ch+":OUTP LOAD,"+load); err != nil {
			return nil, err
		}
		return s.readback(ctx, sess, ch, []string{"load"})

	case "set_polarity":
		pol, err := enumArg(args, "polarity", []string{"NORMAL", "INVERT"})
		if err != nil {
			return nil, err
		}
		if err := sess.Write(ctx, "C"+ch+":OUTP PLRT,"+pol); err != nil {
			return nil, err
		}
		return s.readback(ctx, sess, ch, []string{"polarity"})

	default:
		return nil, fmt.Errorf("unknown operation %q", op)
	}
}

// splitChannelOp 把 `set_wave_ch1` 拆成 ("1", "set_wave", true)。
func splitChannelOp(op string) (string, string, bool) {
	idx := strings.LastIndex(op, "_ch")
	if idx <= 0 {
		return "", "", false
	}
	ch := op[idx+3:]
	if ch != "1" && ch != "2" {
		return "", "", false
	}
	return ch, op[:idx], true
}

// readback 写后同步 + 回读（写→同步→回读，缺一不可）。
func (s *SDG2122X) readback(ctx context.Context, sess device.Conn, ch string, keys []string) (map[string]any, error) {
	if _, err := sess.Query(ctx, "*OPC?"); err != nil {
		return nil, fmt.Errorf("sync after write: %w", err)
	}
	p := "ch" + ch
	out := make(map[string]any, len(keys))
	var outp map[string]string
	var bswv map[string]string
	for _, key := range keys {
		switch key {
		case "output", "load", "polarity":
			if outp == nil {
				raw, err := sess.Query(ctx, "C"+ch+":OUTP?")
				if err != nil {
					return nil, fmt.Errorf("readback output: %w", err)
				}
				on, kv := parseOutputState(raw)
				outp = kv
				if on {
					outp["_STATE"] = "ON"
				} else {
					outp["_STATE"] = "OFF"
				}
			}
			switch key {
			case "output":
				out[p+"_output"] = outp["_STATE"] == "ON"
			case "load":
				out[p+"_load"] = strings.ToUpper(strings.TrimSpace(outp["LOAD"]))
			case "polarity":
				out[p+"_polarity"] = normalizePolarity(outp["PLRT"])
			}
		default:
			if bswv == nil {
				raw, err := sess.Query(ctx, "C"+ch+":BSWV?")
				if err != nil {
					return nil, fmt.Errorf("readback waveform: %w", err)
				}
				bswv = parseKV(raw)
			}
			switch key {
			case "wave_type":
				out[p+"_wave_type"] = strings.ToUpper(strings.TrimSpace(bswv["WVTP"]))
			case "frequency":
				out[p+"_frequency"] = kvNumber(bswv, "FRQ")
			case "amplitude":
				out[p+"_amplitude"] = kvNumber(bswv, "AMP")
			case "offset":
				out[p+"_offset"] = kvNumber(bswv, "OFST")
			case "phase":
				out[p+"_phase"] = kvNumber(bswv, "PHSE")
			case "duty":
				out[p+"_duty"] = kvNumber(bswv, "DUTY")
			}
		}
	}
	return out, nil
}

func (s *SDG2122X) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.conn != nil {
		return s.conn.Close()
	}
	return nil
}

// firstToken 取 `ON,LOAD,HZ` 的第一个 token（输出状态在这里）。
func firstToken(text string) string {
	text = strings.TrimSpace(text)
	if idx := strings.IndexAny(text, " \t"); idx > 0 && strings.Contains(text[:idx], ":") {
		text = strings.TrimSpace(text[idx+1:])
	}
	if idx := strings.Index(text, ","); idx >= 0 {
		return text[:idx]
	}
	return text
}
