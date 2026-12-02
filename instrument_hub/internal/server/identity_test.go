package server

import (
	"net/http/httptest"
	"strings"
	"testing"
)

// TestSanitizeActor 锁住"归属字符串"的唯一归一化规则。
//
// 这条规则同时被浏览器（identity.js 的 validate）与服务器（actorOf）使用，
// 所以表里的每一行都是一份跨端契约：任何一端放宽/收紧，转发来的
// "Lab-B/张三" 就会与本机设置的名字拆出不同的 (node, who)。
func TestSanitizeActor(t *testing.T) {
	overlong := strings.Repeat("名", MaxActorRunes+1) // 33 runes
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"empty falls back to local", "", "local"},
		{"whitespace only", "   \t\n ", "local"},
		{"plain ascii", "alice", "alice"},
		{"cjk name", "张三", "张三"},
		{"surrounding spaces trimmed", "  张三  ", "张三"},
		{"inner whitespace collapsed", "张  三", "张 三"},
		{"allowed punctuation", "ops-1.lead", "ops-1.lead"},
		{"underscore and digits", "lab_02", "lab_02"},
		{"overlong rejected", overlong, "local"},
		{"exactly max runes kept", strings.Repeat("名", MaxActorRunes), strings.Repeat("名", MaxActorRunes)},
		{"control char rejected", "张\x01三", "local"},
		{"newline inside rejected", "张\n三", "local"},
		{"emoji rejected", "张三😀", "local"},
		{"forwarded", "Lab-B/张三", "Lab-B/张三"},
		{"forwarded trims both sides", "  Lab-B / 张三 ", "Lab-B/张三"},
		{"forwarded without who", "Lab-B/", "Lab-B/local"},
		{"forwarded with empty node", "/张三", "张三"},
		{"two slashes rejected", "a/b/c", "local"},
		{"lone slash", "/", "local"},
		{"slash in forwarded who rejected", "Lab-B/张/三", "local"},
		{"bad char in node rejected", "Lab B!/张三", "local"},
		{"bad char in who rejected", "Lab-B/张!", "local"},
		{"overlong who rejected", "Lab-B/" + overlong, "local"},
		{"long but valid forwarded truncated to byte cap", "TS-ASTATION-实验台/" + strings.Repeat("名", MaxActorRunes), ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := sanitizeActor(tc.in)
			if tc.want == "" {
				// 字节上限：仍必须是合法形态、仍保留 node、且不超过 128 字节。
				if len(got) > maxForwardedActorBytes {
					t.Fatalf("sanitizeActor(%q) = %q (%d bytes), want <= %d",
						tc.in, got, len(got), maxForwardedActorBytes)
				}
				node, who := splitActor(got)
				if node != "TS-ASTATION-实验台" || who == "" {
					t.Fatalf("sanitizeActor(%q) = %q, want node preserved", tc.in, got)
				}
				return
			}
			if got != tc.want {
				t.Fatalf("sanitizeActor(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// TestSplitActor 锁住 node/who 的拆分语义（含"没写 who 就是 local"）。
func TestSplitActor(t *testing.T) {
	cases := []struct {
		in       string
		wantNode string
		wantWho  string
	}{
		{"张三", "", "张三"},
		{"", "", "local"},
		{"Lab-B/张三", "Lab-B", "张三"},
		{"Lab-B/", "Lab-B", "local"},
		{"Lab-B/local", "Lab-B", "local"},
		{" 台架B / 李四 ", "台架B", "李四"},
	}
	for _, tc := range cases {
		node, who := splitActor(tc.in)
		if node != tc.wantNode || who != tc.wantWho {
			t.Fatalf("splitActor(%q) = (%q, %q), want (%q, %q)", tc.in, node, who, tc.wantNode, tc.wantWho)
		}
	}
}

// TestActorOfHeader：没有头 → local；有头 → 归一后的值（而不是原样回显）。
func TestActorOfHeader(t *testing.T) {
	s := &Server{}
	cases := []struct {
		name   string
		header string
		set    bool
		want   string
	}{
		{"no header", "", false, "local"},
		{"empty header", "", true, "local"},
		{"plain", "张三", true, "张三"},
		{"forwarded", "Lab-B/张三", true, "Lab-B/张三"},
		{"forwarded without who", "Lab-B/", true, "Lab-B/local"},
		{"dirty header falls back", "张\x00三/../x", true, "local"},
		{"whitespace collapsed", " 李  四 ", true, "李 四"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest("GET", "/v1/leases", nil)
			if tc.set {
				req.Header.Set("X-InstrumentHub-Actor", tc.header)
			}
			if got := s.actorOf(req); got != tc.want {
				t.Fatalf("actorOf(header=%q) = %q, want %q", tc.header, got, tc.want)
			}
		})
	}
}
