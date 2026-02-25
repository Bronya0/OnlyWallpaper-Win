// OnlyWallpaper-Win: 将本地 MP4 视频设置为 Windows 桌面动态壁纸。
//
// 支持 Windows 10/11，使用 mpv 作为视频播放后端（需预先安装）。
// 通过 CLI 命令控制：start（启动）、stop（停止）、status（状态查询）。
// 支持智能节能（全屏暂停、电池暂停）和开机自启。
//
// 用法:
//
//	onlywallpaper start --video <路径>   启动动态壁纸
//	onlywallpaper stop                   停止动态壁纸
//	onlywallpaper status                 查看运行状态
//	onlywallpaper autostart [on|off]     配置开机自启
package main

import (
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"OnlyWallpaper-Win/internal/autostart"
	"OnlyWallpaper-Win/internal/config"
	"OnlyWallpaper-Win/internal/daemon"
	"OnlyWallpaper-Win/internal/ipc"
	"OnlyWallpaper-Win/internal/playlist"
)

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(1)
	}

	switch os.Args[1] {
	case "start":
		cmdStart()
	case "stop":
		cmdStop()
	case "status":
		cmdStatus()
	case "autostart":
		cmdAutostart()
	case "--daemon":
		// 内部使用：以守护进程模式运行（无控制台窗口）
		daemon.Run()
	case "help", "--help", "-h":
		printUsage()
	default:
		fmt.Printf("未知命令: %s\n\n", os.Args[1])
		printUsage()
		os.Exit(1)
	}
}

// printUsage 打印使用说明
func printUsage() {
	fmt.Print(`OnlyWallpaper - Windows 桌面动态壁纸工具

用法:
  onlywallpaper start [--video <路径>] [选项]   启动动态壁纸
  onlywallpaper stop                                停止动态壁纸
  onlywallpaper status                              查看运行状态
  onlywallpaper autostart [on|off]                  配置开机自启

选项:
  --video    MP4 视频文件或包含视频的目录路径
  --audio    是否播放声音 (true/false，默认: false)
  --volume   音量 (0-100，仅 --audio=true 时生效，默认: 50)
  --shuffle  随机打乱目录中的视频播放顺序（默认: false，按文件名顺序）

示例:
  onlywallpaper start --video C:\Videos\wallpaper.mp4
  onlywallpaper start --video C:\Videos\wallpapers\
  onlywallpaper start --video .\nature.mp4 --audio --volume 80
  onlywallpaper stop
  onlywallpaper autostart on

说明:
  本工具使用 mpv 播放器作为视频后端，请确保已安装 mpv 并加入系统 PATH。
  下载地址: https://mpv.io/installation/

  指定目录时，会按文件名顺序依次播放其中的视频，循环播放。
  支持的视频格式: mp4, mkv, webm, avi, mov

  智能节能功能（默认开启）：
  - 全屏应用运行时自动暂停壁纸（壁纸不可见，节省资源）
  - 电池供电时自动暂停壁纸（延长续航）
  - 条件恢复时自动继续播放
`)
}

