// Package playlist 扫描目录中的 MP4 视频文件，生成播放列表。
//
// 当用户指定目录而非单个文件时，本模块负责：
//  1. 递归（可选）或非递归扫描目录中的 .mp4 文件
//  2. 按文件名字典序排序，确保播放顺序可预期
//  3. 返回所有视频文件的绝对路径列表
//
// 当前仅支持 .mp4 扩展名（大小写不敏感）。
package playlist

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"OnlyWallpaper-Win/internal/config"
)

// SupportedExtensions 支持的视频文件扩展名（小写）
var SupportedExtensions = map[string]bool{
	".mp4":  true,
	".mkv":  true,
	".webm": true,
	".avi":  true,
	".mov":  true,
}

// Resolve 解析路径，返回视频文件列表。
//
//   - 如果 path 是一个文件，直接返回包含该文件的列表
//   - 如果 path 是一个目录，扫描其中的视频文件并按文件名排序
//
// 返回的路径均为绝对路径。如果目录中没有视频文件，返回错误。
func Resolve(path string) ([]string, error) {
	absPath, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("解析路径失败: %w", err)
	}

	info, err := os.Stat(absPath)
	if err != nil {
		return nil, fmt.Errorf("路径不存在: %s", absPath)
	}

	if !info.IsDir() {
		// 单个文件
		return []string{absPath}, nil
	}

	// 目录模式：扫描视频文件
	return scanDir(absPath)
}

// IsDir 判断给定路径是否为目录
func IsDir(path string) bool {
	info, err := os.Stat(path)
	if err != nil {
		return false
	}
	return info.IsDir()
}

// scanDir 扫描目录中的视频文件（不递归子目录），按文件名排序返回
func scanDir(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("读取目录失败: %w", err)
	}

	var videos []string
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		ext := strings.ToLower(filepath.Ext(entry.Name()))
		if SupportedExtensions[ext] {
			videos = append(videos, filepath.Join(dir, entry.Name()))
		}
	}

	if len(videos) == 0 {
		return nil, fmt.Errorf("目录中没有视频文件: %s", dir)
	}

	// 按文件名字典序排序，保证播放顺序确定
	sort.Strings(videos)
	return videos, nil
}

// GeneratePlaylistFile 将视频列表写入 .m3u 播放列表文件。
// 当视频文件过多时，直接传递文件路径会超出 Windows 命令行长度限制（32KB）。
// 使用播放列表文件可以避免此问题。
//
// 返回播放列表文件的绝对路径。
func GeneratePlaylistFile(videos []string) (string, error) {
	// 获取配置目录
	cfgDir, err := config.Dir()
	if err != nil {
		return "", err
	}

	// 创建配置目录（如不存在）
	if err := os.MkdirAll(cfgDir, 0755); err != nil {
		return "", fmt.Errorf("创建配置目录失败: %w", err)
	}

	// 播放列表文件路径
	playlistPath := filepath.Join(cfgDir, "playlist.m3u")

	// 生成 .m3u 文件内容
	var content strings.Builder
	for _, video := range videos {
		content.WriteString(video)
		content.WriteString("\n")
	}

	// 写入文件
	if err := os.WriteFile(playlistPath, []byte(content.String()), 0644); err != nil {
		return "", fmt.Errorf("写入播放列表文件失败: %w", err)
	}

	return playlistPath, nil
}
