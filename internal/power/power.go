// Package power 监控系统电源状态和桌面可见性，实现智能节能暂停。
//
// 节能策略：
//  1. 全屏应用检测：当前台有全屏应用运行时（壁纸不可见），自动暂停视频播放
//  2. 电池供电检测：系统使用电池供电时，自动暂停视频播放以延长续航
//  3. 自动恢复：当上述条件不再满足时，自动恢复播放
//
// 使用的 Win32 API：
//   - GetSystemPowerStatus: 检测电池/交流电状态
//   - GetForegroundWindow + GetWindowRect + GetMonitorInfo: 检测全屏应用
//   - IsIconic / GetShellWindow / GetDesktopWindow: 排除特殊窗口
//
// 监控间隔默认为 2 秒，既能及时响应状态变化，又不会过度消耗 CPU。
package power

import (
	"log"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"OnlyWallpaper-Win/internal/config"
)

var (
	user32   = syscall.NewLazyDLL("user32.dll")
	kernel32 = syscall.NewLazyDLL("kernel32.dll")

	procGetForegroundWindow  = user32.NewProc("GetForegroundWindow")
	procGetShellWindow       = user32.NewProc("GetShellWindow")
	procGetDesktopWindow     = user32.NewProc("GetDesktopWindow")
	procIsIconic             = user32.NewProc("IsIconic")
	procGetClassNameW        = user32.NewProc("GetClassNameW")
	procGetSystemPowerStatus = kernel32.NewProc("GetSystemPowerStatus")
)

// systemWindowClasses 是属于 Windows 系统的窗口类名（不视为遮挡壁纸的应用窗口）
var systemWindowClasses = map[string]bool{
	"Progman":                    true, // 桌面程序管理器
	"WorkerW":                    true, // 壁纸 WorkerW 层
	"Shell_TrayWnd":              true, // 任务栏
	"Shell_SecondaryTrayWnd":     true, // 多显示器副任务栏
	"NotifyIconOverflowWindow":   true, // 系统托盘溢出窗口
	"Windows.UI.Core.CoreWindow": true, // UWP 系统 UI 层
	"XamlExplorerHostIslandWindow": true, // Windows 11 系统 UI
	"TopLevelWindowForOverflowXamlIsland": true, // 任务栏 Overflow
}

// systemPowerStatus 对应 Win32 SYSTEM_POWER_STATUS 结构体
type systemPowerStatus struct {
	ACLineStatus        byte   // 0=电池, 1=交流电, 255=未知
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
)

// String 返回暂停原因的中文描述
func (r PauseReason) String() string {
	switch r {
	case ReasonFullscreen:
		return "全屏应用遮挡"
	case ReasonBattery:
		return "电池供电节能"
	default:
		return ""
	}
}

// Monitor 电源状态和桌面可见性监控器。
// 周期性检查系统状态，在需要时触发回调函数。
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

// Start 启动监控循环（非阻塞，在新 goroutine 中运行）
func (m *Monitor) Start() {
	go m.run()
}

// Stop 停止监控循环
func (m *Monitor) Stop() {
	select {
	case <-m.stopCh:
		// 已经停止
	default:
		close(m.stopCh)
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
	// 优先检查电池状态（更重要的节能策略）
	if m.cfg.AutoPauseBattery && isOnBattery() {
		return true, ReasonBattery
	}

	// 检查是否有全屏应用（壁纸不可见时无需播放）
	if m.cfg.AutoPauseFullscreen {
		pauseNeeded, className := isForegroundAppWindow()
		if pauseNeeded {
			if m.logger != nil {
				m.logger.Printf("前台应用窗口 (class=%s)，暂停播放\n", className)
			}
			return true, ReasonFullscreen
		}
	}

	return false, ReasonNone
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

// isForegroundAppWindow 检测前台是否有应用窗口（不是桌面）。
// 返回 (true, 类名) 表示有应用窗口需要暂停，(false, "") 表示在桌面可以播放。
//
// 判断逻辑：
//  1. 获取前台窗口
//  2. 如果没有前台窗口（句柄为 0）→ 桌面可见
//  3. 排除已知系统窗口类名（桌面、任务栏等）→ 桌面可见
//  4. 排除最小化窗口 → 桌面可见
//  5. 其余情况（有普通应用窗口在前台）→ 桌面不可见，暂停
func isForegroundAppWindow() (bool, string) {
	// 获取当前前台窗口句柄
	foreground, _, _ := procGetForegroundWindow.Call()
	if foreground == 0 {
		// 没有前台窗口，桌面可见
		return false, ""
	}

	// 排除桌面窗口句柄
	shellWindow, _, _ := procGetShellWindow.Call()
	desktopWindow, _, _ := procGetDesktopWindow.Call()
	if foreground == shellWindow || foreground == desktopWindow {
		return false, ""
	}

	// 排除已知系统窗口类名（任务栏、WorkerW 等）
	className := getWindowClassName(foreground)
	if systemWindowClasses[className] {
		return false, ""
	}

	// 排除最小化窗口（不遮挡桌面）
	isMinimized, _, _ := procIsIconic.Call(foreground)
	if isMinimized != 0 {
		return false, ""
	}

	// 前台是真实的应用窗口，暂停播放
	return true, className
}
