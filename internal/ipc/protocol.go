// Package ipc 实现 CLI 与守护进程之间的进程间通信。
//
// 使用 Windows 命名管道 (\\.\pipe\OnlyWallpaper) 作为传输层，
// JSON 作为消息序列化格式。每次通信为一次请求-响应：
//  1. 客户端连接到命名管道
//  2. 客户端发送一行 JSON 编码的 Request
//  3. 服务端处理请求，返回一行 JSON 编码的 Response
//  4. 关闭连接
package ipc

// Request 表示从 CLI 发送到守护进程的请求
type Request struct {
	// Command 命令类型：
	//   "start"  - 启动/切换视频播放
	//   "stop"   - 停止播放并退出守护进程
	//   "status" - 查询当前运行状态
	Command string `json:"command"`

	// VideoPath 视频文件路径（仅 start 命令使用）
	VideoPath string `json:"video_path,omitempty"`
}

// Response 表示守护进程返回给 CLI 的响应
type Response struct {
	// Success 操作是否成功
	Success bool `json:"success"`

	// Message 人类可读的状态/错误信息
	Message string `json:"message"`

	// State 播放器状态字符串（仅 status 命令返回）
	State string `json:"state,omitempty"`

	// VideoPath 当前播放的视频路径（仅 status 命令返回）
	VideoPath string `json:"video_path,omitempty"`

	// AutoPaused 是否因智能节能策略暂停（仅 status 命令返回）
	AutoPaused bool `json:"auto_paused,omitempty"`
}
