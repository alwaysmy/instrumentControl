package hub

import (
	"github.com/alwaysmy/instrumentHub/internal/model"
	"github.com/alwaysmy/instrumentHub/internal/plugin"
)

// IsStreamOperation 暴露内部判据给外部测试包。
//
// 判据本身不导出到生产 API：它是"哪些操作算高频流"的实现细节，调用方
// 只需要知道结果（waveform 不写事件表），不需要自己判断。
var IsStreamOperation = isStreamOperation

var _ = plugin.Manifest{}

// ForwardEventForTest 暴露"把一条上游事件喂给挂载方"的入口，供去重测试用。
func (h *Hub) ForwardEventForTest(ev model.Event) {
	for _, rh := range h.remoteList() {
		rh.forwardEvent(ev)
		return
	}
}

// StopRemoteStreamsForTest 模拟"断线"：只断事件流连接，远程源本身仍在
// （下一次 startEventStream 会重建连接并回补）。R2 的回补语义依赖这个区别。
func (h *Hub) StopRemoteStreamsForTest() {
	for _, rh := range h.remoteList() {
		rh.resetStream()
	}
}

// BackfillRemotesForTest 触发一次重连回补（R2）。
func (h *Hub) BackfillRemotesForTest() {
	for _, rh := range h.remoteList() {
		rh.backfillEvents()
	}
}

// RestartRemoteStreamsForTest 重建事件流连接（先回补，再继续实时推送）。
func (h *Hub) RestartRemoteStreamsForTest() {
	for _, rh := range h.remoteList() {
		rh.startEventStream()
	}
}

// SetUpstreamBootForTest 伪造记录的上游 boot_id（模拟"对端重启过"）。
func (h *Hub) SetUpstreamBootForTest(bootID string) {
	for _, rh := range h.remoteList() {
		rh.eventMu.Lock()
		rh.lastUpstreamBoot = bootID
		rh.eventMu.Unlock()
		return
	}
}
