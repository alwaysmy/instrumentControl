package instruments

import (
	"context"
	"encoding/binary"
	"math"
	"testing"
)

// 锁住 SDS 波形读取的两个真机约束（2026-12-01 实测）：
//
//  1. **必须 STOP → 读 → RUN**：采集运行中反复发 `WAV:DATA?` 会把采集引擎
//     搞进异常态；而且运行中读到的数据前后不一致。
//  2. **二进制块必须读满**：`WAV:DATA?` 的 int16 载荷里天然含 0x0A，
//     若 helper 把 0x0A 当行终止符，2592 字节只会拿到 24 字节
//     （原始症状：`waveform data short: got 24 bytes, want 2592`）。
//     这条由 visa-helper 的 BLOCK 关终止符修好，这里断言"短包必须报错，
//     不许把截断数据当成功返回"。

func buildPreamble(vdiv, offset, code, interval float32) []byte {
	buf := make([]byte, 0x100)
	binary.LittleEndian.PutUint32(buf[0x9C:], math.Float32bits(vdiv))
	binary.LittleEndian.PutUint32(buf[0xA0:], math.Float32bits(offset))
	binary.LittleEndian.PutUint32(buf[0xA4:], math.Float32bits(code))
	binary.LittleEndian.PutUint32(buf[0xB0:], math.Float32bits(interval))
	return buf
}

func TestReadWaveformStopsAndRestores(t *testing.T) {
	conn := newScriptedConn()
	points := 8
	conn.queries[":TRIGger:STATus?"] = "Run"
	conn.queries["WAV:POIN?"] = "1000"
	conn.queries["WAV:WIDT?"] = "BYTE"
	conn.blocks["WAV:PRE?"] = buildPreamble(0.5, 0, 32768, 1e-9)

	blob := make([]byte, points*2)
	for i := 0; i < points; i++ {
		binary.LittleEndian.PutUint16(blob[i*2:], uint16(int16(i*100)))
	}
	conn.blocks["WAV:DATA?"] = blob

	s := &SDS824XHD{}
	out, err := s.readWaveform(context.Background(), conn, "C1", points)
	if err != nil {
		t.Fatalf("readWaveform: %v", err)
	}
	if got := out["points"]; got != points {
		t.Fatalf("points = %v, want %d", got, points)
	}
	// 采集在运行 → 必须先 STOP，读完再 RUN
	if !conn.wrote(":TRIGger:STOP") {
		t.Fatalf("missing STOP; writes = %v", conn.writes)
	}
	if !conn.wrote(":TRIGger:RUN") {
		t.Fatalf("missing RUN restore; writes = %v", conn.writes)
	}
	// 波形读取参数必须复原（否则一次刷新就改了用户的 POIN/WIDT）
	if !conn.wrote("WAV:POIN 1000") {
		t.Fatalf("WAV:POIN not restored; writes = %v", conn.writes)
	}
	if !conn.wrote("WAV:WIDT BYTE") {
		t.Fatalf("WAV:WIDT not restored; writes = %v", conn.writes)
	}
	volts, ok := out["volts"].([]float64)
	if !ok || len(volts) != points {
		t.Fatalf("volts = %T len %d, want %d float64", out["volts"], len(volts), points)
	}
	// V = raw/code*vdiv - offset；raw=0 时 V = -offset = 0
	if math.Abs(volts[0]) > 1e-9 {
		t.Fatalf("volts[0] = %v, want 0", volts[0])
	}
}

func TestReadWaveformRejectsShortBlock(t *testing.T) {
	conn := newScriptedConn()
	points := 1296
	conn.queries[":TRIGger:STATus?"] = "Stop"
	conn.blocks["WAV:PRE?"] = buildPreamble(0.5, 0, 32768, 1e-9)
	// 只给 24 字节——正是终止符截断时的真实症状
	conn.blocks["WAV:DATA?"] = make([]byte, 24)

	s := &SDS824XHD{}
	if _, err := s.readWaveform(context.Background(), conn, "C1", points); err == nil {
		t.Fatal("expected error on truncated waveform block, got nil")
	}
}

func TestReadWaveformNoStopWhenAlreadyStopped(t *testing.T) {
	conn := newScriptedConn()
	points := 4
	conn.queries[":TRIGger:STATus?"] = "Stop"
	conn.blocks["WAV:PRE?"] = buildPreamble(0.5, 0, 32768, 1e-9)
	conn.blocks["WAV:DATA?"] = make([]byte, points*2)

	s := &SDS824XHD{}
	if _, err := s.readWaveform(context.Background(), conn, "C1", points); err != nil {
		t.Fatalf("readWaveform: %v", err)
	}
	// 已经停了就不要发 STOP/RUN —— 那会打断用户刻意保持的停止态
	if conn.wrote(":TRIGger:STOP") || conn.wrote(":TRIGger:RUN") {
		t.Fatalf("should not touch trigger state when already stopped; writes = %v", conn.writes)
	}
}
