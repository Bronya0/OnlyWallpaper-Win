package ipc

import (
	"encoding/json"
	"fmt"
	"net"
	"sync"
	"time"

	"OnlyWallpaper-Win/internal/config"

	"github.com/Microsoft/go-winio"
)

// Handler 处理 IPC 请求的回调函数类型。
// 每个请求由一个 Handler 调用处理，返回值将作为响应发送给客户端。
type Handler func(req *Request) *Response

// Server 基于 Windows 命名管道的 IPC 服务器。
// 守护进程创建 Server 来接受并处理来自 CLI 的命令。
// 每次只处理一个连接（同步模式），保证状态操作的线程安全。
type Server struct {
	listener net.Listener
	handler  Handler
	mu       sync.Mutex
	closed   bool
}

// NewServer 创建 IPC 服务器并开始监听命名管道。
// handler 会在收到每个请求时被调用。
func NewServer(handler Handler) (*Server, error) {
	pipeCfg := &winio.PipeConfig{
		MessageMode: false, // 使用字节流模式
	}

	listener, err := winio.ListenPipe(config.PipeName, pipeCfg)
	if err != nil {
		return nil, fmt.Errorf("创建命名管道失败（可能已有进程占用）: %w", err)
	}

	return &Server{
		listener: listener,
		handler:  handler,
	}, nil
}

// Serve 开始接受并处理客户端连接（阻塞运行）。
// 通常在独立的 goroutine 中调用：go server.Serve()
func (s *Server) Serve() {
	for {
		conn, err := s.listener.Accept()
		if err != nil {
			s.mu.Lock()
			closed := s.closed
			s.mu.Unlock()
			if closed {
				return // 服务器已关闭，正常退出
			}
			continue // 临时错误，继续接受
		}
		s.handleConnection(conn)
	}
}

// Close 关闭服务器，停止接受新连接。
// 已建立的连接不受影响。
func (s *Server) Close() error {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	return s.listener.Close()
}

// handleConnection 处理单个客户端连接：读取请求、调用 handler、发送响应。
func (s *Server) handleConnection(conn net.Conn) {
	defer conn.Close()

	// 设置总超时，防止恶意或异常客户端长时间占用连接
	conn.SetDeadline(time.Now().Add(10 * time.Second))

	// 读取 JSON 请求
	var req Request
	if err := json.NewDecoder(conn).Decode(&req); err != nil {
		resp := &Response{
			Success: false,
			Message: fmt.Sprintf("无效的请求格式: %v", err),
		}
		json.NewEncoder(conn).Encode(resp)
		return
	}

	// 调用业务处理函数
	resp := s.handler(&req)

	// 发送 JSON 响应
	json.NewEncoder(conn).Encode(resp)
}
