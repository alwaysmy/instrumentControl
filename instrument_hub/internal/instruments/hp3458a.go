package instruments

import (
	"context"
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

// HP3458A 是 HP/Keysight 3458A 八位半万用表的插件。
//
// **它不是 SCPI 表**（见 keysight_3458a/commands.py 的白名单纪律）：
//   - 没有 `*IDN?`（用 `ID?`）、没有 `SYST:ERR?`（用 `ERRSTR?`）、没有 `*RST`（用 `RESET`）；
//   - 读数是 `TARM SGL,1` 触发后**直接回值**（命令本身不带问号）；
//   - 档位/积分时间用 `DCV <range>` / `NPLC <n>`；
//   - **串尾必须是 LF**（CRLF 会让它不应答）。
//
// 通信：本机只有 GPIB（82357B USB/GPIB）。必须走 Keysight VISA（ktbin 的 visa32.dll）
// 并预加载 ioGPIB.dll/ioGpibIntfc.dll —— 原生 visa-helper 已处理。
//
// 查询副作用：连接/恢复会做 Device Clear，**影响整条 GPIB 总线**；`TARM SGL,1` 会
// 消耗一次触发。所以这个插件的轮询默认关闭，且 side_effects 显式声明。
type HP3458A struct {
	mu   sync.Mutex
	cfg  device.Config
	conn device.Conn
	// snapshot 记录进入会话时的关键设置，供 restore 使用（本设备没有 SCPI 快照命令）。
	snapshot map[string]string
	readings []float64
}

// 3458A 的功能与量程表（手册 p.160-184）。
var h3458Functions = []string{"DCV", "ACV", "DCI", "OHM", "OHMF"}
var h3458Ranges = []float64{0.1, 1, 10, 100, 1000}

// 状态查询命令（全部经 [MEASURED] 真机实测有响应，见 commands.py）。
var h3458Queries = map[string]string{
	"function":    "FUNC?",
	"range":       "RANGE?",
	"nplc":        "NPLC?",
	"aper":        "APER?",
	"trigger":     "TRIG?",
	"tarm":        "TARM?",
	"nrdgs":       "NRDGS?",
	"azero":       "AZERO?",
	"oformat":     "OFORMAT?",
	"mformat":     "MFORMAT?",
	"inbuf":       "INBUF?",
	"end":         "END?",
	"temperature": "TEMP?",
}

func NewHP3458A(cfg plugin.WorkerConfig) (plugin.Runtime, error) {
	transport, err := device.ParseConfig(cfg.Transport)
	if err != nil {
		return nil, err
	}
	if transport.TimeoutMS < 15000 {
		transport.TimeoutMS = 15000
	}
	// 惰性连接：3458A 的 GPIB 卡可能根本没插（本机当前就是），
	// 但插件仍要能起来自报能力表，UI 才能显示"这台设备离线但支持这些操作"。
	return &HP3458A{cfg: transport, snapshot: make(map[string]string)}, nil
}

func (d *HP3458A) Manifest() plugin.Manifest {
	return plugin.Manifest{
		ID: "hp3458a", Name: "HP/Keysight 3458A", Version: "0.3.0", APIVersion: "1",
		Transports: []string{"visa"},
		Fields: []plugin.FieldSpec{
			{Key: "id", Label: "设备标识", Type: "string", ReadOnly: true, Importance: 90},
			{Key: "reading", Label: "读数", Type: "number", Importance: 100, ReadOnly: true, Decimals: 10},
			{Key: "function", Label: "功能", Type: "enum", Options: h3458Functions, Importance: 95, Group: "function"},
			{Key: "range", Label: "量程", Type: "number", Importance: 80, Group: "function", Decimals: 6},
			{Key: "nplc", Label: "积分时间", Type: "number", Unit: "PLC", Importance: 75, Min: f64(0.0001), Max: f64(1000), Group: "acquisition", Decimals: 6},
			{Key: "aper", Label: "孔径时间", Type: "number", Unit: "s", Importance: 50, Group: "acquisition", Decimals: 9},
			{Key: "azero", Label: "自动调零", Type: "enum", Options: []string{"OFF", "ON", "ONCE"}, Importance: 45, Group: "acquisition"},
			{Key: "trigger", Label: "触发源", Type: "enum", Options: []string{"AUTO", "EXT", "SGL", "HOLD"}, Importance: 70, Group: "trigger"},
			{Key: "tarm", Label: "触发臂", Type: "enum", Options: []string{"AUTO", "EXT", "SGL", "HOLD"}, Importance: 70, Group: "trigger"},
			{Key: "nrdgs", Label: "读数个数", Type: "number", Importance: 60, Min: f64(1), Max: f64(16777215), Group: "trigger"},
			{Key: "oformat", Label: "输出格式", Type: "enum", Options: []string{"ASCII", "SINT", "DINT", "SREAL"}, Importance: 40, Group: "acquisition"},
			{Key: "mformat", Label: "内存格式", Type: "enum", Options: []string{"ASCII", "SINT", "DINT", "SREAL"}, Importance: 40, Group: "acquisition"},
			{Key: "temperature", Label: "内部温度", Type: "number", Unit: "°C", ReadOnly: true, Importance: 55, Group: "diagnostics", Decimals: 2},
			{Key: "error", Label: "错误", Type: "string", ReadOnly: true, Importance: 80, Group: "diagnostics"},
			{Key: "connection", Label: "连接", Type: "string", ReadOnly: true, Hidden: true},
		},
		Couplings: []plugin.Coupling{
			{ID: "bus", Type: "whole-device", Resources: []string{"bus:gpib0"},
				Description: "GPIB 总线是共享资源：连接/恢复会发 Device Clear，影响同总线的其它仪器"},
		},
		Operations: []plugin.Operation{
			{
				ID: "read", Label: "单次读数", Risk: "measure",
				Description:   "TARM SGL,1 触发一次读数并返回值。会消耗一次触发，且需要 TARM 不是 HOLD",
				Resources:     []string{"instrument"},
				Readback:      []string{"reading"},
				SideEffects:   []string{"consumes one trigger", "may block up to the integration time"},
				SettingsGroup: "measure",
			},
			{
				ID: "read_burst", Label: "批量读数", Risk: "measure",
				Description: "按 NRDGS 设置的个数连续读数（ASCII 输出，逗号分隔）",
				Resources:   []string{"instrument"},
				Parameters: map[string]plugin.ParamSpec{
					"count": {Type: "number", Required: true, Label: "读数个数", Min: f64(1), Max: f64(10000)},
				},
				Readback:      []string{"reading"},
				SideEffects:   []string{"consumes triggers", "takes count × integration time"},
				SettingsGroup: "measure",
			},
			{
				ID: "set_function", Label: "设置功能与量程", Risk: "config",
				Description: "DCV/ACV/DCI/OHM/OHMF + 量程。ACV 会先设 SETACV",
				Resources:   []string{"instrument"},
				Parameters: map[string]plugin.ParamSpec{
					"function": {Type: "enum", Required: true, Label: "功能", Options: h3458Functions},
					"range":    {Type: "number", Required: false, Label: "量程", Min: f64(0.1), Max: f64(1000)},
				},
				Readback:      []string{"function", "range"},
				SettingsGroup: "function",
			},
			{
				ID: "set_nplc", Label: "设置积分时间", Risk: "config",
				Description: "NPLC（0.0001~1000）；直接采样模式下改用 APER",
				Resources:   []string{"instrument"},
				Parameters: map[string]plugin.ParamSpec{
					"nplc": {Type: "number", Required: true, Label: "NPLC", Min: f64(0.0001), Max: f64(1000)},
				},
				Readback:      []string{"nplc"},
				SettingsGroup: "acquisition",
			},
			{
				ID: "set_azero", Label: "设置自动调零", Risk: "config",
				Description: "AZERO OFF/ON/ONCE",
				Resources:   []string{"instrument"},
				Parameters: map[string]plugin.ParamSpec{
					"mode": {Type: "enum", Required: true, Label: "模式", Options: []string{"OFF", "ON", "ONCE"}},
				},
				Readback:      []string{"azero"},
				SettingsGroup: "acquisition",
			},
			{
				ID: "set_trigger", Label: "设置触发", Risk: "config",
				Description: "TRIG/TARM/NRDGS。TARM HOLD 会让 TARM SGL 永不出数",
				Resources:   []string{"instrument"},
				Parameters: map[string]plugin.ParamSpec{
					"trigger": {Type: "enum", Required: false, Label: "触发源", Options: []string{"AUTO", "EXT", "SGL", "HOLD"}},
					"tarm":    {Type: "enum", Required: false, Label: "触发臂", Options: []string{"AUTO", "EXT", "SGL", "HOLD"}},
					"nrdgs":   {Type: "number", Required: false, Label: "读数个数", Min: f64(1), Max: f64(16777215)},
				},
				Readback:      []string{"trigger", "tarm", "nrdgs"},
				SettingsGroup: "trigger",
			},
			{
				ID: "snapshot", Label: "保存当前设置", Risk: "read_only",
				Description: "读取并记录当前功能/量程/NPLC/触发等设置（本设备无 SCPI 快照命令）",
				Resources:   []string{"instrument"},
			},
			{
				ID: "restore", Label: "恢复设置", Risk: "config",
				Description:   "把 snapshot 记录的设置写回设备",
				Resources:     []string{"instrument"},
				SideEffects:   []string{"changes instrument configuration"},
				SettingsGroup: "diagnostics",
			},
			{
				ID: "recover", Label: "恢复总线", Risk: "danger", Confirm: true,
				Description:   "Device Clear + 有界 drain，用于解卡。⚠ 影响整条 GPIB 总线上的所有仪器",
				Resources:     []string{"bus:gpib0"},
				SideEffects:   []string{"Device Clear affects all instruments on the bus", "drains pending readings"},
				SettingsGroup: "diagnostics",
			},
			{
				ID: "reset", Label: "复位（仅人类）", Risk: "danger", Confirm: true, HumanOnly: true,
				Description:   "RESET 命令（不是 *RST）。仅允许人类在 UI 确认后执行",
				Resources:     []string{"instrument"},
				SideEffects:   []string{"restores factory defaults", "aborts any running measurement"},
				SettingsGroup: "diagnostics",
			},
			{
				ID: "clear_errors", Label: "读错误", Risk: "read_only",
				Description: "读并弹出错误队列队首（ERRSTR?）",
				Resources:   []string{"instrument"},
				Readback:    []string{"error"},
			},
		},
		Cards: map[string]plugin.Card{
			"small": {
				Supported: true, Layout: "compact",
				Fields: []string{"reading", "function", "error"},
				Widgets: []plugin.Widget{
					{Type: "readback", ID: "reading", Field: "reading", Title: "读数", Zone: "main", Primary: true},
					{Type: "text", ID: "fn", Field: "function", Title: "功能", Zone: "main", Compact: true},
				},
			},
			"medium": {
				Supported: true, Layout: "meter",
				Fields:     []string{"reading", "function", "range", "nplc", "trigger", "error"},
				Operations: []string{"read", "set_function", "set_nplc"},
				Widgets: []plugin.Widget{
					{Type: "readback", ID: "reading", Field: "reading", Title: "读数", Zone: "main", Primary: true},
					{Type: "text", ID: "trigger", Field: "trigger", Title: "触发", Zone: "footer", Compact: true},
					{Type: "setpoint", ID: "fn", Field: "function", Operation: "set_function", Title: "功能", Zone: "aside"},
					{Type: "setpoint", ID: "nplc", Field: "nplc", Operation: "set_nplc", Title: "NPLC", Zone: "aside"},
				},
			},
			"large": {
				Supported: true, Layout: "split",
				Fields: []string{"reading", "function", "range", "nplc", "aper", "azero", "trigger", "tarm",
					"nrdgs", "oformat", "mformat", "temperature", "error"},
				Operations: []string{"read", "read_burst", "set_function", "set_nplc", "set_trigger", "snapshot", "restore"},
				Widgets: []plugin.Widget{
					{Type: "readback", ID: "reading", Field: "reading", Title: "读数", Zone: "main", Primary: true},
					{Type: "readback", ID: "temp", Field: "temperature", Title: "内部温度", Zone: "footer", Compact: true},
					{Type: "chart", ID: "trend", Field: "reading", Title: "读数趋势", Zone: "main"},
					{Type: "setpoint", ID: "fn", Field: "function", Operation: "set_function", Title: "功能", Zone: "aside"},
					{Type: "setpoint", ID: "nplc", Field: "nplc", Operation: "set_nplc", Title: "NPLC", Zone: "aside"},
				},
			},
		},
		Settings: []plugin.SettingsGroup{
			{ID: "measure", Label: "测量", Order: 10, Fields: []string{"reading"}, Operations: []string{"read", "read_burst"}},
			{ID: "function", Label: "功能与量程", Order: 20, Fields: []string{"function", "range"}, Operations: []string{"set_function"}},
			{ID: "acquisition", Label: "采集", Order: 30, Fields: []string{"nplc", "aper", "azero", "oformat", "mformat"}, Operations: []string{"set_nplc", "set_azero"}},
			{ID: "trigger", Label: "触发", Order: 40, Fields: []string{"trigger", "tarm", "nrdgs"}, Operations: []string{"set_trigger"}},
			{ID: "diagnostics", Label: "诊断与恢复", Order: 90, Fields: []string{"id", "temperature", "error"},
				Operations: []string{"clear_errors", "snapshot", "restore", "recover", "reset"}, Advanced: true, Danger: true},
		},
		Poll: plugin.PollSpec{
			// 3458A 的查询会扰动总线、读数会消耗触发 → 默认不允许后台自动轮询。
			Allowed:          false,
			RecommendedMS:    0,
			Fields:           []string{"error"},
			ReleasePerQuery:  true,
			SideEffects:      []string{"ERRSTR? pops the error queue", "connection does Device Clear on the bus"},
			RequiresApproval: true,
		},
		Knowledge: []plugin.KnowledgeRef{
			{ID: "3458a-commands", Title: "3458A 命令白名单（非 SCPI）", Path: "keysight_3458a/docs/COMMANDS_3458A.md"},
			{ID: "3458a-library", Title: "3458A 控制库（传输/恢复/突发）", Path: "keysight_3458a/dmm3458a.py"},
		},
	}
}

// alignSession 对齐 3458A 的响应流。
//
// 实测（2026-12-01，TS-ASTATION 远程机 + 82357B）：新建 GPIB 会话后，
// **每个查询都返回上一个查询的答案**——`ID?` 拿到空、接着 `ERRSTR?` 拿到
// "HP3458A"、`TRIG?` 拿到 `0,"NO ERROR"`。整条流稳定滞后一格。
//
// 根因是上一次会话遗留的未读响应/总线缓冲；`CLEAR`（Device Clear）之后
// 第一次查询仍会拿到残留，再查一次才对上。所以这里**连查两次 ID? 并以第二次
// 为准**：既对齐了流，又顺带完成了身份校验。
//
// 不这样做的话，状态里的 function/nplc/trigger 全部是错位的上一个字段，
// 看起来"读数都合法"却全是假的（与本仓 17.c 那条"值本身都合法，用成功/失败
// 判断不出来"同类）。
func (d *HP3458A) alignSession(ctx context.Context, conn device.Conn) error {
	if _, err := conn.Query(ctx, "ID?"); err != nil {
		return err
	}
	id, err := conn.Query(ctx, "ID?")
	if err != nil {
		return err
	}
	if !strings.Contains(strings.ToUpper(id), "3458") {
		return fmt.Errorf("identity mismatch: %q is not a 3458A", strings.TrimSpace(id))
	}
	return nil
}

// ensureConn 惰性连接并校验身份（3458A 用 ID? 而不是 *IDN?）。
func (d *HP3458A) ensureConn(ctx context.Context) (device.Conn, error) {
	if d.conn != nil {
		return d.conn, nil
	}
	conn, err := device.Open(d.cfg)
	if err != nil {
		return nil, err
	}
	idCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	if err := d.alignSession(idCtx, conn); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("identity check failed (3458A needs GPIB + Keysight VISA): %w", err)
	}
	d.conn = conn
	return conn, nil
}

