// instrument-hub-plugin-sds824xhd 是 Siglent SDS824X HD 示波器的插件进程。
package main

import (
	"fmt"
	"os"

	"github.com/alwaysmy/instrumentHub/internal/instruments"
	"github.com/alwaysmy/instrumentHub/internal/plugin"
)

func main() {
	if err := plugin.ServeWorker(os.Stdin, os.Stdout, instruments.NewSDS824XHD); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
