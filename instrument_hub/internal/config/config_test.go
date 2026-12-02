package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestSaveLoadRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	cfg, err := Default()
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "data")
	if err := Save(path, cfg); err != nil {
		t.Fatal(err)
	}
	loaded, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Token != cfg.Token || loaded.Listen != cfg.Listen || len(loaded.Instruments) != 1 {
		t.Fatalf("config mismatch: %#v", loaded)
	}
}

func TestValidateRejectsDuplicateInstrument(t *testing.T) {
	cfg := Config{Version: 1, Listen: "127.0.0.1:8766", DataDir: "data", Instruments: []InstrumentConfig{{ID: "a", Plugin: "p"}, {ID: "a", Plugin: "p"}}}
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected duplicate instrument error")
	}
}

// TestPluginDirStaysAbsoluteAcrossSaveLoad 锁住 B4：
//
//	README 的 `--home ./run/dev` 会让配置路径是相对的；Load 会把相对的
//	plugin_dir 拼到 config 目录上，但若 config 路径本身是相对的就仍是相对
//	路径（"plugins"）。Save 再把它写回文件，下一次 Load 会把它当成相对
//	config 目录的路径再拼一次 → run\dev\plugins\plugins，启动时报
//	unknown plugin。
//
// 判据：相对 config 路径 + 相对 plugin_dir，经过 Load→Save→Load 后
// PluginDir 必须稳定为同一个**绝对**目录。
func TestPluginDirStaysAbsoluteAcrossSaveLoad(t *testing.T) {
	base := t.TempDir()
	// 切到 base 下，用一个**相对**的 home，复现 README 里的用法。
	t.Chdir(base)
	home := filepath.Join("run", "dev")
	path := filepath.Join(home, "config.json")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	raw := `{"version":1,"listen":"127.0.0.1:18801","token":"t","data_dir":"data","plugin_dir":"plugins"}`
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}

	first, err := Load(path)
	if err != nil {
		t.Fatalf("first load: %v", err)
	}
	if !filepath.IsAbs(first.PluginDir) {
		t.Fatalf("Load must resolve plugin_dir to an absolute path, got %q", first.PluginDir)
	}
	want := first.PluginDir

	if err := Save(path, first); err != nil {
		t.Fatalf("save: %v", err)
	}
	second, err := Load(path)
	if err != nil {
		t.Fatalf("second load: %v", err)
	}
	if second.PluginDir != want {
		t.Fatalf("plugin_dir drifted across save/load: %q -> %q", want, second.PluginDir)
	}
	if !filepath.IsAbs(second.PluginDir) {
		t.Fatalf("second load plugin_dir not absolute: %q", second.PluginDir)
	}
	// 落盘的文件里也不能是"会被二次解析"的相对路径。
	var stored map[string]any
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &stored); err != nil {
		t.Fatal(err)
	}
	if got, _ := stored["plugin_dir"].(string); got != want {
		t.Fatalf("config.json plugin_dir = %q, want %q", got, want)
	}
}

// TestEventRetentionDefaultsAndMinimums 锁住 B11 的配置面：
//
//	两个设置都必须在 config.json 里可配，且有**安全下限**——写错一个 0 不该
//	把事件表清空。缺省值要能直接跑（20000 行 / 14 天）。
func TestEventRetentionDefaultsAndMinimums(t *testing.T) {
	cfg := Config{Version: 1, Listen: "127.0.0.1:1", Token: "t", DataDir: "/x"}
	rows, days := cfg.EffectiveEventRetention()
	if rows != DefaultEventRetentionRows || days != DefaultEventRetentionDays {
		t.Fatalf("defaults = (%d, %d), want (%d, %d)", rows, days, DefaultEventRetentionRows, DefaultEventRetentionDays)
	}

	// 显式配置生效。
	cfg.EventRetentionRows = 30000
	cfg.EventRetentionDays = 30
	if rows, days := cfg.EffectiveEventRetention(); rows != 30000 || days != 30 {
		t.Fatalf("explicit = (%d, %d), want (30000, 30)", rows, days)
	}

	// 低于下限 → 抬到下限（而不是拒绝启动，也不是照做）。
	cfg.EventRetentionRows = 1
	cfg.EventRetentionDays = 0
	rows, days = cfg.EffectiveEventRetention()
	if rows != MinEventRetentionRows || days != DefaultEventRetentionDays {
		t.Fatalf("clamped = (%d, %d), want (%d, %d)", rows, days, MinEventRetentionRows, DefaultEventRetentionDays)
	}

	// Validate 不能因为保留设置而拒绝配置。
	if err := cfg.Validate(); err != nil {
		t.Fatalf("retention settings must not break Validate: %v", err)
	}
}

// TestDataDirIsResolvedPerConfigFile 是 R1 的回归。
//
// 根因：`data_dir` 是**相对路径**时，Load 没有把它落成绝对路径，于是
// `store.Open(filepath.Join(cfg.DataDir, "state.db"))` 用进程 CWD 解析——
// 从同一个工作目录启动的三个 hub（README 的 `--home ./run/x` 形态）会
// 打开**同一个 SQLite 文件**。它们共享 requests 表，于是 A 转发的写请求
// 在对端 C 上撞上 A 自己写入的 request_id 行（actor 不同）→
// "remote accept-c: request_id conflict"，而且两边事件日志一模一样。
//
// 判据：不同 config 文件里的同一个相对 data_dir 必须解析成**不同**的绝对目录。
func TestDataDirIsResolvedPerConfigFile(t *testing.T) {
	base := t.TempDir()
	t.Chdir(base)
	plug := filepath.Join(base, "plugins")
	if err := os.MkdirAll(plug, 0o755); err != nil {
		t.Fatal(err)
	}

	makeCfg := func(name, port string) Config {
		home := filepath.Join("run", name)
		if err := os.MkdirAll(home, 0o755); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(home, "config.json")
		// 用 json.Marshal 拼，免得手写转义在 Windows 路径上出错。
		blob, err := json.Marshal(map[string]any{
			"version": 1, "listen": "127.0.0.1:" + port,
			"data_dir": "data", "plugin_dir": plug,
		})
		if err != nil {
			t.Fatal(err)
		}
		raw := string(blob)
		if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := Load(path)
		if err != nil {
			t.Fatalf("load %s: %v", name, err)
		}
		return cfg
	}

	a := makeCfg("hub-a", "18851")
	c := makeCfg("hub-c", "18852")

	if !filepath.IsAbs(a.DataDir) {
		t.Fatalf("data_dir must be absolute after Load, got %q (R1: three hubs share one DB)", a.DataDir)
	}
	if !filepath.IsAbs(c.DataDir) {
		t.Fatalf("data_dir must be absolute after Load, got %q", c.DataDir)
	}
	if a.DataDir == c.DataDir {
		t.Fatalf("two hubs resolved to the SAME data_dir %q — they would share one SQLite file (R1)", a.DataDir)
	}
	// 各自应落在自己的 config 目录下。
	if filepath.Dir(a.DataDir) != filepath.Join(base, "run", "hub-a") {
		t.Fatalf("hub-a data_dir = %q, want under run/hub-a", a.DataDir)
	}
	// 往返稳定：Save 再 Load 不能漂移。
	if err := Save(filepath.Join("run", "hub-a", "config.json"), a); err != nil {
		t.Fatal(err)
	}
	again, err := Load(filepath.Join("run", "hub-a", "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	if again.DataDir != a.DataDir {
		t.Fatalf("data_dir drifted across save/load: %q -> %q", a.DataDir, again.DataDir)
	}
}
