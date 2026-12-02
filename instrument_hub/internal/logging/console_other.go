//go:build !windows

package logging

import (
	"errors"
	"os"
)

// HasConsole 在非 Windows 平台上按"stdout 是不是终端"近似判断（桌面/托盘
// 形态只支持 Windows，这里只为保证代码可编译）。
func HasConsole() bool {
	fi, err := os.Stderr.Stat()
	if err != nil {
		return false
	}
	return fi.Mode()&os.ModeCharDevice != 0
}

// EnsureConsole 在非 Windows 平台上不做任何事（桌面形态只支持 Windows）。
func EnsureConsole() (bool, error) {
	return HasConsole(), errors.New("AllocConsole is only supported on Windows")
}

func setStdHandles(*os.File) {}
