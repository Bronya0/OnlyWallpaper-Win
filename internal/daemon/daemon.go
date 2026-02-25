// Package daemon 实现 OnlyWallpaper 的后台守护进程。
//
// 守护进程是整个系统的核心，负责协调以下组件：
//   - 桌面窗口管理 (desktop)：创建和管理 WorkerW 窗口层
//   - 视频播放器 (player)：管理 mpv 子进程的生命周期
//   - IPC 服务器 (ipc)：接收并处理来自 CLI 的命令
//   - 电源监控 (power)：根据系统状态智能暂停/恢复播放
//
// 守护进程以后台模式运行（无控制台窗口），通过命名管道接收命令。
// 支持优雅退出：收到 stop 命令或系统信号时，依次清理所有资源。
//
// 生命周期：
//  1. 读取配置 → 初始化桌面窗口 → 创建播放器
//  2. 若配置中有视频路径则自动开始播放
//  3. 启动电源监控和 IPC 服务器
//  4. 等待退出信号（stop 命令 / SIGINT / SIGTERM）
//  5. 执行清理：关闭 IPC → 停止监控 → 停止播放器 → 隐藏桌面窗口
package daemon

import (
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"OnlyWallpaper-Win/internal/config"
	"OnlyWallpaper-Win/internal/desktop"
	"OnlyWallpaper-Win/internal/ipc"
	"OnlyWallpaper-Win/internal/player"
	"OnlyWallpaper-Win/internal/power"
)

// Run 启动守护进程主循环。此函数阻塞直到收到退出信号。
func Run() {
	// 初始化日志（输出到文件）
	logger := setupLogger()
	logger.Println("========== OnlyWallpaper 守护进程启动 ==========")

	// 加载配置
	cfg, err := config.Load()
	if err != nil {
		logger.Printf("警告: 加载配置失败，使用默认配置: %v\n", err)
	}

	// 查找/创建 WorkerW 窗口（桌面动态壁纸的渲染目标）
	workerW, err := desktop.FindWorkerW()
	if err != nil {
		logger.Fatalf("初始化桌面窗口失败: %v\n", err)
	}
	desktop.ShowWorkerW(workerW)
	logger.Printf("桌面窗口就绪: WorkerW=0x%X\n", workerW)

	// 创建视频播放器
	p := player.New(workerW, cfg)

	// 如果配置中有视频路径，自动开始播放（用于开机自启场景）
	if cfg.VideoPath != "" {
		logger.Printf("自动播放配置视频: %s\n", cfg.VideoPath)
		if err := p.Start(cfg.VideoPath); err != nil {
			logger.Printf("自动播放失败: %v\n", err)
		}
	}

	// 创建电源/可见性监控器（智能节能）
	powerMon := power.NewMonitor(cfg, logger,
		func(reason power.PauseReason) {
			logger.Printf("智能暂停: %s\n", reason)
			if err := p.Pause(); err != nil {
				logger.Printf("暂停播放失败: %v\n", err)
			}
			// 锁屏时额外隐藏 WorkerW，彻底消除锁屏界面上的播放框
			if reason == power.ReasonLockScreen {
				desktop.HideWorkerW(workerW)
			}
		},
		func() {
			// 确保锁屏解除后 WorkerW 重新可见（HideWorkerW 可能已隐藏它）
			desktop.ShowWorkerW(workerW)
			logger.Println("智能恢复播放")
			if err := p.Resume(); err != nil {
				logger.Printf("恢复播放失败: %v\n", err)
			}
		},
	)
	powerMon.Start()

	// 用于通知主 goroutine 退出的通道
	shutdownCh := make(chan struct{}, 1)

	// 创建 IPC 服务器，处理来自 CLI 的命令
	server, err := ipc.NewServer(func(req *ipc.Request) *ipc.Response {
		resp := handleRequest(req, p, cfg, powerMon, logger)

		// 收到 stop 命令后，延迟触发关机信号
		// 延迟是为了确保响应已发送给客户端
		if req.Command == "stop" && resp.Success {
			go func() {
				time.Sleep(150 * time.Millisecond)
				select {
				case shutdownCh <- struct{}{}:
				default:
				}
			}()
		}
		return resp
	})
	if err != nil {
		logger.Fatalf("创建 IPC 服务器失败: %v\n", err)
	}

	// 注册系统信号处理（CTRL+C / SIGTERM）
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)

	// 在后台运行 IPC 服务器
	go server.Serve()

	logger.Println("守护进程就绪，等待命令...")

	// 阻塞等待退出信号
	select {
	case sig := <-sigCh:
		logger.Printf("收到系统信号 %v，正在退出...\n", sig)
	case <-shutdownCh:
		logger.Println("收到 stop 命令，正在退出...")
	}

	// 有序清理所有资源
	cleanup(p, powerMon, server, workerW, logger)
}

