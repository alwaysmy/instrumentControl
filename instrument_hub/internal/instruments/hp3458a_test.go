package instruments

import (
	"encoding/json"
	"testing"
)

// 这些测试锁住 3458A 的**响应解析**与**能力声明**——两者都不需要真机。
//
// 3458A 是非 SCPI 设备，解析规则与其它仪器完全不同（FUNC? 回 "1, .1"、
// 状态查询回数字码），所以单独用真机实测过的响应样本做回归。

func TestParse3458Func(t *testing.T) {
	cases := []struct {
		raw string
		fn  string
		rng float64
	}{
		{"1, .1", "DCV", 0.1},
		{"2, 10", "ACV", 10},
		{"3, 1", "DCI", 1},
		{"4, 100", "OHM", 100},
		{"5, 1000", "OHMF", 1000},
	}
	for _, c := range cases {
		code, rng := parse3458Func(c.raw)
		if got := h3458FuncName(code); got != c.fn {
			t.Errorf("%q -> function %s, want %s", c.raw, got, c.fn)
		}
		if rng != c.rng {
			t.Errorf("%q -> range %v, want %v", c.raw, rng, c.rng)
		}
	}
}

func TestH3458CodeName(t *testing.T) {
	trig := map[string]string{"1": "AUTO", "2": "EXT", "3": "SGL", "4": "HOLD"}
	for code, want := range trig {
		if got := h3458CodeName(code, trig); got != want {
			t.Errorf("code %s -> %s, want %s", code, got, want)
		}
	}
	// 实测响应带逗号（NRDGS? 回 "1, 1"）：只取首段
	if got := h3458CodeName("1, 1", trig); got != "AUTO" {
		t.Errorf("comma response -> %s, want AUTO", got)
	}
}

func TestParse3458CSV(t *testing.T) {
	got := parse3458CSV("+1.00000000E+00,-2.5E-03, 3.7E+01")
	if len(got) != 3 {
		t.Fatalf("got %d values, want 3: %v", len(got), got)
	}
	if got[0] != 1 || got[1] != -0.0025 || got[2] != 37 {
		t.Fatalf("bad values: %v", got)
	}
	if v := parse3458CSV(""); v != nil {
		t.Fatalf("empty should return nil, got %v", v)
	}
}

func TestParse3458Value(t *testing.T) {
	if v, err := parse3458Value("+1.23456789E-01"); err != nil || v != 0.123456789 {
		t.Fatalf("got %v err %v", v, err)
	}
	if _, err := parse3458Value(""); err == nil {
		t.Fatal("empty should error")
	}
}

func TestNormalize3458Error(t *testing.T) {
	if got := normalize3458Error("0"); got != "" {
		t.Errorf("0 should normalize to empty, got %q", got)
	}
	if got := normalize3458Error(""); got != "" {
		t.Errorf("empty should stay empty, got %q", got)
	}
	if got := normalize3458Error("2,TRIGGER TOO FAST"); got == "" {
		t.Error("real error must not be swallowed")
	}
}

// TestHP3458ManifestIsValid 断言能力表自洽（readback/卡片/设置组引用都存在），
// 并锁住几条安全声明：轮询默认关、reset 只允许人类、恢复声明总线影响。
func TestHP3458ManifestIsValid(t *testing.T) {
	d := &HP3458A{}
	m := d.Manifest()
	if err := m.Validate(); err != nil {
		t.Fatalf("manifest invalid: %v", err)
	}
	if m.Poll.Allowed {
		t.Error("3458A polling must be off by default (queries disturb the GPIB bus)")
	}
	reset, ok := m.Operation("reset")
	if !ok {
		t.Fatal("reset operation missing")
	}
	if !reset.HumanOnly {
		t.Error("reset must be human_only")
	}
	if !reset.Confirm {
		t.Error("reset must require confirm")
	}
	recover, ok := m.Operation("recover")
	if !ok {
		t.Fatal("recover operation missing")
	}
	if len(recover.SideEffects) == 0 {
		t.Error("recover must declare bus-wide side effects")
	}
	// 卡片的 operations 引用必须真实存在
	for size, card := range m.Cards {
		for _, op := range card.Operations {
			if _, ok := m.Operation(op); !ok {
				t.Errorf("card %s references unknown operation %s", size, op)
			}
		}
	}
	// 能力表能序列化（宿主就是这么拿到的）
	if _, err := json.Marshal(m); err != nil {
		t.Fatalf("manifest not serializable: %v", err)
	}
}
