// instrument-hub-plugin-hp3458a 是 HP/Keysight 3458A 八位半万用表的插件进程。
//
// 3458A 不是 SCPI 表，且本机只能走 GPIB，所以必须经原生 visa-helper（Keysight VISA
// 核心 + ioGPIB 预加载）。helper 路径可用 transport.helper_path 显式指定。
package main

import (
	"fmt"
	"os"

	"github.com/alwaysmy/instrumentHub/internal/instruments"
	"github.com/alwaysmy/instrumentHub/internal/plugin"
)

func main() {
	if err := plugin.ServeWorker(os.Stdin, os.Stdout, instruments.NewHP3458A); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
