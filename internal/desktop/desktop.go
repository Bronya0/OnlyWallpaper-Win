// Package desktop 管理 Windows 桌面窗口层级，用于在桌面图标下方嵌入视频播放器。
//
// 工作原理：
//
//	Windows 桌面由 Progman 窗口管理。通过向 Progman 发送未文档化的消息 0x052C，
//	系统会创建一个额外的 WorkerW 窗口，位于桌面图标层 (SHELLDLL_DefView) 下方。
//	将 mpv 视频播放器嵌入到这个 WorkerW 窗口中，视频便会出现在桌面图标后面，
//	从而形成动态壁纸效果。
//
// 窗口层级（从后到前）：
//
//	Progman（静态壁纸）→ WorkerW（动态视频）→ WorkerW + SHELLDLL_DefView（桌面图标）
//
// 兼容性：
//
//	已在 Windows 10 和 Windows 11 上验证。
package desktop

import (
	"fmt"
	"syscall"
	"unsafe"
)

var (
	user32 = syscall.NewLazyDLL("user32.dll")

	procFindWindowW         = user32.NewProc("FindWindowW")
	procFindWindowExW       = user32.NewProc("FindWindowExW")
	procEnumWindows         = user32.NewProc("EnumWindows")
	procSendMessageTimeoutW = user32.NewProc("SendMessageTimeoutW")
	procShowWindow          = user32.NewProc("ShowWindow")
)

const (
	smtoNormal = 0x0000
	swShow     = 5
	swHide     = 0
)

// FindWorkerW 查找并返回可用于嵌入视频的 WorkerW 窗口句柄。
//
// 步骤：
//  1. 查找 Progman 窗口
//  2. 向 Progman 发送 0x052C 消息，触发 WorkerW 层的创建
//  3. 枚举所有顶层窗口，找到包含 SHELLDLL_DefView 的 WorkerW
//  4. 获取其后方的 WorkerW 窗口（即嵌入视频的目标窗口）
//
// 返回值为 WorkerW 的窗口句柄 (HWND)，可传给 mpv 的 --wid 参数。
func FindWorkerW() (uintptr, error) {
	// 第一步：查找 Progman 窗口
	progmanClass, err := syscall.UTF16PtrFromString("Progman")
	if err != nil {
		return 0, fmt.Errorf("编码窗口类名失败: %w", err)
	}

	progman, _, _ := procFindWindowW.Call(
		uintptr(unsafe.Pointer(progmanClass)),
		0,
	)
	if progman == 0 {
		return 0, fmt.Errorf("未找到 Progman 窗口，请确认 Windows 版本为 10 或 11")
	}

	// 第二步：向 Progman 发送 0x052C 消息
	// 这个未文档化的消息会让系统在桌面图标层下方创建一个 WorkerW 窗口层。
	// wParam=0xD, lParam=0x1 是已知可工作的参数组合。
	var result uintptr
	procSendMessageTimeoutW.Call(
		progman,
		0x052C,     // 未文档化消息
		0xD,        // wParam
		0x1,        // lParam
		smtoNormal, // fuFlags
		1000,       // uTimeout (毫秒)
		uintptr(unsafe.Pointer(&result)),
	)

	// 第三步：枚举所有顶层窗口，定位目标 WorkerW
	var targetWorkerW uintptr

	shellViewClass, _ := syscall.UTF16PtrFromString("SHELLDLL_DefView")
	workerWClass, _ := syscall.UTF16PtrFromString("WorkerW")

	// 回调函数：对每个顶层窗口检查是否包含 SHELLDLL_DefView 子窗口
	cb := syscall.NewCallback(func(hwnd uintptr, lparam uintptr) uintptr {
		// 检查此窗口是否包含 SHELLDLL_DefView 子窗口
		shellView, _, _ := procFindWindowExW.Call(
			hwnd, 0,
			uintptr(unsafe.Pointer(shellViewClass)),
			0,
		)
		if shellView != 0 {
			// 找到了包含桌面图标的 WorkerW 窗口。
			// 目标 WorkerW 是 Z 序中紧随其后的下一个 WorkerW 窗口。
			// FindWindowEx(NULL, hwnd, "WorkerW", NULL) 可找到它。
			w, _, _ := procFindWindowExW.Call(
				0,    // 父窗口 = 桌面（所有顶层窗口）
				hwnd, // hwndChildAfter = 当前 WorkerW
				uintptr(unsafe.Pointer(workerWClass)),
				0,
			)
			if w != 0 {
				targetWorkerW = w
			}
		}
		return 1 // 返回 TRUE 继续枚举
	})

	procEnumWindows.Call(cb, 0)

	if targetWorkerW == 0 {
		return 0, fmt.Errorf("未找到可用的 WorkerW 窗口，请确认 Windows 版本为 10 或 11")
	}

	return targetWorkerW, nil
}

// ShowWorkerW 显示 WorkerW 窗口，使嵌入其中的动态壁纸可见。
func ShowWorkerW(hwnd uintptr) {
	procShowWindow.Call(hwnd, swShow)
}

// HideWorkerW 隐藏 WorkerW 窗口，恢复静态桌面壁纸。
func HideWorkerW(hwnd uintptr) {
	procShowWindow.Call(hwnd, swHide)
}
