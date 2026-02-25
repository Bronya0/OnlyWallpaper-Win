// Package player 管理 mpv 视频播放器子进程的生命周期和 IPC 控制。
//
// 使用 mpv 作为视频播放后端，具有以下优势：
//   - 通过 --wid 参数将视频嵌入任意 Windows 窗口 (WorkerW)
//   - 通过 --hwdec=auto 启用硬件解码 (DXVA2/D3D11VA)，大幅降低 CPU 和功耗
//   - 通过 --no-audio 在关闭声音时跳过音频解码，进一步节省资源
//   - 通过 JSON IPC 命名管道实现运行时控制（暂停/恢复/退出）
//   - 通过 --loop-file=inf 或 --loop-playlist=inf 实现无缝循环播放
//   - 通过 --keepaspect=yes 和 --panscan=0 保持视频原始宽高比
//
// 支持两种播放模式：
//   - 单文件模式：指定视频文件，使用 --loop-file=inf 单文件循环
//   - 目录模式：指定目录，按文件名顺序播放其中所有视频，使用 --loop-playlist=inf 列表循环
//
// 线程安全：所有公开方法均可安全地从多个 goroutine 并发调用。
package player

import (
	"bufio"
	"encoding/json"
	"fmt"
	"math/rand"
	"net"
	"os"
	"os/exec"
	"sync"
	"time"

	"OnlyWallpaper-Win/internal/config"
	"OnlyWallpaper-Win/internal/playlist"

	"github.com/Microsoft/go-winio"
)

// State 表示播放器的运行状态
type State int

const (
	StateStopped State = iota // 已停止（无 mpv 进程）
	StatePlaying              // 播放中
	StatePaused               // 已暂停（通过 IPC 暂停）
)

// String 返回状态的中文描述
func (s State) String() string {
	switch s {
	case StateStopped:
		return "已停止"
	case StatePlaying:
		return "播放中"
	case StatePaused:
		return "已暂停"
	default:
		return "未知"
	}
}

// Player 管理 mpv 子进程的生命周期和通信。
// 零值不可用，请使用 New() 创建实例。
type Player struct {
	mu         sync.Mutex
	cmd        *exec.Cmd    // mpv 子进程
	mpvConn    net.Conn     // 与 mpv IPC 命名管道的连接
	state      State
	sourcePath string       // 用户指定的源路径（文件或目录）
	videos     []string     // 实际播放的视频文件列表
	isDir      bool         // 是否为目录模式
	workerW    uintptr      // 视频嵌入的 WorkerW 窗口句柄
	cfg        *config.Config
	done       chan struct{} // mpv 进程退出时关闭
}

// New 创建播放器实例。
//   - workerW: 视频嵌入的 WorkerW 窗口句柄
//   - cfg: 应用配置（控制硬件解码、音频等）
func New(workerW uintptr, cfg *config.Config) *Player {
	return &Player{
		state:   StateStopped,
		workerW: workerW,
		cfg:     cfg,
		done:    make(chan struct{}),
	}
}