// handleRequest 分发并处理来自 CLI 的 IPC 请求
func handleRequest(req *ipc.Request, p *player.Player, cfg *config.Config,
	powerMon *power.Monitor, logger *log.Logger) *ipc.Response {

	switch req.Command {
	case "start":
		return handleStart(req, p, cfg, logger)
	case "stop":
		return handleStop(p, logger)
	case "status":
		return handleStatus(p, powerMon)
	default:
		return &ipc.Response{
			Success: false,
			Message: fmt.Sprintf("未知命令: %s", req.Command),
		}
	}
}

// handleStart 处理 start 命令：启动或切换视频播放
func handleStart(req *ipc.Request, p *player.Player, cfg *config.Config,
	logger *log.Logger) *ipc.Response {

	videoPath := req.VideoPath
	if videoPath == "" {
		videoPath = cfg.VideoPath
	}
	if videoPath == "" {
		return &ipc.Response{
			Success: false,
			Message: "未指定视频文件或目录路径",
		}
	}

	// 安全校验：确保路径为绝对路径且存在，防止 IPC 请求传入非法路径
	absPath, err := filepath.Abs(videoPath)
	if err != nil {
		return &ipc.Response{
			Success: false,
			Message: fmt.Sprintf("无效路径: %v", err),
		}
	}
	if _, err := os.Stat(absPath); err != nil {
		return &ipc.Response{
			Success: false,
			Message: fmt.Sprintf("路径不存在: %s", absPath),
		}
	}
	videoPath = absPath

	// 如果已经在播放相同的源，直接返回成功
	if p.GetState() == player.StatePlaying && p.GetSourcePath() == videoPath {
		return &ipc.Response{
			Success: true,
			Message: fmt.Sprintf("已在播放: %s", videoPath),
		}
	}

	// 更新配置中的视频路径
	cfg.VideoPath = videoPath
	if err := config.Save(cfg); err != nil {
		logger.Printf("保存配置失败: %v\n", err)
	}

	// 启动播放（Start 内部会自动停止当前播放）
	if err := p.Start(videoPath); err != nil {
		return &ipc.Response{
			Success: false,
			Message: fmt.Sprintf("启动播放失败: %v", err),
		}
	}

	msg := fmt.Sprintf("正在播放: %s", videoPath)
	if p.IsDirectoryMode() {
		msg += fmt.Sprintf(" (%d 个视频)", p.GetVideoCount())
	}
	logger.Printf("开始播放: %s\n", videoPath)
	return &ipc.Response{
		Success: true,
		Message: msg,
	}
}

// handleStop 处理 stop 命令：停止视频播放
func handleStop(p *player.Player, logger *log.Logger) *ipc.Response {
	logger.Println("收到停止命令，停止播放")
	p.Stop()
	return &ipc.Response{
		Success: true,
		Message: "动态壁纸已停止",
	}
}

// handleStatus 处理 status 命令：返回当前运行状态
func handleStatus(p *player.Player, powerMon *power.Monitor) *ipc.Response {
	state := p.GetState()
	sourcePath := p.GetSourcePath()
	autoPaused := powerMon.IsPaused()
	pauseReason := powerMon.GetPauseReason()

	msg := fmt.Sprintf("状态: %s", state)
	if sourcePath != "" {
		if p.IsDirectoryMode() {
			msg += fmt.Sprintf("\n目录: %s (%d 个视频)", sourcePath, p.GetVideoCount())
		} else {
			msg += fmt.Sprintf("\n视频: %s", sourcePath)
		}
	}
	if autoPaused {
		msg += fmt.Sprintf("\n智能暂停: %s", pauseReason)
	}

	return &ipc.Response{
		Success:    true,
		Message:    msg,
		State:      state.String(),
		VideoPath:  sourcePath,
		AutoPaused: autoPaused,
	}
}

// cleanup 按照依赖逆序清理所有资源
func cleanup(p *player.Player, powerMon *power.Monitor, server *ipc.Server,
	workerW uintptr, logger *log.Logger) {

	logger.Println("正在清理资源...")

	// 1. 关闭 IPC 服务器（停止接受新命令）
	if err := server.Close(); err != nil {
		logger.Printf("关闭 IPC 服务器: %v\n", err)
	}

	// 2. 停止电源监控
	powerMon.Stop()

	// 3. 停止视频播放（幂等操作）
	p.Stop()

	// 4. 隐藏桌面窗口，恢复静态壁纸
	desktop.HideWorkerW(workerW)

	logger.Println("守护进程已退出")
}

// setupLogger 初始化日志输出到文件
// 日志文件超过 10MB 时自动截断，避免无限增长。
func setupLogger() *log.Logger {
	logPath, err := config.LogFilePath()
	if err != nil {
		return log.New(os.Stderr, "[OnlyWallpaper] ", log.LstdFlags)
	}

	// 确保日志目录存在
	dir, _ := config.Dir()
	os.MkdirAll(dir, 0755)

	// 日志超过 10MB 时截断（保留最新内容）
	const maxLogSize = 10 * 1024 * 1024
	if info, err := os.Stat(logPath); err == nil && info.Size() > maxLogSize {
		os.Remove(logPath)
	}

	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		return log.New(os.Stderr, "[OnlyWallpaper] ", log.LstdFlags)
	}

	return log.New(logFile, "[OnlyWallpaper] ", log.LstdFlags)
}
