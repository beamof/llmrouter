package wire

import (
	"bytes"
	"io"
	"net/http"
)

// sseDoneFrame chat 流的终帧：透传到它即表示这一轮回复已完整下发。
var sseDoneFrame = []byte("data: [DONE]")

// FlushWriter 每写一次就 Flush，保证 SSE 分片及时到达客户端。
type FlushWriter struct{ W http.ResponseWriter }

func (f FlushWriter) Write(p []byte) (int, error) {
	n, err := f.W.Write(p)
	if fl, ok := f.W.(http.Flusher); ok {
		fl.Flush()
	}
	return n, err
}

// sseSniffer 透传 SSE 的同时保留一份滚动尾部（不改任何字节），流结束后从中提取 usage
type Sniffer struct {
	W    io.Writer
	Tail []byte

	// Done 为真表示终帧（data: [DONE]）已透传给客户端。此后上游连接的读错误只可能
	// 是客户端收完就断开——openai-node 等客户端看到 [DONE] 立刻 abort 请求，而本网关
	// 还要把上游剩余字节读完，于是拿到 context canceled。这不是截断，不必当作失败。
	Done bool

	probe []byte // 跨 Write 的终帧匹配残留（终帧可能被拆到两次 Write 里）
}

func (s *Sniffer) Write(p []byte) (int, error) {
	n, err := s.W.Write(p)
	s.Tail = append(s.Tail, p[:n]...)
	if len(s.Tail) > 8192 {
		s.Tail = s.Tail[len(s.Tail)-8192:]
	}
	if !s.Done {
		s.probe = append(s.probe, p[:n]...)
		if bytes.Contains(s.probe, sseDoneFrame) {
			s.Done = true
			s.probe = nil
		} else if keep := len(sseDoneFrame) - 1; len(s.probe) > keep {
			s.probe = s.probe[len(s.probe)-keep:] // 只留可能与后继拼成终帧的尾部
		}
	}
	return n, err
}
