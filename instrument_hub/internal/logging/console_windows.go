//go:build windows

package logging

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/windows"
)

// AllocConsole / GetConsoleWindow 在 golang.org/x/sys/windows v0.49.0 里还没有
// 封装，这里用它的 LazyDLL 机制按需解析（不引入任何新依赖）。
var (
	kernel32             = windows.NewLazySystemDLL("kernel32.dll")
	procAllocConsole     = kernel32.NewProc("AllocConsole")
	procGetConsoleWindow = kernel32.NewProc("GetConsoleWindow")
)

// HasConsole 报告本进程当前是否有一个可用的控制台。
//
// 判据是"标准错误/标准输出的句柄能取到控制台模式"，而不是看子系统类型：
// 控制台子系统的程序在 `start /b`、重定向或父进程没有控制台时同样没有控制台；
// windowsgui 的程序在 `--console` 分配之后则有。
func HasConsole() bool {
	for _, std := range []uint32{windows.STD_ERROR_HANDLE, windows.STD_OUTPUT_HANDLE} {
		h, err := windows.GetStdHandle(std)
		if err != nil || h == 0 || h == windows.InvalidHandle {
			continue
		}
		var mode uint32
		if err := windows.GetConsoleMode(h, &mode); err == nil {
			return true
		}
	}
	return false
}

// ConsoleWindow 返回控制台窗口句柄（没有控制台时为 0）。
func ConsoleWindow() uintptr {
	if err := procGetConsoleWindow.Find(); err != nil {
		return 0
	}
	h, _, _ := procGetConsoleWindow.Call()
	return h
}

// EnsureConsole 保证进程有一个控制台；没有就 AllocConsole 开一个，并把
// os.Stdout / os.Stderr 指到它（windowsgui 构建里这两个变量初始化时是无效句柄）。
//
// 返回值 ok=false 表示"控制台没能建立"，调用方应退回只写日志文件。
func EnsureConsole() (bool, error) {
	if HasConsole() {
		return true, nil
	}
	if err := procAllocConsole.Find(); err != nil {
		return false, err
	}
	r1, _, callErr := procAllocConsole.Call()
	if r1 == 0 {
		if callErr != nil && !errors.Is(callErr, windows.ERROR_SUCCESS) {
			return false, fmt.Errorf("AllocConsole: %w", callErr)
		}
		return false, errors.New("AllocConsole failed")
	}
	h, err := windows.GetStdHandle(windows.STD_OUTPUT_HANDLE)
	if err != nil || h == 0 || h == windows.InvalidHandle {
		// 控制台有了但句柄拿不到：不要把握手失败变成"写到垃圾句柄"。
		return true, nil
	}
	f := os.NewFile(uintptr(h), "CONOUT$")
	if f != nil {
		os.Stdout, os.Stderr = f, f
	}
	return true, nil
}

// setStdHandles 让 C 运行时/子进程看到的 stdout/stderr 也指向日志管道。
func setStdHandles(f *os.File) {
	if f == nil {
		return
	}
	h := windows.Handle(f.Fd())
	_ = windows.SetStdHandle(windows.STD_OUTPUT_HANDLE, h)
	_ = windows.SetStdHandle(windows.STD_ERROR_HANDLE, h)
}
