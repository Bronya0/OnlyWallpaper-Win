// Package config 管理 OnlyWallpaper 的配置文件。
//
// 配置以 JSON 格式存储在 %APPDATA%\OnlyWallpaper\config.json。
// 包含视频路径、音量、硬件解码模式、智能节能选项等设置。
package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

const (
	// AppName 应用名称，用于配置目录和注册表键名
	AppName = "OnlyWallpaper"

	// ConfigFileName 配置文件名
	ConfigFileName = "config.json"

	// LogFileName 守护进程日志文件名
	LogFileName = "daemon.log"

	// PipeName CLI 与守护进程通信的 Windows 命名管道路径
	PipeName = `\\.\pipe\OnlyWallpaper`

	// MpvPipeName 守护进程与 mpv 播放器通信的 IPC 管道路径
	MpvPipeName = `\\.\pipe\OnlyWallpaper-mpv`
)

// Config 应用配置结构体
type Config struct {
	// VideoPath 视频文件或视频目录的绝对路径。
	// 当指定目录时，按文件名顺序依次播放其中的视频文件。
	VideoPath string `json:"video_path"`

	// EnableAudio 是否播放声音。默认 false（静音）。
	// 关闭时 mpv 使用 --no-audio 完全跳过音频解码，节省 CPU 和内存。
	EnableAudio bool `json:"enable_audio"`

	// Volume 音量 (0-100)，仅在 EnableAudio=true 时生效。
	Volume int `json:"volume"`

	// HWDec 硬件解码模式。默认 "auto" 让 mpv 自动选择最佳硬件解码器
	// (DXVA2/D3D11VA)，大幅降低 CPU 占用和功耗。
	// 可选值: "auto", "auto-safe", "d3d11va", "dxva2", "no"
	HWDec string `json:"hwdec"`

	// AutoPauseFullscreen 当检测到全屏应用时自动暂停壁纸播放。
	// 全屏应用覆盖桌面时壁纸不可见，暂停可节省资源。
	AutoPauseFullscreen bool `json:"auto_pause_fullscreen"`

	// AutoPauseBattery 使用电池供电时自动暂停壁纸播放，延长续航。
	AutoPauseBattery bool `json:"auto_pause_battery"`

	// Shuffle 目录模式下是否随机打乱视频播放顺序。默认 false（按文件名顺序）。
	Shuffle bool `json:"shuffle"`
}

// DefaultConfig 返回合理的默认配置
func DefaultConfig() *Config {
	return &Config{
		EnableAudio:         false,
		Volume:              50,
		HWDec:               "auto",
		AutoPauseFullscreen: true,
		AutoPauseBattery:    true,
	}
}

// Dir 返回配置文件所在目录的绝对路径 (%APPDATA%\OnlyWallpaper)
func Dir() (string, error) {
	appData := os.Getenv("APPDATA")
	if appData == "" {
		return "", fmt.Errorf("环境变量 APPDATA 未设置")
	}
	return filepath.Join(appData, AppName), nil
}

// FilePath 返回配置文件的绝对路径
func FilePath() (string, error) {
	dir, err := Dir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, ConfigFileName), nil
}

// LogFilePath 返回日志文件的绝对路径
func LogFilePath() (string, error) {
	dir, err := Dir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, LogFileName), nil
}

// Load 从磁盘加载配置。如果配置文件不存在则返回默认配置。
func Load() (*Config, error) {
	fp, err := FilePath()
	if err != nil {
		return DefaultConfig(), err
	}

	data, err := os.ReadFile(fp)
	if err != nil {
		if os.IsNotExist(err) {
			return DefaultConfig(), nil
		}
		return DefaultConfig(), fmt.Errorf("读取配置文件失败: %w", err)
	}

	cfg := DefaultConfig()
	if err := json.Unmarshal(data, cfg); err != nil {
		return DefaultConfig(), fmt.Errorf("解析配置文件失败: %w", err)
	}
	return cfg, nil
}

// Save 将配置持久化到磁盘。自动创建配置目录（如不存在）。
func Save(cfg *Config) error {
	fp, err := FilePath()
	if err != nil {
		return err
	}

	// 确保配置目录存在
	dir := filepath.Dir(fp)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("创建配置目录失败: %w", err)
	}

	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf("序列化配置失败: %w", err)
	}

	if err := os.WriteFile(fp, data, 0644); err != nil {
		return fmt.Errorf("写入配置文件失败: %w", err)
	}
	return nil
}
