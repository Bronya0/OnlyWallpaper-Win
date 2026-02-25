// Package power 监控系统电源状态和桌面可见性，实现智能节能暂停。
//
// 节能策略：
//  1. 锁屏检测：屏幕锁定时立即暂停（事件驱动，无延迟）
//  2. 全屏应用检测：当前台有全屏应用运行时（壁纸不可见），自动暂停视频播放
//  3. 电池供电检测：系统使用电池供电时，自动暂停视频播放以延长续航
//  4. 自动恢复：当上述条件不再满足时，自动恢复播放
//
// 使用的 Win32 API：
//   - WTSRegisterSessionNotification: 监听锁屏/解锁事件（wtsapi32.dll）
//   - GetSystemPowerStatus: 检测电池/交流电状态
//   - GetForegroundWindow + IsIconic / GetShellWindow / GetDesktopWindow: 检测全屏应用
//
// 锁屏检测采用事件驱动（消息-only 窗口 + WTS 会话通知），Win+L 按下后立即响应。
// 其他条件通过轮询检测，间隔默认 2 秒。
package power

import (
	"log"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"OnlyWallpaper-Win/internal/config"
)

var (
	user32   = syscall.NewLazyDLL("user32.dll")
	kernel32 = syscall.NewLazyDLL("kernel32.dll")
	wtsapi32 = syscall.NewLazyDLL("wtsapi32.dll")

	// 全屏 / 电池检测
	procGetForegroundWindow  = user32.NewProc("GetForegroundWindow")
	procGetShellWindow       = user32.NewProc("GetShellWindow")
	procGetDesktopWindow     = user32.NewProc("GetDesktopWindow")
	procIsIconic             = user32.NewProc("IsIconic")
	procIsZoomed             = user32.NewProc("IsZoomed")
	procIsWindowVisible      = user32.NewProc("IsWindowVisible")
	procEnumWindows          = user32.NewProc("EnumWindows")
	procGetClassNameW        = user32.NewProc("GetClassNameW")
	procGetSystemPowerStatus = kernel32.NewProc("GetSystemPowerStatus")

	// 锁屏事件驱动：消息-only 窗口 + WTS 会话通知
	procWTSRegisterSessionNotification   = wtsapi32.NewProc("WTSRegisterSessionNotification")
	procWTSUnRegisterSessionNotification = wtsapi32.NewProc("WTSUnRegisterSessionNotification")
	procRegisterClassExW                 = user32.NewProc("RegisterClassExW")
	procCreateWindowExW                  = user32.NewProc("CreateWindowExW")
	procDefWindowProcW                   = user32.NewProc("DefWindowProcW")
	procDestroyWindow                    = user32.NewProc("DestroyWindow")
	procGetMessageW                      = user32.NewProc("GetMessageW")
	procDispatchMessageW                 = user32.NewProc("DispatchMessageW")
	procPostMessageW                     = user32.NewProc("PostMessageW")
	procPostQuitMessage                  = user32.NewProc("PostQuitMessage")
	procGetModuleHandleW                 = kernel32.NewProc("GetModuleHandleW")
)

// Win32 常量
const (
	notifyForThisSession = 0            // WTSRegisterSessionNotification 只监听当前会话
	wmWtsSessionChange   = 0x02B1       // WM_WTSSESSION_CHANGE
	wtsSessionLock       = 0x7          // WTS_SESSION_LOCK
	wtsSessionUnlock     = 0x8          // WTS_SESSION_UNLOCK
	hwndMessage          = ^uintptr(2)  // HWND_MESSAGE = (HWND)(-3)，消息-only 父窗口
	wmAppStopListener    = 0x0400 + 100 // 自定义消息，用于退出消息泵
)

// wndClassExW 对应 Win32 WNDCLASSEXW（64 位，80 字节）
type wndClassExW struct {
	cbSize        uint32
	style         uint32
	lpfnWndProc   uintptr
	cbClsExtra    int32
	cbWndExtra    int32
	hInstance     uintptr
	hIcon         uintptr
	hCursor       uintptr
	hbrBackground uintptr
	lpszMenuName  uintptr
	lpszClassName uintptr
	hIconSm       uintptr
}

// winMsg 对应 Win32 MSG（64 位，48 字节）
type winMsg struct {
	hwnd    uintptr
	message uint32
	// Go 会在此处自动插入 4 字节对齐填充，与 Win32 布局一致
	wParam  uintptr
	lParam  uintptr
	time    uint32
	ptX     int32
	ptY     int32
	private uint32
}

