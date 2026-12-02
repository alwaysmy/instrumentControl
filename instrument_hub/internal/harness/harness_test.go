package harness

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestStripJSONC：配置文件里常有注释，解析前必须剥掉；但字符串里的 // 不能误剥。
func TestStripJSONC(t *testing.T) {
	// 用普通字符串构造：JSON 里表示一个反斜杠要写两个，Go 里再各转义一次。
	in := []byte("{\n  // 行注释\n  \"url\": \"http://127.0.0.1:8765/mcp\", /* 块注释 */\n  \"path\": \"D:\\\\a\\\\b\"\n}")
	out := stripJSONC(in)
	var doc map[string]any
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatalf("stripped JSONC should parse: %v\n%s", err, out)
	}
	if doc["url"] != "http://127.0.0.1:8765/mcp" {
		t.Fatalf("string content was damaged (// inside a string must survive): %v", doc["url"])
	}
	if doc["path"] != `D:\a\b` {
		t.Fatalf("backslashes were damaged: %v", doc["path"])
	}
}

// TestBuildPlanCreateAndApply：新文件 → 建表 → 写入 → 可回滚。
func TestBuildPlanCreateAndApply(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "opencode.json")
	target := Detected{Kind: KindOpenCode, Name: "opencode", ConfigPath: path, MergeHint: "mcp"}

	plan, err := BuildPlan(target, ServerEntry{Type: "remote", URL: "http://127.0.0.1:8765/mcp", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if plan.Action != "create" {
		t.Fatalf("action = %s, want create", plan.Action)
	}
	if !strings.Contains(plan.Diff, "127.0.0.1:8765") {
		t.Fatalf("diff should show the url: %s", plan.Diff)
	}

	applied, err := Apply(plan)
	if err != nil {
		t.Fatal(err)
	}
	if applied.Backup != "" {
		t.Fatal("creating a new file should not produce a backup")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	mcp, _ := doc["mcp"].(map[string]any)
	entry, _ := mcp[ServerName].(map[string]any)
	if entry["url"] != "http://127.0.0.1:8765/mcp" {
		t.Fatalf("url not written: %v", entry)
	}
}

// TestBuildPlanPreservesOtherEntries 是这条路径最重要的回归：
// 别人的 mcp 条目必须原样保留，不能被我们的写入抹掉。
func TestBuildPlanPreservesOtherEntries(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "opencode.json")
	original := `{
  "$schema": "https://opencode.ai/config.json",
  "mcp": {
    "everything-search": {"type": "remote", "url": "http://127.0.0.1:8286/mcp", "enabled": true},
    "instruments": {"type": "remote", "url": "http://127.0.0.1:9999/old", "enabled": true}
  },
  "theme": "dark"
}`
	if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	target := Detected{Kind: KindOpenCode, Name: "opencode", ConfigPath: path, MergeHint: "mcp"}
	plan, err := BuildPlan(target, ServerEntry{Type: "remote", URL: "http://127.0.0.1:8765/mcp", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if plan.Action != "update" {
		t.Fatalf("action = %s, want update", plan.Action)
	}
	// 必须接返回值：Backup 路径是通过返回值带出的（plan 是值传递）
	applied, err := Apply(plan)
	if err != nil {
		t.Fatal(err)
	}
	plan = applied
	if plan.Backup == "" {
		t.Fatal("update must create a backup")
	}
	data, _ := os.ReadFile(path)
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	mcp := doc["mcp"].(map[string]any)
	if _, ok := mcp["everything-search"]; !ok {
		t.Fatal("other mcp entries must be preserved")
	}
	if doc["theme"] != "dark" {
		t.Fatal("top-level keys must be preserved")
	}
	if mcp[ServerName].(map[string]any)["url"] != "http://127.0.0.1:8765/mcp" {
		t.Fatal("our entry should be updated")
	}

	// 回滚必须恢复原文
	if err := Rollback(plan.Backup, path); err != nil {
		t.Fatal(err)
	}
	restored, _ := os.ReadFile(path)
	if string(restored) != original {
		t.Fatalf("rollback did not restore original:\n%s", restored)
	}
}

// TestBuildPlanNoop：已是同一地址时不产生写入（幂等）。
func TestBuildPlanNoop(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "opencode.json")
	content := `{"mcp":{"instruments":{"type":"remote","url":"http://127.0.0.1:8765/mcp","enabled":true}}}`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	target := Detected{Kind: KindOpenCode, Name: "opencode", ConfigPath: path, MergeHint: "mcp"}
	plan, err := BuildPlan(target, ServerEntry{Type: "remote", URL: "http://127.0.0.1:8765/mcp", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if plan.Action != "noop" {
		t.Fatalf("action = %s, want noop", plan.Action)
	}
}

// TestBuildPlanRejectsBrokenJSON：解析失败必须报错，绝不覆盖（否则会把用户配置写坏）。
func TestBuildPlanRejectsBrokenJSON(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "broken.json")
	if err := os.WriteFile(path, []byte(`{"mcp": {`), 0o600); err != nil {
		t.Fatal(err)
	}
	target := Detected{Kind: KindOpenCode, Name: "opencode", ConfigPath: path, MergeHint: "mcp"}
	if _, err := BuildPlan(target, ServerEntry{Type: "remote", URL: "http://x/mcp"}); err == nil {
		t.Fatal("broken JSON must be rejected, not silently rewritten")
	}
	// 文件必须原样
	data, _ := os.ReadFile(path)
	if string(data) != `{"mcp": {` {
		t.Fatal("file must not be touched when planning fails")
	}
}

// TestBuildPlanYAMLUnsupported：YAML/TOML 配置不自动写，只给手工片段。
func TestBuildPlanYAMLUnsupported(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "cordis.patch.yml")
	if err := os.WriteFile(path, []byte("mcp: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	target := Detected{Kind: KindDSH, Name: "DSH", ConfigPath: path, MergeHint: "mcp"}
	plan, err := BuildPlan(target, ServerEntry{Type: "remote", URL: "http://127.0.0.1:8765/mcp", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if plan.Action != "unsupported" {
		t.Fatalf("action = %s, want unsupported", plan.Action)
	}
	if !strings.Contains(plan.Diff, "8765") {
		t.Fatal("should still show what to paste manually")
	}
}