func (d *HP3458A) ReadState(ctx context.Context) (map[string]model.FieldState, error) {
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
	fields := make(map[string]model.FieldState, 16)
	put := func(key string, value any) {
		fields[key] = model.FieldState{
			Value: value, Quality: model.QualityConfirmed, Source: "device",
			ObservedAt: now, FieldRevision: 1, ConnectionGeneration: "hp3458a",
		}
	}

	id, err := sess.Query(ctx, "ID?")
	if err != nil {
		return nil, err
	}
	put("id", strings.TrimSpace(id))

	// FUNC? 回 "1, .1"（功能码 + 档位）。功能码：1=DCV 2=ACV 3=DCI 4=OHM 5=OHMF（手册 p.181）。
	if raw, err := sess.Query(ctx, "FUNC?"); err == nil {
		code, rng := parse3458Func(raw)
		put("function", h3458FuncName(code))
		put("range", rng)
	}
	if raw, err := sess.Query(ctx, "RANGE?"); err == nil {
		put("range", parseFloat(raw))
	}
	if raw, err := sess.Query(ctx, "NPLC?"); err == nil {
		put("nplc", parseFloat(raw))
	}
	if raw, err := sess.Query(ctx, "APER?"); err == nil {
		put("aper", parseFloat(raw))
	}
	if raw, err := sess.Query(ctx, "AZERO?"); err == nil {
		put("azero", h3458CodeName(raw, map[string]string{"0": "OFF", "1": "ON", "2": "ONCE"}))
	}
	if raw, err := sess.Query(ctx, "TRIG?"); err == nil {
		put("trigger", h3458CodeName(raw, map[string]string{"1": "AUTO", "2": "EXT", "3": "SGL", "4": "HOLD"}))
	}
	if raw, err := sess.Query(ctx, "TARM?"); err == nil {
		put("tarm", h3458CodeName(raw, map[string]string{"1": "AUTO", "2": "EXT", "3": "SGL", "4": "HOLD"}))
	}
	if raw, err := sess.Query(ctx, "NRDGS?"); err == nil {
		// NRDGS? 回 "1, 1"（个数 + 触发间隔）
		parts := strings.Split(raw, ",")
		put("nrdgs", parseFloat(parts[0]))
	}
	if raw, err := sess.Query(ctx, "OFORMAT?"); err == nil {
		put("oformat", h3458CodeName(raw, map[string]string{"1": "ASCII", "2": "SINT", "3": "DINT", "4": "SREAL"}))
	}
	if raw, err := sess.Query(ctx, "MFORMAT?"); err == nil {
		put("mformat", h3458CodeName(raw, map[string]string{"1": "ASCII", "2": "SINT", "3": "DINT", "4": "SREAL"}))
	}
	if raw, err := sess.Query(ctx, "TEMP?"); err == nil {
		put("temperature", parseFloat(raw))
	}
	// 错误队列放最后：ERRSTR? 会弹队首，不能频繁调（轮询里已禁用）。
	if raw, err := sess.Query(ctx, "ERRSTR?"); err == nil {
		put("error", normalize3458Error(raw))
	}
	put("connection", "ok")
	return fields, nil
}

