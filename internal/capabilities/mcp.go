package capabilities

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"log"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
)

type object map[string]any

type Call struct {
	Context   context.Context `json:"-"`
	Name      string
	Arguments json.RawMessage
	Reply     chan Result `json:"-"`
}

func (c Call) Tool(tools []Tool) Tool {
	for _, t := range tools {
		if t.Name == c.Name {
			return t
		}
	}
	return Tool{}
}

// HTTP 只读这一轮公布的清单，调用交回聊天处理。
type Menu struct {
	Tools []Tool
	Done  <-chan struct{}
}

type MCP struct {
	URL   string
	Calls chan Call
	atomic.Pointer[Menu]
}

// 每个会话独占随机地址，结束时撤下对应菜单。
type Server struct {
	listener net.Listener
	chats    sync.Map
}

func Listen() (*Server, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	s := &Server{listener: l}
	go func() {
		if err := http.Serve(l, s); err != nil && !errors.Is(err, net.ErrClosed) {
			log.Fatal(err)
		}
	}()
	return s, nil
}

func (s *Server) Close() error { return s.listener.Close() }

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	m, ok := s.chats.Load(r.URL.Path)
	if !ok || r.Method != http.MethodPost {
		http.NotFound(w, r)
		return
	}
	m.(*MCP).ServeHTTP(w, r)
}

func (s *Server) Open() (*MCP, func()) {
	path := "/" + rand.Text()
	m := &MCP{URL: "http://" + s.listener.Addr().String() + path, Calls: make(chan Call)}
	s.chats.Store(path, m)
	return m, func() { s.chats.Delete(path) }
}

func (m *MCP) Publish(ctx context.Context, tools []Tool) {
	m.Store(&Menu{tools, ctx.Done()})
}

func (m *MCP) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID     json.RawMessage
		Method string
		Params struct {
			Call
			ProtocolVersion string
		}
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	if req.ID == nil {
		w.WriteHeader(202)
		return
	}
	result := object{}
	menu := m.Load()
	if menu == nil {
		http.NotFound(w, r)
		return
	}
	switch req.Method {
	case "initialize":
		result = object{"protocolVersion": req.Params.ProtocolVersion, "capabilities": object{"tools": object{}}, "serverInfo": object{"name": "soyo", "version": "1"}}
	case "tools/list":
		list := []object{}
		for _, t := range menu.Tools {
			list = append(list, object{"name": t.Name, "description": t.Description, "inputSchema": t.Input})
		}
		result["tools"] = list
	case "tools/call":
		if r.URL.RawQuery != "" {
			http.NotFound(w, r)
			return
		}
		select {
		case <-menu.Done:
			return
		default:
		}
		call := req.Params.Call
		call.Context = r.Context()
		call.Reply = make(chan Result, 1)
		select {
		case m.Calls <- call:
		case <-menu.Done:
			return
		case <-r.Context().Done():
			return
		}
		select {
		case reply := <-call.Reply:
			content := []object{{"type": "text", "text": reply.Text}}
			for _, frame := range reply.Frames {
				content = append(content, object{"type": "image", "mimeType": http.DetectContentType(frame), "data": frame})
			}
			result["content"] = content
		case <-menu.Done:
			return
		case <-r.Context().Done():
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(object{"jsonrpc": "2.0", "id": req.ID, "result": result})
}
