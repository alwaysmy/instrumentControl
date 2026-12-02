package config

import (
	"strings"
	"testing"
)

// 这些断言锁住 V2 的对等中控语义：
//   * 本地仪器与远程源**可以并存**（一台中控既管自己的设备，也借别人的）；
//   * 两者都为空也是合法的（刚装好、还没配任何东西）；
//   * 远程 id 是命名空间前缀（`astation:hp3458a`），因此不能含分隔符；
//   * 勾选清单为空 = 导入全部，非空 = 只导入清单内且 enabled 的设备。

func validMaster() Config {
	return Config{
		Version: 1, Listen: "0.0.0.0:8766", Token: "t", DataDir: "/tmp/x",
		Instruments: []InstrumentConfig{{ID: "sds", Label: "SDS", Plugin: "sds824xhd", Enabled: true}},
	}
}

func validRemote(id string) RemoteHubConfig {
	return RemoteHubConfig{ID: id, URL: "192.168.31.35:8766", Token: "master-token", Enabled: true}
}

func TestMasterConfigValid(t *testing.T) {
	if err := validMaster().Validate(); err != nil {
		t.Fatalf("valid master config rejected: %v", err)
	}
}

// TestEmptyConfigIsValid：全新的中控没有任何仪器也没有远程源，必须能启动。
// 之前的实现会报 "no enabled instruments" 让服务起不来，用户连 Web UI 都进不去。
func TestEmptyConfigIsValid(t *testing.T) {
	c := Config{Version: 1, Listen: "127.0.0.1:8766", Token: "t", DataDir: "/tmp/x"}
	if err := c.Validate(); err != nil {
		t.Fatalf("empty config should be valid: %v", err)
	}
}

// TestInstrumentsAndRemotesCoexist 是 V2 与旧版最大的语义差异：
// 旧版把 remote 与 instruments 判为互斥，V2 允许同时存在。
func TestInstrumentsAndRemotesCoexist(t *testing.T) {
	c := validMaster()
	c.Remotes = []RemoteHubConfig{validRemote("astation")}
	if err := c.Validate(); err != nil {
		t.Fatalf("instruments + remotes should coexist: %v", err)
	}
}

func TestRemoteRequiresID(t *testing.T) {
	c := Config{Version: 1, Listen: "127.0.0.1:8766", DataDir: "/tmp/x",
		Remotes: []RemoteHubConfig{{URL: "host:8766", Token: "x", Enabled: true}}}
	if err := c.Validate(); err == nil {
		t.Fatal("remote without id should be rejected")
	}
}

func TestRemoteIDRejectsSeparators(t *testing.T) {
	for _, id := range []string{"a:b", "a/b", "a.b", "a b"} {
		c := Config{Version: 1, Listen: "127.0.0.1:8766", DataDir: "/tmp/x",
			Remotes: []RemoteHubConfig{validRemote(id)}}
		if err := c.Validate(); err == nil {
			t.Errorf("remote id %q should be rejected (it is a namespace prefix)", id)
		}
	}
}

func TestDuplicateRemoteIDRejected(t *testing.T) {
	c := Config{Version: 1, Listen: "127.0.0.1:8766", DataDir: "/tmp/x",
		Remotes: []RemoteHubConfig{validRemote("astation"), validRemote("astation")}}
	if err := c.Validate(); err == nil {
		t.Fatal("duplicate remote id should be rejected")
	}
}

func TestRemoteRequiresURL(t *testing.T) {
	c := Config{Version: 1, Listen: "127.0.0.1:8766", DataDir: "/tmp/x",
		Remotes: []RemoteHubConfig{{ID: "r", Token: "x"}}}
	if err := c.Validate(); err == nil {
		t.Fatal("remote without url should be rejected")
	}
}

// TestRemoteWithoutTokenIsValid 是 R3 的回归（所有者决定 2026-12-01）：
//
//	访问令牌被否决——"局域网内能操作恰恰是需求"。开放模式是默认，远程源
//	只需要一个 URL；令牌是**可选**的加固开关，不是必填项。
func TestRemoteWithoutTokenIsValid(t *testing.T) {
	c := Config{Version: 1, Listen: "127.0.0.1:8766", DataDir: "/tmp/x",
		Remotes: []RemoteHubConfig{{ID: "r", URL: "host:8766"}}}
	if err := c.Validate(); err != nil {
		t.Fatalf("a remote without a token must be valid (open mode is the default): %v", err)
	}
	// 显式给了令牌当然也要通过（加固是允许的）。
	c.Remotes[0].Token = "secret"
	if err := c.Validate(); err != nil {
		t.Fatalf("remote with a token should also validate: %v", err)
	}
}

func TestLocalInstrumentIDRejectsSeparators(t *testing.T) {
	for _, id := range []string{"a:b", "a/b", "a.b"} {
		c := validMaster()
		c.Instruments[0].ID = id
		if err := c.Validate(); err == nil {
			t.Errorf("local instrument id %q should be rejected", id)
		}
	}
}

