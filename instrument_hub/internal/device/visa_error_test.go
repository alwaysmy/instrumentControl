package device

import (
	"encoding/base64"
	"strings"
	"testing"
	"unicode/utf8"
)

// 这一组断言锁住 B10 的 **Go 侧兜底**。
//
// 根因在 C++ 辅助进程：它把 VISA 库返回的本地化状态文本（ANSI 代码页）原样
// 塞进 base64，宿主按 UTF-8 解码后就是乱码（3458A 那行 "-1073807343 λ..."）。
// 真正的修法在 native/visa-helper/main.cpp（CP_ACP → UTF-8 + 附英文释义），
// 但宿主不能假设外部 exe 一定是新版——老 exe、第三方替换的 exe 都可能送来
// 非 UTF-8 字节。所以这里再兜一层：非法字节替换掉，并补上常见状态码的英文含义。

// TestDecodeErrSanitizesInvalidUTF8 是核心回归：非 UTF-8 字节不得原样进入错误信息。
func TestDecodeErrSanitizesInvalidUTF8(t *testing.T) {
	// 构造一段典型的"ANSI 代码页文本"：0xB4 0xED 是 GBK 里"电"的一半，
	// 单独出现时不是合法 UTF-8。base64 编码后走 decodeErr 这条真实路径。
	raw := []byte("-1073807343 \xb4\xed\xce\xf3: \xc9\xe8\xb1\xb8\xb2\xbb\xb4\xe6\xd4\xda")
	resp := "ERR " + base64.StdEncoding.EncodeToString(raw)

	got := decodeErr(resp)
	if !utf8.ValidString(got) {
		t.Fatalf("decodeErr returned invalid UTF-8: %q", got)
	}
	if strings.ContainsRune(got, '\uFFFD') == false {
		t.Logf("note: no replacement rune (input may have been pure ASCII): %q", got)
	}
	// 状态码本身必须保留——排障靠它。
	if !strings.Contains(got, "-1073807343") {
		t.Fatalf("status code lost in sanitization: %q", got)
	}
}

// TestDecodeErrAddsCanonicalMeaning：常见 VISA 状态码要附上英文含义。
//
// 本机化消息可能是任何语言、任何代码页；英文释义是唯一稳定的那部分，
// UI 与日志都应该能看到它。
func TestDecodeErrAddsCanonicalMeaning(t *testing.T) {
	cases := []struct {
		code int64
		want string
	}{
		{-1073807343, "no matching device resource"},
		{-1073807339, "timeout"},
		{-1073807340, "invalid session"},
	}
	for _, c := range cases {
		resp := "ERR " + base64.StdEncoding.EncodeToString([]byte(itoa(c.code)))
		got := decodeErr(resp)
		if !strings.Contains(strings.ToLower(got), c.want) {
			t.Errorf("code %d: %q does not mention %q", c.code, got, c.want)
		}
	}
}

// TestDecodeErrLeavesPlainTextAlone：纯 ASCII 消息不该被改写（只补释义）。
func TestDecodeErrLeavesPlainTextAlone(t *testing.T) {
	resp := "ERR " + base64.StdEncoding.EncodeToString([]byte("-1073807339 viRead timed out"))
	got := decodeErr(resp)
	if !strings.Contains(got, "viRead timed out") {
		t.Fatalf("original text lost: %q", got)
	}
	if !strings.Contains(got, "timeout") {
		t.Fatalf("canonical meaning missing: %q", got)
	}
	// 不能把"timeout"重复堆两遍（原文已含）。
	if strings.Count(strings.ToLower(got), "timeout") > 2 {
		t.Fatalf("meaning duplicated: %q", got)
	}
}

func itoa(v int64) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var buf [24]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
