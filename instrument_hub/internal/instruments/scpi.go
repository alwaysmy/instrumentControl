package instruments

import (
	"encoding/base64"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// 这里放各厂商 SCPI 响应解析的公共小工具。
//
// 各厂响应形态差异极大（AGENTS.md 铁律 16）：回显头（`C1:VDIV 5.00E+00V`）、
// 单位后缀（`2.00E-03S` / `VDC`）、短格式（`CHAN1` / `NORM`）、键值对
// （`C1:BSWV WVTP,SINE,FRQ,1000HZ`）。解析必须兼容，不能只认一种。

// stripHeader 去掉查询响应的命令头：`C1:VDIV 5.00E+00V` → `5.00E+00V`。
//
// 判据：第一个空格前的 token 含 ':' 就是回显头。
//
// ⚠ 不能加"头部不含数字"这个条件：`C1:VDIV` 的通道号本身就是数字，加了会让头
// 剥不掉，numberPattern 于是抓到 `C1` 里的 `1`，把通道号当读数（实测踩过：
// 四个通道的档位/偏置全变成 1/2/3/4）。数值型响应如 `-6.2E-04 VDC` 的首 token
// 不含 ':'，不受影响。
func stripHeader(resp string) string {
	text := strings.TrimSpace(resp)
	idx := strings.IndexAny(text, " \t")
	if idx <= 0 {
		return text
	}
	if !strings.Contains(text[:idx], ":") {
		return text
	}
	return strings.TrimSpace(text[idx+1:])
}

// parseSI 解析带单位后缀的数值：`5.00E+00V` → 5, `2.00E-03S` → 0.002。
func parseSI(resp string) (float64, error) {
	text := stripHeader(resp)
	m := numberPattern.FindString(text)
	if m == "" {
		return 0, fmt.Errorf("no number in %q", resp)
	}
	v, err := strconv.ParseFloat(strings.ReplaceAll(strings.ReplaceAll(m, "D", "E"), "d", "e"), 64)
	if err != nil {
		return 0, fmt.Errorf("parse %q: %w", resp, err)
	}
	return v, nil
}

// parseKV 解析键值对响应：`C1:BSWV WVTP,SINE,FRQ,1000HZ` →
// {"WVTP":"SINE","FRQ":"1000HZ"}。值里带逗号时（如 ARB 文件名）按位置配对。
func parseKV(resp string) map[string]string {
	out := make(map[string]string)
	text := strings.TrimSpace(resp)
	if idx := strings.IndexAny(text, " \t"); idx > 0 && strings.Contains(text[:idx], ":") {
		text = strings.TrimSpace(text[idx+1:])
	}
	tokens := strings.Split(text, ",")
	for i := 0; i+1 < len(tokens); i += 2 {
		key := strings.TrimSpace(tokens[i])
		if key == "" {
			continue
		}
		out[key] = strings.TrimSpace(tokens[i+1])
	}
	return out
}

// parseOutputState 解析 SDG 的 `C1:OUTP?` 响应：
//
//	C1:OUTP OFF,LOAD,HZ,POWERON_STATE,0,PLRT,NOR
//
// 形态特殊：**首个 token 是开关状态**（ON/OFF），之后才是 <key>,<value> 对。
// 按纯键值对解析会把 OFF 当键，后续全部错位——实测踩过（load/polarity 缺失、
// output 恒 False）。
func parseOutputState(resp string) (bool, map[string]string) {
	text := strings.TrimSpace(resp)
	if idx := strings.IndexAny(text, " 	"); idx > 0 && strings.Contains(text[:idx], ":") {
		text = strings.TrimSpace(text[idx+1:])
	}
	tokens := strings.Split(text, ",")
	kv := make(map[string]string)
	if len(tokens) == 0 {
		return false, kv
	}
	state := strings.ToUpper(strings.TrimSpace(tokens[0]))
	for i := 1; i+1 < len(tokens); i += 2 {
		key := strings.TrimSpace(tokens[i])
		if key == "" {
			continue
		}
		kv[key] = strings.TrimSpace(tokens[i+1])
	}
	return state == "ON", kv
}

// normalizePolarity 把 SDG 的短格式极性归一：NOR→NORMAL、INV→INVERT。
func normalizePolarity(raw string) string {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "NOR", "NORMAL":
		return "NORMAL"
	case "INV", "INVERT", "INVERTED":
		return "INVERT"
	}
	return strings.ToUpper(strings.TrimSpace(raw))
}

// kvNumber 从键值对里取数值（`1.00E+03HZ` → 1000）；缺失或不可解析返回 0。
func kvNumber(kv map[string]string, key string) float64 {
	raw, ok := kv[key]
	if !ok {
		return 0
	}
	v, err := parseSI(raw)
	if err != nil {
		return 0
	}
	return v
}

// kvBool 把 SDG/SDS 的开关响应归一成布尔：ON/1/ON,LOAD,... 都算真。
func kvBool(raw string) bool {
	text := strings.ToUpper(strings.TrimSpace(raw))
	if idx := strings.IndexAny(text, " ,"); idx > 0 {
		text = text[:idx]
	}
	return text == "ON" || text == "1" || text == "TRUE"
}

// shortState 把状态响应归一成短格式：`CHAN1`→`CHAN1`、`NORMal`→`NORMAL`。
func shortState(resp string) string {
	return strings.ToUpper(strings.TrimSpace(stripHeader(resp)))
}

// formatSI 数值 → SCPI 参数（大写 E 指数，避免小写 e 与厂商解析差异）。
func formatSI(v float64) string {
	if v == 0 {
		return "0"
	}
	if math.Abs(v) >= 1e-4 && math.Abs(v) < 1e6 {
		return strconv.FormatFloat(v, 'f', -1, 64)
	}
	text := strconv.FormatFloat(v, 'E', -1, 64)
	return text
}

// encodeBase64 是截图等二进制返回的编码入口（避免各插件重复 import）。
func encodeBase64(data []byte) string {
	return base64.StdEncoding.EncodeToString(data)
}