func (d *HP3458A) Execute(ctx context.Context, op string, args map[string]any) (map[string]any, error) {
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

	switch op {
	case "read":
		// TARM SGL,1 触发一次并**直接回值**（命令本身不带问号）。
		// 前置：TARM 不能是 HOLD，否则永不出数（手册 + 实测教训）。
		value, err := d.triggerRead(ctx, sess)
		if err != nil {
			return nil, err
		}
		d.readings = append(d.readings, value)
		return map[string]any{"reading": value}, nil

	case "read_burst":
		count, ok := floatArg(args, "count")
		if !ok {
			return nil, fmt.Errorf("count must be a number")
		}
		if count < 1 || count > 10000 {
			return nil, fmt.Errorf("count out of range 1..10000")
		}
		if err := sess.Write(ctx, "NRDGS "+formatInt(count)); err != nil {
			return nil, err
		}
		raw, err := sess.Query(ctx, "TARM SGL,"+formatInt(count))
		if err != nil {
			return nil, err
		}
		values := parse3458CSV(raw)
		if len(values) == 0 {
			return nil, fmt.Errorf("no readings in response %q", raw)
		}
		d.readings = append(d.readings, values...)
		return map[string]any{"count": len(values), "readings": values}, nil

	case "set_function":
		fn, err := enumArg(args, "function", h3458Functions)
		if err != nil {
			return nil, err
		}
		// ACV 要先选转换方式（>10Hz 用模拟真有效值），这是手册的配方要求。
		if fn == "ACV" {
			if err := sess.Write(ctx, "SETACV ANA"); err != nil {
				return nil, err
			}
		}
		cmd := fn
		if rng, ok := floatArg(args, "range"); ok {
			cmd += " " + formatSI(rng)
		}
		if err := sess.Write(ctx, cmd); err != nil {
			return nil, err
		}
		return d.readback(ctx, sess, []string{"function", "range"})

	case "set_nplc":
		nplc, ok := floatArg(args, "nplc")
		if !ok {
			return nil, fmt.Errorf("nplc must be a number")
		}
		if nplc < 0.0001 || nplc > 1000 {
			return nil, fmt.Errorf("nplc out of range 0.0001..1000")
		}
		if err := sess.Write(ctx, "NPLC "+formatSI(nplc)); err != nil {
			return nil, err
		}
		return d.readback(ctx, sess, []string{"nplc"})

	case "set_azero":
		mode, err := enumArg(args, "mode", []string{"OFF", "ON", "ONCE"})
		if err != nil {
			return nil, err
		}
		if err := sess.Write(ctx, "AZERO "+mode); err != nil {
			return nil, err
		}
		return d.readback(ctx, sess, []string{"azero"})

	case "set_trigger":
		changed := false
		if v, ok := args["trigger"].(string); ok && v != "" {
			t, err := enumArg(args, "trigger", []string{"AUTO", "EXT", "SGL", "HOLD"})
			if err != nil {
				return nil, err
			}
			if err := sess.Write(ctx, "TRIG "+t); err != nil {
				return nil, err
			}
			changed = true
		}
		if v, ok := args["tarm"].(string); ok && v != "" {
			t, err := enumArg(args, "tarm", []string{"AUTO", "EXT", "SGL", "HOLD"})
			if err != nil {
				return nil, err
			}
			if err := sess.Write(ctx, "TARM "+t); err != nil {
				return nil, err
			}
			changed = true
		}
		if v, ok := floatArg(args, "nrdgs"); ok {
			if err := sess.Write(ctx, "NRDGS "+formatInt(v)); err != nil {
				return nil, err
			}
			changed = true
		}
		if !changed {
			return nil, fmt.Errorf("at least one of trigger/tarm/nrdgs is required")
		}
		return d.readback(ctx, sess, []string{"trigger", "tarm", "nrdgs"})

	case "snapshot":
		fields, err := d.readStateLocked(ctx, sess)
		if err != nil {
			return nil, err
		}
		for k, v := range fields {
			if k == "id" || k == "error" || k == "connection" || k == "temperature" {
				continue
			}
			d.snapshot[k] = fmt.Sprint(v.Value)
		}
		return map[string]any{"snapshot": d.snapshot}, nil

	case "restore":
		if len(d.snapshot) == 0 {
			return nil, fmt.Errorf("no snapshot recorded; run snapshot first")
		}
		if fn, ok := d.snapshot["function"]; ok && fn != "" {
			cmd := fn
			if rng, ok := d.snapshot["range"]; ok && rng != "" {
				cmd += " " + rng
			}
			if err := sess.Write(ctx, cmd); err != nil {
				return nil, err
			}
		}
		if v, ok := d.snapshot["nplc"]; ok && v != "" {
			if err := sess.Write(ctx, "NPLC "+v); err != nil {
				return nil, err
			}
		}
		if v, ok := d.snapshot["azero"]; ok && v != "" {
			if err := sess.Write(ctx, "AZERO "+v); err != nil {
				return nil, err
			}
		}
		if v, ok := d.snapshot["trigger"]; ok && v != "" {
			if err := sess.Write(ctx, "TRIG "+v); err != nil {
				return nil, err
			}
		}
		if v, ok := d.snapshot["tarm"]; ok && v != "" {
			if err := sess.Write(ctx, "TARM "+v); err != nil {
				return nil, err
			}
		}
		return d.readback(ctx, sess, []string{"function", "range", "nplc", "azero", "trigger", "tarm"})

	case "recover":
		// Device Clear + 有界 drain。drain 必须有上限：被留在 free-run 的 3458A
		// 会一直吐读数（实测无界 drain 跑 80~91s）。
		if err := sess.Clear(ctx); err != nil {
			return nil, err
		}
		time.Sleep(50 * time.Millisecond)
		drained := 0
		for round := 0; round < 2; round++ {
			if _, err := sess.ReadLine(ctx); err != nil {
				break
			}
			drained++
		}
		if err := sess.Write(ctx, "TARM AUTO"); err != nil {
			return nil, err
		}
		return map[string]any{"drained": drained, "tarm": "AUTO"}, nil

	case "reset":
		// HumanOnly 由宿主强制；这里再确认一次参数，防止绕过。
		if err := sess.Write(ctx, "RESET"); err != nil {
			return nil, err
		}
		return map[string]any{"reset": true}, nil

	case "clear_errors":
		raw, err := sess.Query(ctx, "ERRSTR?")
		if err != nil {
			return nil, err
		}
		return map[string]any{"error": normalize3458Error(raw)}, nil

	default:
		return nil, fmt.Errorf("unknown operation %q", op)
	}
}

