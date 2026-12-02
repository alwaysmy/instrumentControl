package instruments

import "testing"

// 这些是跨插件共用的 SCPI 响应解析回归。它们锁住的是**真实设备响应形态**，
// 每一条都对应一次实测踩坑（注释里写明），改动前先看注释。

// TestStripHeader 锁住"C1 的通道号被当成读数"这个真 bug：
// 曾用"头部不含数字才剥"的判据，结果 `C1:VDIV 5.00E-01V` 的头剥不掉，
// numberPattern 抓到 `1`，四个通道的档位全变成 1/2/3/4。
func TestStripHeader(t *testing.T) {
	cases := []struct{ in, want string }{
		{"C1:VDIV 5.00E-01V", "5.00E-01V"},
		{"C2:OFST 0.00E+00V", "0.00E+00V"},
		{"C1:TRA ON", "ON"},
		{"-6.27495102E-04  VDC", "-6.27495102E-04  VDC"}, // 数值在前：不剥
		{"2.00E-04S", "2.00E-04S"},                       // 无空格：不剥
		{"NORMal", "NORMal"},
	}
	for _, c := range cases {
		if got := stripHeader(c.in); got != c.want {
			t.Errorf("stripHeader(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// TestParseSI 覆盖 SDS 的单位后缀形态：`5.00E-01V` / `2.00E-04S`。
func TestParseSI(t *testing.T) {
	cases := []struct {
		in   string
		want float64
	}{
		{"C1:VDIV 5.00E-01V", 0.5},
		{"2.00E-04S", 2e-4},
		{"TDIV 1.00E-03S", 1e-3},
		{"TRIG:EDGE:LEV 2.50E-02", 0.025},
	}
	for _, c := range cases {
		got, err := parseSI(c.in)
		if err != nil || got != c.want {
			t.Errorf("parseSI(%q) = %v, %v; want %v", c.in, got, err, c.want)
		}
	}
	if _, err := parseSI("no numbers here"); err == nil {
		t.Error("expected error for response without number")
	}
}

// TestParseOutputState 锁住 SDG `C1:OUTP?` 的特殊形态：
// `C1:OUTP OFF,LOAD,HZ,POWERON_STATE,0,PLRT,NOR` —— 首个 token 是开关状态。
// 按纯键值对解析会把 OFF 当键，后续全部错位（load/polarity 缺失、output 恒 false）。
func TestParseOutputState(t *testing.T) {
	on, kv := parseOutputState("C1:OUTP OFF,LOAD,HZ,POWERON_STATE,0,PLRT,NOR")
	if on {
		t.Error("OFF should parse as false")
	}
	if kv["LOAD"] != "HZ" {
		t.Errorf("LOAD = %q, want HZ", kv["LOAD"])
	}
	if kv["PLRT"] != "NOR" {
		t.Errorf("PLRT = %q, want NOR", kv["PLRT"])
	}
	on, _ = parseOutputState("C2:OUTP ON,LOAD,50,PLRT,INV")
	if !on {
		t.Error("ON should parse as true")
	}
}

// TestParseKV 覆盖 SDG 的键值对波形响应。
func TestParseKV(t *testing.T) {
	kv := parseKV("C1:BSWV WVTP,SINE,FRQ,1000HZ,PERI,0.001S,AMP,2V,OFST,0V,PHSE,0")
	if kv["WVTP"] != "SINE" {
		t.Errorf("WVTP = %q", kv["WVTP"])
	}
	if kvNumber(kv, "FRQ") != 1000 {
		t.Errorf("FRQ = %v", kvNumber(kv, "FRQ"))
	}
	if kvNumber(kv, "AMP") != 2 {
		t.Errorf("AMP = %v", kvNumber(kv, "AMP"))
	}
}

// TestNormalizeCoupling 锁住 SDS 的复合耦合码：查询回 `C1:CPL D1M`（DC + 1MΩ）。
func TestNormalizeCoupling(t *testing.T) {
	cases := map[string]string{
		"C1:CPL D1M": "DC",
		"C1:CPL A1M": "AC",
		"C1:CPL G1M": "GND",
		"DC":         "DC",
		"AC":         "AC",
	}
	for in, want := range cases {
		if got := normalizeCoupling(in); got != want {
			t.Errorf("normalizeCoupling(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestNormalizeSDSEnums 覆盖 SDS 的短格式回读。
func TestNormalizeSDSEnums(t *testing.T) {
	if got := normalizeTriggerMode("NORMal"); got != "NORMAL" {
		t.Errorf("trigger mode: %q", got)
	}
	if got := normalizeTriggerMode("AUTO"); got != "AUTO" {
		t.Errorf("trigger mode: %q", got)
	}
	if got := normalizeSlope("RISing"); got != "RISING" {
		t.Errorf("slope: %q", got)
	}
	if got := normalizeAcquireType("AVERage,16"); got != "AVERAGE" {
		t.Errorf("acquire type: %q", got)
	}
	if got := normalizeAcquireType("ERES,0.5"); got != "ERES" {
		t.Errorf("acquire type: %q", got)
	}
}

// TestNormalizePolarity：SDG 回 NOR/INV，UI 用 NORMAL/INVERT。
func TestNormalizePolarity(t *testing.T) {
	if got := normalizePolarity("NOR"); got != "NORMAL" {
		t.Errorf("NOR -> %q", got)
	}
	if got := normalizePolarity("INV"); got != "INVERT" {
		t.Errorf("INV -> %q", got)
	}
}

// TestParseReadingSentinel 锁住 34465A 的"无读数"哨兵 9.91E37：
// 把它当真实读数展示会让人以为测到了 9.9e37 V。
func TestParseReadingSentinel(t *testing.T) {
	if _, ok := parseReading("+9.90000000E+37"); ok {
		t.Error("9.9E37 must be treated as no-reading")
	}
	if _, ok := parseReading("+9.91000000E+37"); ok {
		t.Error("9.91E37 must be treated as no-reading")
	}
	if v, ok := parseReading("-6.27495102E-04  VDC"); !ok || v != -0.000627495102 {
		t.Errorf("valid reading parsed as %v, %v", v, ok)
	}
}