func TestNormalizeBaseURL(t *testing.T) {
	cases := []struct{ in, want string }{
		{"192.168.31.35:8766", "http://192.168.31.35:8766"},
		{"http://192.168.31.35:8766", "http://192.168.31.35:8766"},
		{"http://192.168.31.35:8766/", "http://192.168.31.35:8766"},
		{"http://host:8766/ui/", "http://host:8766"},
		{"https://lab.example:8443", "https://lab.example:8443"},
		{"  10.0.0.5:8766  ", "http://10.0.0.5:8766"},
	}
	for _, c := range cases {
		got, err := NormalizeBaseURL(c.in)
		if err != nil {
			t.Errorf("%q: unexpected error %v", c.in, err)
			continue
		}
		if got != c.want {
			t.Errorf("%q -> %q, want %q", c.in, got, c.want)
		}
	}
}

func TestNormalizeBaseURLRejectsBadScheme(t *testing.T) {
	if _, err := NormalizeBaseURL("ftp://host:21"); err == nil {
		t.Fatal("ftp scheme should be rejected")
	}
}

func TestNormalizeBaseURLRequiresHost(t *testing.T) {
	if _, err := NormalizeBaseURL("http://"); err == nil {
		t.Fatal("url without host should be rejected")
	}
	if _, err := NormalizeBaseURL("   "); err == nil {
		t.Fatal("blank url should be rejected")
	}
}

func TestRemoteEffectiveNames(t *testing.T) {
	r := RemoteHubConfig{ID: "astation"}
	if r.EffectiveLabel() != "astation" || r.EffectiveBadge() != "astation" {
		t.Fatalf("fallback names wrong: %q %q", r.EffectiveLabel(), r.EffectiveBadge())
	}
	r = RemoteHubConfig{ID: "astation", Label: "TS-ASTATION"}
	if r.EffectiveLabel() != "TS-ASTATION" || r.EffectiveBadge() != "TS-ASTATION" {
		t.Fatalf("label should flow into badge: %q %q", r.EffectiveLabel(), r.EffectiveBadge())
	}
	r.Badge = "远程台"
	if r.EffectiveBadge() != "远程台" {
		t.Fatalf("explicit badge ignored: %q", r.EffectiveBadge())
	}
}

// TestPickForImportsAllWhenNoList：没配勾选清单 = 导入全部。
func TestPickForImportsAllWhenNoList(t *testing.T) {
	r := validRemote("astation")
	r.Badge = "TS-ASTATION"
	enabled, label, badge := r.PickFor("hp3458a", "HP 3458A", "")
	if !enabled || label != "HP 3458A" || badge != "TS-ASTATION" {
		t.Fatalf("import-all failed: enabled=%v label=%q badge=%q", enabled, label, badge)
	}
}

// TestPickForHonoursExplicitList：配了清单就只导入清单内 enabled 的设备，
// 未列出的设备不导入（用户的显式选择优先）。
func TestPickForHonoursExplicitList(t *testing.T) {
	r := validRemote("astation")
	r.Instruments = []RemoteInstrumentPick{
		{UpstreamID: "hp3458a", Enabled: true, Label: "八位半", Badge: "远程"},
		{UpstreamID: "dmm34465a", Enabled: false},
	}
	enabled, label, badge := r.PickFor("hp3458a", "HP 3458A", "")
	if !enabled || label != "八位半" || badge != "远程" {
		t.Fatalf("pick override failed: enabled=%v label=%q badge=%q", enabled, label, badge)
	}
	if enabled, _, _ := r.PickFor("dmm34465a", "34465A", ""); enabled {
		t.Fatal("disabled pick must not be imported")
	}
	if enabled, _, _ := r.PickFor("not-listed", "X", ""); enabled {
		t.Fatal("instrument outside a non-empty pick list must not be imported")
	}
}

func TestPickForKeepsDefaultsWhenPickHasNoOverride(t *testing.T) {
	r := validRemote("astation")
	r.Badge = "TS"
	r.Instruments = []RemoteInstrumentPick{{UpstreamID: "hp3458a", Enabled: true}}
	enabled, label, badge := r.PickFor("hp3458a", "HP 3458A", "")
	if !enabled || label != "HP 3458A" || badge != "TS" {
		t.Fatalf("defaults lost: enabled=%v label=%q badge=%q", enabled, label, badge)
	}
}

func TestEffectiveNodeBadge(t *testing.T) {
	if got := (Config{}).EffectiveNodeBadge(); got != "本地" {
		t.Fatalf("default node badge = %q, want 本地", got)
	}
	if got := (Config{NodeLabel: "Lab-B"}).EffectiveNodeBadge(); got != "Lab-B" {
		t.Fatalf("node badge = %q, want Lab-B", got)
	}
}

// TestErrorMessageIsActionable：错误信息要能直接告诉人怎么改。
// 注意断言的是**仍然存在**的规则（令牌已改为可选，不再报错）。
func TestErrorMessageIsActionable(t *testing.T) {
	c := Config{Version: 1, Listen: "127.0.0.1:8766", DataDir: "/tmp/x",
		Remotes: []RemoteHubConfig{{ID: "r", URL: ""}}}
	err := c.Validate()
	if err == nil {
		t.Fatal("expected error")
	}
	msg := err.Error()
	if !strings.Contains(msg, "url") {
		t.Errorf("error should name the offending field, got: %s", msg)
	}
	if !strings.Contains(msg, `"r"`) {
		t.Errorf("error should name the offending remote, got: %s", msg)
	}
}