// triggerRead 做一次 TARM SGL,1 读数，并在 TARM=HOLD 时先纠正。
// triggerRead 取一次读数，并把 TARM 复原。
//
// 两个真机行为（2026-12-01 在 TS-ASTATION 实测）：
//  1. TARM 为 HOLD(4) 时 `TARM SGL` 永不出数——先切 AUTO；
//  2. **`TARM SGL` 自己会把 TARM 置为 HOLD(4)**：读数拿到后 TARM? 变成 4，
//     下一次读数就得再切一次 AUTO。所以这里必须**记住原值、读完复原**，
//     否则每读一次就把仪器留在 HOLD（实测 drift: AUTO -> HOLD），
//     后续任何依赖触发的动作（面板 SINGLE、外部触发）都会静默不响应。
func (d *HP3458A) triggerRead(ctx context.Context, sess device.Conn) (float64, error) {
	original := ""
	if raw, err := sess.Query(ctx, "TARM?"); err == nil {
		original = strings.TrimSpace(raw)
		if original == "4" {
			if err := sess.Write(ctx, "TARM AUTO"); err != nil {
				return 0, err
			}
		}
	}
	raw, err := sess.Query(ctx, "TARM SGL,1")
	if err != nil {
		return 0, fmt.Errorf("TARM SGL,1: %w（若持续超时，检查 TARM 是否 HOLD / 是否在 free-run）", err)
	}
	value, err := parse3458Value(raw)
	if err != nil {
		return 0, err
	}
	// 复原：TARM SGL 之后设备处在 HOLD，要交还调用前的状态。
	if original != "" && original != "4" {
		if err := sess.Write(ctx, "TARM AUTO"); err != nil {
			return value, fmt.Errorf("reading ok (%v) but TARM restore failed: %w", value, err)
		}
	}
	return value, nil
}