// systemWindowClasses 是属于 Windows 系统的窗口类名（不视为遮挡壁纸的应用窗口）
var systemWindowClasses = map[string]bool{
	"Progman":                             true, // 桌面程序管理器
	"WorkerW":                             true, // 壁纸 WorkerW 层
	"Shell_TrayWnd":                       true, // 任务栏
	"Shell_SecondaryTrayWnd":              true, // 多显示器副任务栏
	"NotifyIconOverflowWindow":            true, // 系统托盘溢出窗口
	"Windows.UI.Core.CoreWindow":          true, // UWP 系统 UI 层
	"XamlExplorerHostIslandWindow":        true, // Windows 11 系统 UI
	"TopLevelWindowForOverflowXamlIsland": true, // 任务栏 Overflow
	"SHELLDLL_DefView":                    true, // 桌面图标容器
	"SysListView32":                       true, // 桌面图标列表
	"SystemTray_Main":                     true, // 系统托盘
	"TrayNotifyWnd":                       true, // 托盘通知窗口
	"MSTaskListWClass":                    true, // 任务栏按钮
	"TaskbandSizer":                       true, // 任务栏大小调整器
}

// systemPowerStatus 对应 Win32 SYSTEM_POWER_STATUS 结构体
type systemPowerStatus struct {
	ACLineStatus        byte // 0=电池, 1=交流电, 255=未知
	BatteryFlag         byte
	BatteryLifePercent  byte
	SystemStatusFlag    byte
	BatteryLifeTime     uint32
	BatteryFullLifeTime uint32
}

// PauseReason 暂停原因枚举
type PauseReason int

const (
	ReasonNone       PauseReason = iota // 无暂停
	ReasonFullscreen                    // 全屏应用遮挡
	ReasonBattery                       // 电池供电节能
	ReasonLockScreen                    // 屏幕已锁定
)

// String 返回暂停原因的中文描述
func (r PauseReason) String() string {
	switch r {
	case ReasonFullscreen:
		return "全屏应用遮挡"
	case ReasonBattery:
		return "电池供电节能"
	case ReasonLockScreen:
		return "屏幕已锁定"
	default:
		return ""
	}
}

// Monitor 电源状态和桌面可见性监控器。
// 锁屏通过 WTS 会话通知事件驱动（立即响应），其他条件通过周期轮询检测。
type Monitor struct {
	cfg           *config.Config
	onPause       func(PauseReason) // 需要暂停时的回调
	onResume      func()            // 需要恢复时的回调
	checkInterval time.Duration
	logger        *log.Logger

	mu          sync.Mutex
	paused      bool
	pauseReason PauseReason
	stopCh      chan struct{}

	// 锁屏检测（事件驱动）
	sessionLocked atomic.Bool // true = 屏幕已锁定
	msgHwnd       uintptr     // 消息-only 窗口句柄
	wndProcCb     uintptr     // WndProc 回调（防止被 GC 回收）
}

// NewMonitor 创建新的监控器实例。
//
//   - onPause: 当检测到需要暂停时调用（传入暂停原因）
//   - onResume: 当检测到可以恢复时调用
func NewMonitor(cfg *config.Config, logger *log.Logger, onPause func(PauseReason), onResume func()) *Monitor {
	return &Monitor{
		cfg:           cfg,
		onPause:       onPause,
		onResume:      onResume,
		checkInterval: 2 * time.Second, // 每 2 秒检查一次
		logger:        logger,
		stopCh:        make(chan struct{}),
	}
}

// Start 启动监控循环（非阻塞）。
// 同时启动 WTS 会话通知监听（锁屏立即响应）和轮询循环（全屏/电池检测）。
func (m *Monitor) Start() {
	go m.startSessionListener()
	go m.run()
}

// Stop 停止所有监控
func (m *Monitor) Stop() {
	select {
	case <-m.stopCh:
		// 已经停止
	default:
		close(m.stopCh)
	}
	// 通知消息泵退出
	m.mu.Lock()
	hwnd := m.msgHwnd
	m.mu.Unlock()
	if hwnd != 0 {
		procPostMessageW.Call(hwnd, wmAppStopListener, 0, 0)
	}
}