// Start 启动 mpv 播放指定的视频文件或目录。
// 如果已有视频在播放，会先停止再启动新视频。
//
// sourcePath 可以是：
//   - 单个视频文件路径 → 单文件循环播放
//   - 包含视频文件的目录 → 按文件名顺序播放，列表循环
//
// mpv 启动参数说明：
//
//	--wid=<HWND>              将视频渲染嵌入到 WorkerW 窗口
//	--hwdec=auto              自动选择最佳硬件解码器
//	--loop-file=inf           单文件循环播放
//	--loop-playlist=inf       播放列表循环（目录模式）
//	--keepaspect=yes          保持视频原始宽高比（默认）
//	--panscan=0               不拉伸视频，保留黑边/白边
//	--no-osc/--no-osd-bar     隐藏播放控件和进度条
//	--no-audio                关闭声音时完全跳过音频解码（节省资源）
//	--input-ipc-server        启用 JSON IPC 命名管道，支持运行时控制
func (p *Player) Start(sourcePath string) error {
	// 停止当前播放（如果有），不持有锁以避免死锁
	p.Stop()

	p.mu.Lock()
	defer p.mu.Unlock()

	// 解析路径：单文件 or 目录中的视频列表
	videos, err := playlist.Resolve(sourcePath)
	if err != nil {
		return err
	}

	isDir := playlist.IsDir(sourcePath)

	// 检查 mpv 是否在 PATH 中
	mpvPath, err := exec.LookPath("mpv")
	if err != nil {
		return fmt.Errorf("未找到 mpv，请安装后确保其在系统 PATH 中\n下载: https://mpv.io/installation/")
	}

	// 构建 mpv 启动参数
	args := []string{
		fmt.Sprintf("--wid=%d", p.workerW),
		fmt.Sprintf("--hwdec=%s", p.cfg.HWDec),
		"--no-osc",
		"--no-osd-bar",
		"--no-input-default-bindings",
		"--input-media-keys=no", // 禁用 Windows 媒体传输控件 (SMTC)，防止锁屏界面显示播放栏
		"--cursor-autohide=always",
		"--keepaspect=yes",
		"--panscan=0",
		fmt.Sprintf("--input-ipc-server=%s", config.MpvPipeName),
	}

	// 随机打乱视频顺序（目录模式 + shuffle 开启时）
	if isDir && p.cfg.Shuffle && len(videos) > 1 {
		rand.Shuffle(len(videos), func(i, j int) {
			videos[i], videos[j] = videos[j], videos[i]
		})
	}

	// 循环模式：单文件用 loop-file，多文件用 loop-playlist
	if len(videos) == 1 {
		args = append(args, "--loop-file=inf")
	} else {
		args = append(args, "--loop-playlist=inf")
	}

	// 音频控制：EnableAudio=false 时完全跳过音频解码以节省 CPU 和内存
	if !p.cfg.EnableAudio {
		args = append(args, "--no-audio")
	} else {
		args = append(args, fmt.Sprintf("--volume=%d", p.cfg.Volume))
	}

	// 添加视频文件
	// 当文件数很多（>100）时，直接传递文件路径会超出 Windows 命令行长度限制（32KB）
	// 此时生成 .m3u 播放列表文件供 mpv 加载
	const PathCountThreshold = 100
	if len(videos) > PathCountThreshold {
		playlistPath, err := playlist.GeneratePlaylistFile(videos)
		if err != nil {
			return fmt.Errorf("生成播放列表文件失败: %w", err)
		}
		args = append(args, playlistPath)
		fmt.Println("已生成播放列表文件（文件数过多，避免命令行长度限制）")
	} else {
		args = append(args, videos...)
	}

	// 启动 mpv 子进程
	p.cmd = exec.Command(mpvPath, args...)
	p.cmd.Stdout = nil // 不捕获输出
	p.cmd.Stderr = nil

	if err := p.cmd.Start(); err != nil {
		return fmt.Errorf("启动 mpv 失败: %w", err)
	}

	p.sourcePath = sourcePath
	p.videos = videos
	p.isDir = isDir
	p.state = StatePlaying
	p.done = make(chan struct{})

	// 后台监控 mpv 进程退出
	go p.waitForExit()

	// 连接 mpv IPC 管道（mpv 初始化需要时间，使用重试机制）
	if err := p.connectIPC(); err != nil {
		// IPC 连接失败不影响视频播放，仅暂停/恢复功能不可用
		fmt.Fprintf(os.Stderr, "警告: mpv IPC 连接失败: %v（暂停/恢复功能不可用）\n", err)
	}

	return nil
}

// Stop 停止 mpv 播放。先尝试通过 IPC 优雅退出，超时后强制终止。
// 此方法是幂等的，多次调用安全。
func (p *Player) Stop() {
	p.mu.Lock()
	if p.state == StateStopped {
		p.mu.Unlock()
		return
	}

	// 尝试通过 IPC 发送退出命令（优雅退出）
	if p.mpvConn != nil {
		p.sendIPCCommand([]interface{}{"quit"})
		p.mpvConn.Close()
		p.mpvConn = nil
	}

	cmd := p.cmd
	done := p.done
	p.mu.Unlock()

	// 在不持有锁的情况下等待 mpv 退出（防止与 waitForExit 死锁）
	if cmd != nil && cmd.Process != nil {
		select {
		case <-done:
			// mpv 正常退出
		case <-time.After(3 * time.Second):
			// 超时，强制终止
			cmd.Process.Kill()
			<-done // 等待 waitForExit 完成
		}
	}

	p.mu.Lock()
	p.state = StateStopped
	p.sourcePath = ""
	p.videos = nil
	p.isDir = false
	p.mu.Unlock()
}

// Pause 暂停视频播放。通过 mpv IPC 发送 pause 属性变更。
// 如果 IPC 连接失败，会尝试重新连接再发送命令。
func (p *Player) Pause() error {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.state == StateStopped {
		return nil // 视频已停止，无法暂停
	}

	// 如果 IPC 连接丢失，尝试重新连接
	if p.mpvConn == nil && (p.state == StatePaused || p.state == StatePlaying) {
		// 尝试重新连接（非阻塞，使用快速超时）
		err := p.connectIPCUnlocked()
		if err != nil {
			// 重新连接失败，返回错误
			return fmt.Errorf("暂停播放失败 (IPC 无法连接): %w", err)
		}
	}

	if err := p.sendIPCCommand([]interface{}{"set_property", "pause", true}); err != nil {
		return fmt.Errorf("暂停失败: %w", err)
	}
	p.state = StatePaused
	return nil
}

