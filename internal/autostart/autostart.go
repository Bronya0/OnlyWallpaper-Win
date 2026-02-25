// Package autostart 管理 Windows 开机自启配置。
//
// 通过在注册表 HKCU\Software\Microsoft\Windows\CurrentVersion\Run
// 中添加或删除条目来控制开机自启行为。
// 开机自启时以守护进程 (--daemon) 模式运行，会自动播放上次配置的视频。
package autostart

import (
	"fmt"
	"os"

	"golang.org/x/sys/windows/registry"
)

const (
	// registryPath 注册表自启项路径
	registryPath = `Software\Microsoft\Windows\CurrentVersion\Run`

	// valueName 注册表值名称
	valueName = "OnlyWallpaper"
)

// Enable 开启开机自启。
// 将当前可执行文件路径写入注册表，以 --daemon 模式启动。
func Enable() error {
	exePath, err := os.Executable()
	if err != nil {
		return fmt.Errorf("获取可执行文件路径失败: %w", err)
	}

	key, _, err := registry.CreateKey(
		registry.CURRENT_USER, registryPath, registry.SET_VALUE,
	)
	if err != nil {
		return fmt.Errorf("打开注册表失败: %w", err)
	}
	defer key.Close()

	// 写入启动命令，以守护进程模式运行
	command := fmt.Sprintf(`"%s" --daemon`, exePath)
	if err := key.SetStringValue(valueName, command); err != nil {
		return fmt.Errorf("写入注册表失败: %w", err)
	}

	return nil
}

// Disable 关闭开机自启，删除注册表中的自启条目。
func Disable() error {
	key, err := registry.OpenKey(
		registry.CURRENT_USER, registryPath, registry.SET_VALUE,
	)
	if err != nil {
		return fmt.Errorf("打开注册表失败: %w", err)
	}
	defer key.Close()

	if err := key.DeleteValue(valueName); err != nil {
		// 值不存在时忽略错误
		if err != registry.ErrNotExist {
			return fmt.Errorf("删除注册表条目失败: %w", err)
		}
	}
	return nil
}

// IsEnabled 检查是否已开启开机自启。
func IsEnabled() (bool, error) {
	key, err := registry.OpenKey(
		registry.CURRENT_USER, registryPath, registry.QUERY_VALUE,
	)
	if err != nil {
		return false, nil // 键不存在 → 未启用
	}
	defer key.Close()

	_, _, err = key.GetStringValue(valueName)
	if err != nil {
		return false, nil // 值不存在 → 未启用
	}

	return true, nil
}