// cmdStart 处理 start 命令
func cmdStart() {
	fs := flag.NewFlagSet("start", flag.ExitOnError)
	videoFlag := fs.String("video", "", "视频文件或目录路径")
	audioFlag := fs.Bool("audio", false, "是否播放声音")
	volumeFlag := fs.Int("volume", -1, "音量 (0-100)")
	shuffleFlag := fs.Bool("shuffle", false, "随机打乱目录中的视频播放顺序")
	fs.Parse(os.Args[2:])

	// 检查 mpv 是否可用
	if _, err := exec.LookPath("mpv"); err != nil {
		fmt.Println("错误: 未找到 mpv 播放器，请安装后重试")
		fmt.Println("下载地址: https://mpv.io/installation/")
		os.Exit(1)
	}

	// 加载现有配置
	cfg, _ := config.Load()

	// 根据命令行参数更新配置
	if *videoFlag != "" {
		absPath, err := filepath.Abs(*videoFlag)
		if err != nil {
			fmt.Printf("错误: 无效的路径: %s\n", *videoFlag)
			os.Exit(1)
		}
		// 验证路径存在（可以是文件或目录）
		info, err := os.Stat(absPath)
		if err != nil {
			fmt.Printf("错误: 路径不存在: %s\n", absPath)
			os.Exit(1)
		}
		if info.IsDir() {
			// 目录模式：验证目录中有视频文件
			videos, err := playlist.Resolve(absPath)
			if err != nil {
				fmt.Printf("错误: %v\n", err)
				os.Exit(1)
			}
			fmt.Printf("找到 %d 个视频文件\n", len(videos))
		}
		cfg.VideoPath = absPath
	}

	// 随机播放：显式指定 --shuffle 时开启
	if *shuffleFlag {
		cfg.Shuffle = true
	} else {
		// 未指定时重置为顺序播放（不继承上次配置）
		cfg.Shuffle = false
	}

	// 音频控制：显式指定 --audio 时开启声音
	if *audioFlag {
		cfg.EnableAudio = true
	}

	if *volumeFlag >= 0 {
		if *volumeFlag > 100 {
			fmt.Println("错误: 音量范围为 0-100")
			os.Exit(1)
		}
		cfg.Volume = *volumeFlag
		cfg.EnableAudio = true // 指定音量时自动开启声音
	}

	if cfg.VideoPath == "" {
		fmt.Println("错误: 请通过 --video 指定视频文件或目录路径")
		fmt.Println("用法: onlywallpaper start --video <路径>")
		os.Exit(1)
	}

	// 保存配置到磁盘（供守护进程和开机自启使用）
	if err := config.Save(cfg); err != nil {
		fmt.Printf("警告: 保存配置失败: %v\n", err)
	}

	// 尝试与已运行的守护进程通信
	if ipc.IsDaemonRunning() {
		resp, err := ipc.Send(&ipc.Request{
			Command:   "start",
			VideoPath: cfg.VideoPath,
		})
		if err == nil {
			fmt.Println(resp.Message)
			return
		}
		// 通信失败（守护进程可能正在关闭），等待一会儿后启动新守护进程
		time.Sleep(500 * time.Millisecond)
	}

	// 启动新的守护进程
	fmt.Println("正在启动动态壁纸...")
	if err := launchDaemon(); err != nil {
		fmt.Printf("错误: 启动守护进程失败: %v\n", err)
		os.Exit(1)
	}

	// 等待守护进程就绪
	if err := waitForDaemon(); err != nil {
		fmt.Printf("错误: %v\n", err)
		os.Exit(1)
	}

	fmt.Printf("动态壁纸已启动: %s\n", cfg.VideoPath)
}

// cmdStop 处理 stop 命令
func cmdStop() {
	if !ipc.IsDaemonRunning() {
		fmt.Println("动态壁纸未运行")
		return
	}

	resp, err := ipc.Send(&ipc.Request{Command: "stop"})
	if err != nil {
		fmt.Printf("错误: %v\n", err)
		os.Exit(1)
	}
	fmt.Println(resp.Message)
}

// cmdStatus 处理 status 命令
func cmdStatus() {
	if !ipc.IsDaemonRunning() {
		fmt.Println("状态: 未运行")
		return
	}

	resp, err := ipc.Send(&ipc.Request{Command: "status"})
	if err != nil {
		fmt.Printf("错误: %v\n", err)
		os.Exit(1)
	}
	fmt.Println(resp.Message)
}

// cmdAutostart 处理 autostart 命令
func cmdAutostart() {
	if len(os.Args) < 3 {
		// 查看当前状态
		enabled, _ := autostart.IsEnabled()
		if enabled {
			fmt.Println("开机自启: 已开启")
		} else {
			fmt.Println("开机自启: 已关闭")
		}
		return
	}

	switch os.Args[2] {
	case "on":
		if err := autostart.Enable(); err != nil {
			fmt.Printf("错误: %v\n", err)
			os.Exit(1)
		}
		fmt.Println("已开启开机自启")
	case "off":
		if err := autostart.Disable(); err != nil {
			fmt.Printf("错误: %v\n", err)
			os.Exit(1)
		}
		fmt.Println("已关闭开机自启")
	default:
		fmt.Printf("未知选项: %s\n用法: onlywallpaper autostart [on|off]\n", os.Args[2])
		os.Exit(1)
	}
}

// launchDaemon 以无窗口后台进程方式启动守护进程
func launchDaemon() error {
	exePath, err := os.Executable()
	if err != nil {
		return fmt.Errorf("获取程序路径失败: %w", err)
	}

	cmd := exec.Command(exePath, "--daemon")

	// CREATE_NO_WINDOW (0x08000000): 守护进程不创建控制台窗口
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: 0x08000000,
	}

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("启动进程失败: %w", err)
	}

	// 分离子进程，不等待其退出
	cmd.Process.Release()
	return nil
}

// waitForDaemon 等待守护进程完成初始化并准备好接受命令。
// 通过轮询命名管道可达性来判断。最多等待 10 秒。
func waitForDaemon() error {
	for i := 0; i < 100; i++ {
		if ipc.IsDaemonRunning() {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("守护进程启动超时（10s），请检查日志: %%APPDATA%%\\OnlyWallpaper\\daemon.log")
}