// Resume 恢复视频播放。
// 如果 IPC 连接失败，会尝试重新连接再发送命令。
func (p *Player) Resume() error {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.state == StateStopped {
		return nil // 视频已停止，无法恢复
	}

	// 如果 IPC 连接丢失，尝试重新连接
	if p.mpvConn == nil && (p.state == StatePaused || p.state == StatePlaying) {
		// 尝试重新连接（非阻塞，使用快速超时）
		err := p.connectIPCUnlocked()
		if err != nil {
			// 重新连接失败，返回错误
			return fmt.Errorf("恢复播放失败 (IPC 无法连接): %w", err)
		}
	}

	if err := p.sendIPCCommand([]interface{}{"set_property", "pause", false}); err != nil {
		return fmt.Errorf("恢复播放失败: %w", err)
	}
	p.state = StatePlaying
	return nil
}

// GetState 返回播放器的当前状态。
// 如果 mpv 意外退出，会自动将状态更新为 StateStopped。
func (p *Player) GetState() State {
	p.mu.Lock()
	defer p.mu.Unlock()

	// 惰性检测 mpv 意外退出：尝试非阻塞地读取 done 通道
	if p.state == StatePlaying || p.state == StatePaused {
		select {
		case <-p.done:
			p.state = StateStopped
			p.sourcePath = ""
			p.videos = nil
		default:
			// mpv 仍在运行
		}
	}

	return p.state
}

// GetSourcePath 返回用户指定的源路径（文件或目录）。
func (p *Player) GetSourcePath() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.sourcePath
}

// GetVideoCount 返回当前播放列表中的视频数量。
func (p *Player) GetVideoCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.videos)
}

// IsDirectoryMode 返回当前是否为目录播放模式。
func (p *Player) IsDirectoryMode() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.isDir
}

// Done 返回一个通道，当 mpv 进程退出时该通道会被关闭。
func (p *Player) Done() <-chan struct{} {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.done
}

// waitForExit 等待 mpv 子进程退出，然后关闭 done 通道发出信号。
// 在 Start 中以独立 goroutine 启动。
func (p *Player) waitForExit() {
	if p.cmd != nil {
		p.cmd.Wait()
	}
	close(p.done)
}

// connectIPC 连接到 mpv 的 IPC 命名管道。
// mpv 启动后需要一定时间初始化 IPC 服务器，因此使用指数退避式重试。
// 最多等待约 5 秒（50 次 × 100ms 间隔）。
func (p *Player) connectIPC() error {
	return p.connectIPCUnlocked()
}

// connectIPCUnlocked 连接到 mpv IPC 的内部实现，供 Resume 等方法在持有锁时调用。
// 注意：调用者必须已持有 p.mu 锁。
func (p *Player) connectIPCUnlocked() error {
	var conn net.Conn
	var err error
	dialTimeout := 100 * time.Millisecond

	// 如果已有连接，先关闭它
	if p.mpvConn != nil {
		p.mpvConn.Close()
		p.mpvConn = nil
	}

	for i := 0; i < 50; i++ {
		conn, err = winio.DialPipe(config.MpvPipeName, &dialTimeout)
		if err == nil {
			p.mpvConn = conn
			// 启动后台 goroutine 持续读取 mpv 发来的事件和响应，
			// 防止管道缓冲区满导致 mpv 阻塞
			go drainConn(conn)
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}

	return fmt.Errorf("连接 mpv IPC 超时 (5s): %w", err)
}

// drainConn 持续读取并丢弃 mpv IPC 连接中的消息（事件通知、命令响应等）。
// 这是必要的，因为 mpv 会主动推送事件，如果不读取，管道缓冲区会满。
func drainConn(conn net.Conn) {
	scanner := bufio.NewScanner(conn)
	for scanner.Scan() {
		_ = scanner.Text() // 丢弃所有消息
	}
	// 连接关闭或出错时自动退出
}

// sendIPCCommand 通过 IPC 向 mpv 发送 JSON 命令。
// 使用 mpv 的 JSON IPC 协议：{"command": [...]}，以换行符分隔。
// 采用"发送即忘"模式，不等待响应（由 drainConn 消费）。
func (p *Player) sendIPCCommand(command []interface{}) error {
	if p.mpvConn == nil {
		return fmt.Errorf("mpv IPC 未连接")
	}

	msg := map[string]interface{}{
		"command": command,
	}
	data, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	data = append(data, '\n') // mpv IPC 协议要求换行符分隔

	p.mpvConn.SetWriteDeadline(time.Now().Add(2 * time.Second))
	_, err = p.mpvConn.Write(data)
	return err
}
