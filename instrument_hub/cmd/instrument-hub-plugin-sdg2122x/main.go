// instrument-hub-plugin-sdg2122x 是 Siglent SDG2122X 信号源的插件进程。
package main

import (
	"fmt"
	"os"

	"github.com/alwaysmy/instrumentHub/internal/instruments"
	"github.com/alwaysmy/instrumentHub/internal/plugin"
)

func main() {
	if err := plugin.ServeWorker(os.Stdin, os.Stdout, instruments.NewSDG2122X); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
