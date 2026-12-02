package hub

import (
	"fmt"
	"strings"

	"github.com/alwaysmy/instrumentHub/internal/device"
)

// ScreenTarget 描述"要打开某台仪器的屏幕，该连哪里"。
//
// 它是 hub 对 server 层暴露的一个只读查询：屏幕串流需要绕过 SCPI 直连示波器
// 的 VNC 端口，而"那台示波器的地址"只存在于配置的 transport 里（插件进程
// 知道，但它的 JSON-RPC 是同步请求/响应，开不了长连接）。
//
// 远程设备（`<remote>:<id>`）的 VNC 端口在**对端**网络上，本机不直接连；
// Remote=true 时调用方应改用 screen_frame 拉帧或代理对端流。
type ScreenTarget struct {
	Instrument string
	Host       string
	Port       int
	Remote     bool
	ProviderID string
}

// DefaultVNCport 是 RFB 的默认端口。
const DefaultVNCport = 5900

// ScreenTarget 解析一台仪器的 VNC 目标。
//
// 端口来源优先级：transport.screen_port / options.screen_port → 资源串里的
// 端口（SOCKET 形态）→ 5900。允许覆盖是因为 SDS 手册有
// `:SYSTem:COMMunicate:VNCPort`，用户可能改过；我们**不查询**它（那要开
// SCPI 会话，而屏幕功能的全部意义是"不占 SCPI"）。
func (h *Hub) ScreenTarget(instrument string) (ScreenTarget, bool) {
	if strings.TrimSpace(instrument) == "" {
		return ScreenTarget{}, false
	}
	if rh, _, ok := h.remoteFor(instrument); ok {
		return ScreenTarget{
			Instrument: instrument, Remote: true, ProviderID: rh.remoteID,
			// Host 留空：远程设备的 VNC 地址在本机不可达，调用方不该拿它去拨号。
			Host: "",
		}, true
	}
	cfg := h.configSnapshot()
	for _, inst := range cfg.Instruments {
		if inst.ID != instrument || !inst.Enabled {
			continue
		}
		host, port, ok := device.HostFromResource(stringValue(inst.Transport["resource"]))
		if !ok {
			return ScreenTarget{Instrument: instrument}, true
		}
		if p, ok := intValue(inst.Transport["screen_port"]); ok && p > 0 {
			port = p
		} else if p, ok := intValue(inst.Options["screen_port"]); ok && p > 0 {
			port = p
		}
		if port <= 0 {
			port = DefaultVNCport
		}
		return ScreenTarget{Instrument: instrument, Host: host, Port: port}, true
	}
	return ScreenTarget{}, false
}

// ScreenTargetOrError 是 ScreenTarget 的报错版（供 HTTP 层直接映射状态码）。
func (h *Hub) ScreenTargetOrError(instrument string) (ScreenTarget, error) {
	target, ok := h.ScreenTarget(instrument)
	if !ok {
		return ScreenTarget{}, fmt.Errorf("unknown instrument %q", instrument)
	}
	return target, nil
}

func stringValue(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func intValue(v any) (int, bool) {
	switch n := v.(type) {
	case float64:
		return int(n), true
	case int:
		return n, true
	case int64:
		return int(n), true
	}
	return 0, false
}
