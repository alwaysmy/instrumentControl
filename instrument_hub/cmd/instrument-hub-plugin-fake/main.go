// instrument-hub-plugin-fake 是演示/回归用的插件进程。
//
// 它证明插件契约的最小闭环：宿主读 plugin.json → 起这个 exe → stdio JSON-RPC
// initialize（带实例 transport/options）→ read_state / execute。
package main

import (
	"fmt"
	"os"

	"github.com/alwaysmy/instrumentHub/internal/plugin"
)

func main() {
	err := plugin.ServeWorker(os.Stdin, os.Stdout, func(cfg plugin.WorkerConfig) (plugin.Runtime, error) {
		return plugin.NewFakePSU(), nil
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
