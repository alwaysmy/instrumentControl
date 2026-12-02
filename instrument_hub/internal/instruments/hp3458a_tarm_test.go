package instruments

import (
	"context"
	"strings"
	"testing"
)

// scriptedConn 是只在测试里用的假会话：按命令返回预设响应，并记录所有写命令。
// 它让"设备行为"可以被离线断言——3458A 的 TARM 复原、SDS 的二进制块这类
// 真机实测出来的规则，不能再靠下次接上仪器才发现回归。
type scriptedConn struct {
	queries map[string]string
	// querySeq 支持同一命令多次查询返回不同值（如 ID? 第一次为空、第二次正常）。
	querySeq map[string][]string
	writes   []string
	seqIdx   map[string]int
	blocks   map[string][]byte
}

func newScriptedConn() *scriptedConn {
	return &scriptedConn{
		queries:  map[string]string{},
		querySeq: map[string][]string{},
		seqIdx:   map[string]int{},
		blocks:   map[string][]byte{},
	}
}

func (c *scriptedConn) Query(_ context.Context, cmd string) (string, error) {
	if seq, ok := c.querySeq[cmd]; ok {
		i := c.seqIdx[cmd]
		if i >= len(seq) {
			i = len(seq) - 1
		}
		c.seqIdx[cmd] = i + 1
		return seq[i], nil
	}
	return c.queries[cmd], nil
}

func (c *scriptedConn) Write(_ context.Context, cmd string) error {
	c.writes = append(c.writes, cmd)
	return nil
}

func (c *scriptedConn) QueryBlock(_ context.Context, cmd string, _ int) ([]byte, error) {
	return c.blocks[cmd], nil
}

func (c *scriptedConn) ReadLine(context.Context) (string, error) { return "", nil }
func (c *scriptedConn) Clear(context.Context) error              { return nil }
func (c *scriptedConn) IFC(context.Context) error                { return nil }
func (c *scriptedConn) Close() error                             { return nil }

func (c *scriptedConn) wrote(prefix string) bool {
	for _, w := range c.writes {
		if strings.HasPrefix(w, prefix) {
			return true
		}
	}
	return false
}

// TestTriggerReadRestoresTarm 锁住 2026-12-01 在 TS-ASTATION 实测出来的设备行为：
//
//	`TARM SGL,1` 读完后设备自己把 TARM 置为 HOLD(4)。不还原的话，每读一次就
//	把仪器留在 HOLD，后续面板 SINGLE / 外部触发会静默不响应。
//	实测证据：verify_remote_3458a.ps1 修复前报 `DRIFT tarm: AUTO -> HOLD`。
func TestTriggerReadRestoresTarm(t *testing.T) {
	conn := newScriptedConn()
	// 读数前 TARM=AUTO(1)，读完设备回报 HOLD(4)——用 querySeq 模拟这个变化。
	conn.querySeq["TARM?"] = []string{"1", "4"}
	conn.queries["TARM SGL,1"] = "9.999973722"

	d := &HP3458A{}
	value, err := d.triggerRead(context.Background(), conn)
	if err != nil {
		t.Fatalf("triggerRead: %v", err)
	}
	if value != 9.999973722 {
		t.Fatalf("value = %v, want 9.999973722", value)
	}
	// 关键断言：读完必须发过一条 TARM AUTO 把状态交还。
	if !conn.wrote("TARM AUTO") {
		t.Fatalf("TARM not restored; writes = %v", conn.writes)
	}
}

// TestTriggerReadKeepsHoldWhenAlreadyHold 反向用例：设备本来就是 HOLD 时，
// 为了出数会先切 AUTO；这里只断言"确实出数了"，不额外要求复原（原状态就是 HOLD）。
func TestTriggerReadFromHold(t *testing.T) {
	conn := newScriptedConn()
	conn.querySeq["TARM?"] = []string{"4", "4"}
	conn.queries["TARM SGL,1"] = "1.234"

	d := &HP3458A{}
	value, err := d.triggerRead(context.Background(), conn)
	if err != nil {
		t.Fatalf("triggerRead: %v", err)
	}
	if value != 1.234 {
		t.Fatalf("value = %v, want 1.234", value)
	}
	if !conn.wrote("TARM AUTO") {
		t.Fatalf("HOLD should be switched to AUTO before reading; writes = %v", conn.writes)
	}
}

// TestAlignSessionSkipsStaleResponse 锁住"整条响应流滞后一格"这条实测现象：
// 新建 GPIB 会话后第一个 ID? 拿到的是上一次的残留，第二次才对。
// alignSession 必须以第二次为准，否则身份校验会把真设备判成"不是 3458A"。
func TestAlignSessionSkipsStaleResponse(t *testing.T) {
	conn := newScriptedConn()
	conn.querySeq["ID?"] = []string{"", "HP3458A"}

	d := &HP3458A{}
	if err := d.alignSession(context.Background(), conn); err != nil {
		t.Fatalf("alignSession: %v", err)
	}
	if len(conn.seqIdx) == 0 || conn.seqIdx["ID?"] != 2 {
		t.Fatalf("expected two ID? queries, got %d", conn.seqIdx["ID?"])
	}
}

func TestAlignSessionRejectsWrongDevice(t *testing.T) {
	conn := newScriptedConn()
	conn.querySeq["ID?"] = []string{"", "SDS824X HD"}

	d := &HP3458A{}
	if err := d.alignSession(context.Background(), conn); err == nil {
		t.Fatal("expected identity mismatch error for non-3458A device")
	}
}
