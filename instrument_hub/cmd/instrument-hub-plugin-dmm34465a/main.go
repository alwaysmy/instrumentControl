// instrument-hub-plugin-dmm34465a 是 Keysight 34465A 的插件进程。
package main

import (
	"fmt"
	"os"

	"github.com/alwaysmy/instrumentHub/internal/instruments"
	"github.com/alwaysmy/instrumentHub/internal/plugin"
)

func main() {
	if err := plugin.ServeWorker(os.Stdin, os.Stdout, instruments.NewDMM34465A); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
