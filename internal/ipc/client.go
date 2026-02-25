package ipc

import (
	"encoding/json"
	"fmt"
	"time"

	"OnlyWallpaper-Win/internal/config"

	"github.com/Microsoft/go-winio"
)

// Send 发送请求到守护进程并等待响应。
// 如果守护进程未运行或通信失败，返回错误。
func Send(req *Request) (*Response, error) {
	// 连接到守护进程的命名管道（最多等待 5 秒）
	timeout := 5 * time.Second
	conn, err := winio.DialPipe(config.PipeName, &timeout)
	if err != nil {
		return nil, fmt.Errorf("无法连接到守护进程（可能未运行）: %w", err)
	}
	defer conn.Close()

	// 设置读写超时
	conn.SetDeadline(time.Now().Add(10 * time.Second))

	// 发送 JSON 请求
	if err := json.NewEncoder(conn).Encode(req); err != nil {
		return nil, fmt.Errorf("发送请求失败: %w", err)
	}

	// 读取 JSON 响应
	var resp Response
	if err := json.NewDecoder(conn).Decode(&resp); err != nil {
		return nil, fmt.Errorf("读取响应失败: %w", err)
	}

	return &resp, nil
}

// IsDaemonRunning 检查守护进程是否正在运行。
// 通过尝试连接命名管道来判断：能连接则说明守护进程在运行。
func IsDaemonRunning() bool {
	timeout := 200 * time.Millisecond
	conn, err := winio.DialPipe(config.PipeName, &timeout)
	if err != nil {
		return false
	}
	conn.Close()
	return true
}
