package hub

import (
	"fmt"
	"reflect"
	"strings"
	"unicode/utf8"

	"github.com/alwaysmy/instrumentHub/internal/plugin"
)

// 本文件是 WP2.1（事件系统性能治理）的后端落点。
//
// 根因：`sds824xhd.waveform` 每次刷新都把 1296~2400 个 float64 原样写进
// events / audit / requests 三张表，再通过 SSE 广播。波形流开一分钟就能向
// SQLite 与所有客户端倾倒上百条数十 KB 的 JSON——事件页因此卡死。
//
// 两条铁律（改之前先读）：
//  1. **高频数据流与控制事件流分离**：波形/截图这类流式只读操作既不写表也不广播，
//     它的消费者是"正在看波形的那一个画布"，不是事件表。
//  2. **写进事件的载荷必须裁剪**：即便是一条普通操作事件，结果里也可能带大数组
//     （读突发采样、整段扫描）。所有进 events/audit 的值都先过 summarizePayload。

// summarizeItemLimit 是数组被折叠成摘要的长度阈值。
//
// 16 的依据：卡片/事件里真正需要"看见"的数组（如通道列表、错误队列）都在个位数；
// 一旦超过 16 项，人的阅读价值为零，只剩体积。
const summarizeItemLimit = 16

// summarizeStringLimit 是字符串被截断的阈值（约一屏）。
const summarizeStringLimit = 512

// isStreamOperation 判定一个操作是否属于"高频/大体积数据流"。
//
// 判据按**操作 id**（不带设备前缀）：waveform 与 screenshot* 是已知的两类。
// 新增插件若引入同类操作（如 read_burst），把它的 id 加进这里即可——
// 不要改成"按返回值大小判定"：那要先把数据读回来，代价已经付了。
func isStreamOperation(op string, _ plugin.Manifest) bool {
	local := op
	if parts := strings.SplitN(op, ".", 2); len(parts) == 2 {
		local = parts[1]
	}
	local = strings.ToLower(strings.TrimSpace(local))
	return local == "waveform" || strings.HasPrefix(local, "screenshot")
}

// summarizePayload 把任意值裁剪成"可以安全进事件表/SSE"的形态。
//
//   - 长度 > 16 的数组 → 一行摘要（数值数组带 min/max，便于人一眼看出量级）；
//   - 长度 > 512 的字符串 → 截断到 256 字节 + 原长度；
//   - 字节切片 → "[N bytes]"（波形二进制绝不进事件表）；
//   - map 递归处理（保持键结构，只裁剪值）。
//
// 返回值仍然是 JSON 可编码的，调用方无需再处理。
func summarizePayload(v any) any {
	switch val := v.(type) {
	case nil:
		return nil
	case string:
		return summarizeString(val)
	case []byte:
		return fmt.Sprintf("[%d bytes]", len(val))
	case map[string]any:
		out := make(map[string]any, len(val))
		for key, item := range val {
			out[key] = summarizePayload(item)
		}
		return out
	case []any:
		return summarizeSlice(val)
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Slice, reflect.Array:
		if rv.Type().Elem().Kind() == reflect.Uint8 {
			return fmt.Sprintf("[%d bytes]", rv.Len())
		}
		items := make([]any, 0, rv.Len())
		for i := 0; i < rv.Len(); i++ {
			items = append(items, rv.Index(i).Interface())
		}
		return summarizeSlice(items)
	case reflect.Map:
		out := make(map[string]any, rv.Len())
		iter := rv.MapRange()
		for iter.Next() {
			out[fmt.Sprint(iter.Key().Interface())] = summarizePayload(iter.Value().Interface())
		}
		return out
	case reflect.Ptr, reflect.Interface:
		if rv.IsNil() {
			return nil
		}
		return summarizePayload(rv.Elem().Interface())
	}
	return v
}

func summarizeString(s string) string {
	if len(s) <= summarizeStringLimit {
		return s
	}
	cut := 256
	if cut >= len(s) {
		cut = len(s)
	}
	// 不要把一个多字节字符切成两半：否则前端拿到的是非法 UTF-8。
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + fmt.Sprintf("... (%d chars)", len(s))
}

func summarizeSlice(items []any) any {
	if len(items) <= summarizeItemLimit {
		out := make([]any, len(items))
		for i, item := range items {
			out[i] = summarizePayload(item)
		}
		return out
	}
	nums := make([]float64, 0, len(items))
	numeric := true
	for _, item := range items {
		f, ok := toFloat(item)
		if !ok {
			numeric = false
			break
		}
		nums = append(nums, f)
	}
	if numeric && len(nums) > 0 {
		lo, hi := nums[0], nums[0]
		for _, f := range nums[1:] {
			if f < lo {
				lo = f
			}
			if f > hi {
				hi = f
			}
		}
		return fmt.Sprintf("[%d points, min=%.4g, max=%.4g]", len(nums), lo, hi)
	}
	return fmt.Sprintf("[%d items]", len(items))
}

// operationSummary 生成事件页里给人看的一行摘要。
func operationSummary(label string, changes []string) string {
	if strings.TrimSpace(label) == "" {
		label = "操作"
	}
	summary := "执行 " + label
	switch len(changes) {
	case 0:
		return summary
	case 1, 2, 3:
		return summary + " (" + strings.Join(changes, ", ") + " 变化)"
	default:
		return fmt.Sprintf("%s (%d 个字段变化)", summary, len(changes))
	}
}

func failureSummary(label string, err error) string {
	if strings.TrimSpace(label) == "" {
		label = "操作"
	}
	return fmt.Sprintf("操作失败: %s — %v", label, err)
}

func leaseSummary(mode string, resource string) string {
	label := map[string]string{
		"exclusive": "独占",
		"shared":    "共享",
		"observe":   "观察",
	}[mode]
	if label == "" {
		label = mode
	}
	if resource == "" {
		return "获取" + label + "租约"
	}
	return fmt.Sprintf("获取%s租约 (%s)", label, resource)
}
