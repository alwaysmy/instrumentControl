package device

import (
	"strconv"
	"strings"
)

// HostFromResource 从 VISA 资源串里取出网络主机名与端口。
//
// 只处理 TCPIP 资源（其余 USB/GPIB/ASRL 没有可直连的 IP）：
//
//	TCPIP0::192.168.31.220::inst0::INSTR   → ("192.168.31.220", 0, true)
//	TCPIP0::192.168.31.220::5025::SOCKET   → ("192.168.31.220", 5025, true)
//	TCPIP0::[fe80::1%3]::INSTR             → ("fe80::1%3", 0, true)
//	USB0::0x1234::...::INSTR               → ("", 0, false)
//
// 端口为 0 表示资源串没写端口（INSTR 形态），调用方按协议默认值补。
// **不做任何网络探测**：这是一个纯字符串解析函数，hub 打开 VNC 流时要用它
// 从配置里推出"该连哪台机器"。
func HostFromResource(resource string) (string, int, bool) {
	text := strings.TrimSpace(resource)
	if text == "" {
		return "", 0, false
	}
	sep := strings.Index(text, "::")
	if sep <= 0 {
		return "", 0, false
	}
	if !strings.HasPrefix(strings.ToUpper(strings.TrimSpace(text[:sep])), "TCPIP") {
		return "", 0, false
	}
	rest := text[sep+2:]
	host := ""
	// IPv6 用方括号包住：TCPIP0::[fe80::1%3]::INSTR。若不先认括号，
	// 按 "::" 切会把地址切成两半（地址内部的 "::" 是合法组成部分）。
	if strings.HasPrefix(rest, "[") {
		end := strings.Index(rest, "]")
		if end <= 0 {
			return "", 0, false
		}
		host = rest[1:end]
		rest = strings.TrimPrefix(rest[end+1:], "::")
	} else {
		end := strings.Index(rest, "::")
		if end <= 0 {
			return "", 0, false
		}
		host = strings.TrimSpace(rest[:end])
		rest = rest[end+2:]
	}
	if host == "" || strings.ContainsAny(host, " \t") {
		return "", 0, false
	}
	port := 0
	// 剩余形态：[[<port>::]SOCKET|INSTR]
	if idx := strings.Index(rest, "::"); idx > 0 {
		if n, err := strconv.Atoi(strings.TrimSpace(rest[:idx])); err == nil && n > 0 && n < 65536 {
			port = n
		}
	}
	return host, port, true
}
