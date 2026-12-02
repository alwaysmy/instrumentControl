package logging

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLineStamperPrefixesAndBuffers(t *testing.T) {
	var buf bytes.Buffer
	s := newLineStamper(&buf)
	now := time.Date(2026, 12, 1, 9, 30, 5, 0, time.Local)
	s.now = func() time.Time { return now }

	// 半行不应立刻落盘（否则时间戳会插在句子中间）。
	if _, err := s.Write([]byte("hello ")); err != nil {
		t.Fatal(err)
	}
	if buf.Len() != 0 {
		t.Fatalf("partial line written early: %q", buf.String())
	}
	if _, err := s.Write([]byte("world\nsecond\n\n")); err != nil {
		t.Fatal(err)
	}
	want := "2026-12-01 09:30:05 hello world\n2026-12-01 09:30:05 second\n\n"
	if got := buf.String(); got != want {
		t.Fatalf("got %q want %q", got, want)
	}
	// 尾巴没有换行 → Flush 补一行。
	_, _ = s.Write([]byte("tail"))
	s.Flush()
	if !strings.HasSuffix(buf.String(), "2026-12-01 09:30:05 tail\n") {
		t.Fatalf("flush missing tail: %q", buf.String())
	}
}

func TestLoggerTeesToFileAndEcho(t *testing.T) {
	dir := t.TempDir()
	var echo bytes.Buffer
	lg, err := Open(dir, Options{Echo: &echo})
	if err != nil {
		t.Fatal(err)
	}
	if err := lg.Attach(); err != nil {
		t.Fatal(err)
	}
	path := lg.Path()
	defer func() { _ = lg.Close() }() // 断言失败时也必须把 os.Stdout 还回去

	if _, err := os.Stdout.WriteString("first line\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stderr.WriteString("second line\n"); err != nil {
		t.Fatal(err)
	}
	if err := lg.Close(); err != nil {
		t.Fatal(err)
	}

	var raw []byte
	// 管道是异步排空的，稍等最多 2s 让落盘完成（Close 已等待，这里只是保险）。
	for i := 0; i < 200; i++ {
		raw, err = os.ReadFile(path)
		if err == nil && strings.Contains(string(raw), "second line") {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	text := string(raw)
	for _, want := range []string{"first line", "second line"} {
		if !strings.Contains(text, want) {
			t.Fatalf("log file missing %q: %q", want, text)
		}
	}
	if !strings.Contains(echo.String(), "first line") {
		t.Fatalf("echo writer got no output: %q", echo.String())
	}
	// 每行都要有时间戳前缀（"YYYY-MM-DD HH:MM:SS "）。
	for _, line := range strings.Split(strings.TrimSpace(text), "\n") {
		if len(line) < 20 || line[4] != '-' || line[7] != '-' || line[10] != ' ' || line[13] != ':' {
			t.Fatalf("line without timestamp prefix: %q", line)
		}
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("log file missing: %v", err)
	}
	if filepath.Base(path) != filePrefix+time.Now().Format(dateLayout)+".log" {
		t.Fatalf("unexpected log name: %s", path)
	}
}

func TestPruneDropsOldLogs(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.Local)
	old := now.AddDate(0, 0, -20).Format(dateLayout)
	keep := now.AddDate(0, 0, -1).Format(dateLayout)
	for _, day := range []string{old, keep} {
		if err := os.WriteFile(filepath.Join(dir, filePrefix+day+".log"), []byte("x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	rf := &rotatingFile{dir: dir, keep: KeepDays}
	rf.prune(now)
	if _, err := os.Stat(filepath.Join(dir, filePrefix+old+".log")); !os.IsNotExist(err) {
		t.Fatalf("old log not pruned: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, filePrefix+keep+".log")); err != nil {
		t.Fatalf("recent log should stay: %v", err)
	}
}

func TestParseLogDay(t *testing.T) {
	day, ok := parseLogDay("hub-20261201.log")
	if !ok || day.Format(dateLayout) != "20261201" {
		t.Fatalf("parse failed: %v %v", day, ok)
	}
	if _, ok := parseLogDay("notes-20261201.log"); ok {
		t.Fatal("foreign file must not parse")
	}
}