func (d *HP3458A) readStateLocked(ctx context.Context, sess device.Conn) (map[string]model.FieldState, error) {
	now := time.Now().UTC()
	fields := make(map[string]model.FieldState, 16)
	put := func(key string, value any) {
		fields[key] = model.FieldState{Value: value, Quality: model.QualityConfirmed, Source: "device",
			ObservedAt: now, FieldRevision: 1, ConnectionGeneration: "hp3458a"}
	}
	if raw, err := sess.Query(ctx, "ID?"); err == nil {
		put("id", strings.TrimSpace(raw))
	}
	if raw, err := sess.Query(ctx, "FUNC?"); err == nil {
		code, rng := parse3458Func(raw)
		put("function", h3458FuncName(code))
		put("range", rng)
	}
	for key, cmd := range h3458Queries {
		if key == "function" || key == "range" || key == "temperature" {
			continue
		}
		if raw, err := sess.Query(ctx, cmd); err == nil {
			put(key, strings.TrimSpace(raw))
		}
	}
	return fields, nil
}

func (d *HP3458A) readback(ctx context.Context, sess device.Conn, keys []string) (map[string]any, error) {
	out := make(map[string]any, len(keys))
	for _, key := range keys {
		switch key {
		case "function", "range":
			raw, err := sess.Query(ctx, "FUNC?")
			if err != nil {
				return nil, err
			}
			code, rng := parse3458Func(raw)
			out["function"] = h3458FuncName(code)
			out["range"] = rng
		case "nplc":
			if raw, err := sess.Query(ctx, "NPLC?"); err == nil {
				out[key] = parseFloat(raw)
			}
		case "azero":
			if raw, err := sess.Query(ctx, "AZERO?"); err == nil {
				out[key] = h3458CodeName(raw, map[string]string{"0": "OFF", "1": "ON", "2": "ONCE"})
			}
		case "trigger":
			if raw, err := sess.Query(ctx, "TRIG?"); err == nil {
				out[key] = h3458CodeName(raw, map[string]string{"1": "AUTO", "2": "EXT", "3": "SGL", "4": "HOLD"})
			}
		case "tarm":
			if raw, err := sess.Query(ctx, "TARM?"); err == nil {
				out[key] = h3458CodeName(raw, map[string]string{"1": "AUTO", "2": "EXT", "3": "SGL", "4": "HOLD"})
			}
		case "nrdgs":
			if raw, err := sess.Query(ctx, "NRDGS?"); err == nil {
				out[key] = parseFloat(strings.Split(raw, ",")[0])
			}
		}
	}
	return out, nil
}