// IsPaused 返回当前是否处于智能暂停状态
func (m *Monitor) IsPaused() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.paused
}

// GetPauseReason 返回当前暂停的原因
func (m *Monitor) GetPauseReason() PauseReason {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.pauseReason
}

// run 监控主循环，定期检查系统状态
func (m *Monitor) run() {
	ticker := time.NewTicker(m.checkInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			m.check()
		case <-m.stopCh:
			return
		}
	}
}

// check 执行一次状态检查，必要时触发暂停或恢复回调
func (m *Monitor) check() {
	shouldPause, reason := m.shouldPause()

	m.mu.Lock()
	wasPaused := m.paused
	m.mu.Unlock()

	if shouldPause && !wasPaused {
		m.mu.Lock()
		m.paused = true
		m.pauseReason = reason
		m.mu.Unlock()
		m.onPause(reason)
	} else if !shouldPause && wasPaused {
		m.mu.Lock()
		m.paused = false
		m.pauseReason = ReasonNone
		m.mu.Unlock()
		if m.logger != nil {
			m.logger.Println("恢复条件满足（回到桌面或接通电源），恢复播放")
		}
		m.onResume()
	}
}

// shouldPause 综合判断是否应暂停播放
func (m *Monitor) shouldPause() (bool, PauseReason) {
	// 最优先：锁屏状态（由 WTS 事件驱动，无轮询延迟）
	if m.sessionLocked.Load() {
		return true, ReasonLockScreen
	}

	// 优先检查电池状态（更重要的节能策略）
	if m.cfg.AutoPauseBattery && isOnBattery() {
		return true, ReasonBattery
	}

	// 检查是否有全屏应用（壁纸不可见时无需播放）
	if m.cfg.AutoPauseFullscreen {
		pauseNeeded, className := isForegroundAppWindow()
		if m.logger != nil {
			if pauseNeeded {
				m.logger.Printf("[前台应用检测] 检测到应用窗口 (class=%s)，暂停播放\n", className)
			} else {
				m.logger.Printf("[前台应用检测] 桌面可见，无应用遮挡\n")
			}
		}
		if pauseNeeded {
			return true, ReasonFullscreen
		}
	}

	return false, ReasonNone
}

// startSessionListener 创建消息-only 窗口并注册 WTS 会话变更通知。
// 当系统锁屏（Win+L）时，WM_WTSSESSION_CHANGE 消息立即触发，
// 无需等待用户与解锁界面交互。
// 此函数在独立 goroutine 中运行，包含完整消息泵。
func (m *Monitor) startSessionListener() {
	className, _ := syscall.UTF16PtrFromString("OWSessionListener")

	// WndProc 回调：仅处理 WTS 会话变更和自定义退出消息
	wndProc := syscall.NewCallback(func(hwnd, message, wParam, lParam uintptr) uintptr {
		switch message {
		case wmWtsSessionChange:
			switch wParam {
			case wtsSessionLock:
				m.sessionLocked.Store(true)
				if m.logger != nil {
					m.logger.Println("[WTS] 屏幕已锁定，立即暂停")
				}
				m.check() // 立即触发暂停，无需等待下次轮询
			case wtsSessionUnlock:
				m.sessionLocked.Store(false)
				if m.logger != nil {
					m.logger.Println("[WTS] 屏幕已解锁，恢复检测")
				}
				m.check()
			}
		case wmAppStopListener:
			procPostQuitMessage.Call(0)
			return 0
		}
		r, _, _ := procDefWindowProcW.Call(hwnd, message, wParam, lParam)
		return r
	})
	// 保持引用，防止 GC 回收回调
	m.mu.Lock()
	m.wndProcCb = wndProc
	m.mu.Unlock()

	hInst, _, _ := procGetModuleHandleW.Call(0)
	wc := wndClassExW{
		cbSize:        uint32(unsafe.Sizeof(wndClassExW{})),
		lpfnWndProc:   wndProc,
		hInstance:     hInst,
		lpszClassName: uintptr(unsafe.Pointer(className)),
	}
	procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))

	hwnd, _, _ := procCreateWindowExW.Call(
		0,                                  // dwExStyle
		uintptr(unsafe.Pointer(className)), // lpClassName
		0,                                  // lpWindowName
		0,                                  // dwStyle
		0, 0, 0, 0,                         // x, y, w, h
		hwndMessage, // hWndParent = HWND_MESSAGE（不可见的消息-only 窗口）
		0, hInst, 0,
	)
	if hwnd == 0 {
		if m.logger != nil {
			m.logger.Println("警告: 创建会话监听窗口失败，锁屏检测不可用")
		}
		return
	}

	m.mu.Lock()
	m.msgHwnd = hwnd
	m.mu.Unlock()

	// 注册 WTS 会话变更通知（当前会话）
	ret, _, _ := procWTSRegisterSessionNotification.Call(hwnd, notifyForThisSession)
	if ret == 0 && m.logger != nil {
		m.logger.Println("警告: WTSRegisterSessionNotification 失败，锁屏检测不可用")
	}

	defer func() {
		procWTSUnRegisterSessionNotification.Call(hwnd)
		procDestroyWindow.Call(hwnd)
		m.mu.Lock()
		m.msgHwnd = 0
		m.mu.Unlock()
	}()

	// 消息泵：阻塞直到收到 WM_QUIT（由 wmAppStopListener 触发）
	var msg winMsg
	for {
		r, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0)
		if r == 0 || r == ^uintptr(0) { // 0=WM_QUIT，^0=error
			break
		}
		procDispatchMessageW.Call(uintptr(unsafe.Pointer(&msg)))
	}
}