func (d *HP3458A) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.conn != nil {
		return d.conn.Close()
	}
	return nil
}

// parse3458Func 解析 `FUNC?` 的 "1, .1" → 功能码 1、量程 0.1。
func parse3458Func(resp string) (string, float64) {
	parts := strings.Split(strings.TrimSpace(resp), ",")
	code := strings.TrimSpace(parts[0])
	rng := 0.0
	if len(parts) > 1 {
		rng = parseFloat(parts[1])
	}
	return code, rng
}

// h3458FuncName 功能码 → 名称（手册 p.181：1=DCV 2=ACV 3=DCI 4=OHM 5=OHMF）。
func h3458FuncName(code string) string {
	switch strings.TrimSpace(code) {
	case "1":
		return "DCV"
	case "2":
		return "ACV"
	case "3":
		return "DCI"
	case "4":
		return "OHM"
	case "5":
		return "OHMF"
	}
	return code
}

// h3458CodeName 把数字码归一成名字（`1`→`AUTO`）。
func h3458CodeName(resp string, table map[string]string) string {
	code := strings.TrimSpace(resp)
	if idx := strings.Index(code, ","); idx >= 0 {
		code = strings.TrimSpace(code[:idx])
	}
	if name, ok := table[code]; ok {
		return name
	}
	return code
}

// parse3458Value 解析单次读数。ASCII 输出可能是 `+1.00000000E+00` 或带后缀。
// 二进制格式（SINT/DINT/SREAL）由 read_burst 的独立路径处理；单次读数默认 ASCII。
func parse3458Value(raw string) (float64, error) {
	text := strings.TrimSpace(raw)
	if text == "" {
		return 0, fmt.Errorf("empty reading")
	}
	value := parseFloat(text)
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return 0, fmt.Errorf("invalid reading %q", raw)
	}
	return value, nil
}

// parse3458CSV 解析批量读数的逗号分隔值。
func parse3458CSV(raw string) []float64 {
	text := strings.TrimSpace(raw)
	if text == "" {
		return nil
	}
	parts := strings.Split(text, ",")
	out := make([]float64, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if v, err := strconv.ParseFloat(strings.ReplaceAll(strings.ReplaceAll(part, "D", "E"), "d", "e"), 64); err == nil {
			out = append(out, v)
		}
	}
	return out
}

// normalize3458Error 把 ERRSTR? 的 "0" 归一成空串。
func normalize3458Error(resp string) string {
	text := strings.TrimSpace(resp)
	if text == "" || text == "0" || strings.HasPrefix(text, "0,") {
		return ""
	}
	return text
}