// isOnBattery 调用 Win32 GetSystemPowerStatus 检测是否使用电池供电
func isOnBattery() bool {
	var status systemPowerStatus
	ret, _, _ := procGetSystemPowerStatus.Call(uintptr(unsafe.Pointer(&status)))
	if ret == 0 {
		return false // API 调用失败，保守地认为不在电池
	}
	// ACLineStatus: 0=电池, 1=交流电, 255=未知
	return status.ACLineStatus == 0
}

// getWindowClassName 获取窗口的类名
func getWindowClassName(hwnd uintptr) string {
	buf := make([]uint16, 256)
	ret, _, _ := procGetClassNameW.Call(hwnd, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	if ret == 0 {
		return ""
	}
	return syscall.UTF16ToString(buf)
}

// isForegroundAppWindow 检测是否有应用窗口遮挡桌面。
// 返回 (true, 类名) 表示有应用窗口遮挡，(false, "") 表示桌面可见。
//
// 两步检测策略：
//  1. 快速路径：前台窗口是非系统应用窗口且未最小化 → 直接暂停
//  2. 慢速路径：前台是系统窗口（如任务栏）时，遍历查找是否有最大化的应用
//     - 只检查最大化窗口（IsZoomed），避免将后台普通窗口误判为遮挡
//     - 这解决了"点击任务栏，后台应用仍最大化"导致误播放的问题
//     - 同时保证真正回到桌面时（所有应用未最大化），能正常播放
func isForegroundAppWindow() (bool, string) {
	foreground, _, _ := procGetForegroundWindow.Call()
	shellWindow, _, _ := procGetShellWindow.Call()
	desktopWindow, _, _ := procGetDesktopWindow.Call()

	// 快速路径：前台是真实的应用窗口
	if foreground != 0 && foreground != shellWindow && foreground != desktopWindow {
		className := getWindowClassName(foreground)
		if !systemWindowClasses[className] {
			isMinimized, _, _ := procIsIconic.Call(foreground)
			if isMinimized == 0 {
				return true, className
			}
		}
	}

	// 慢速路径：前台是系统窗口（任务栏等），检查是否有最大化的应用
	// 只有最大化的窗口才真正遮挡了桌面，普通的后台窗口不算
	var foundMaximized bool
	var maxClassName string

	cb := syscall.NewCallback(func(hwnd uintptr, lparam uintptr) uintptr {
		// 只关心可见且最大化的窗口
		isVisible, _, _ := procIsWindowVisible.Call(hwnd)
		if isVisible == 0 {
			return 1
		}
		isMaximized, _, _ := procIsZoomed.Call(hwnd)
		if isMaximized == 0 {
			return 1
		}

		// 排除桌面窗口
		if hwnd == shellWindow || hwnd == desktopWindow {
			return 1
		}

		// 排除系统窗口类
		windowClassName := getWindowClassName(hwnd)
		if systemWindowClasses[windowClassName] {
			return 1
		}

		foundMaximized = true
		maxClassName = windowClassName
		return 0 // 停止枚举
	})

	procEnumWindows.Call(cb, 0)
	return foundMaximized, maxClassName
}
