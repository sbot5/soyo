package capabilities

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"sync/atomic"

	"github.com/sbot5/soyo/internal/infra"
)

type object map[string]any

type Call struct {
	Name      string
	Arguments json.RawMessage
	Route     string             `json:"-"`
	Reply     chan []infra.Block `json:"-"`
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

func Listen(groups []int64) (map[int64]*MCP, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	mux := http.NewServeMux()
	chats := map[int64]*MCP{}
	for _, id := range groups {
		path := fmt.Sprintf("/%s/%d", rand.Text(), id)
		chats[id] = &MCP{URL: "http://" + l.Addr().String() + path, Calls: make(chan Call)}
		mux.Handle("POST "+path, chats[id])
	}
	go func() { log.Fatal(http.Serve(l, mux)) }()
	return chats, nil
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
		call := req.Params.Call
		call.Route = r.URL.RawQuery
		call.Reply = make(chan []infra.Block, 1)
		select {
		case m.Calls <- call:
		case <-menu.Done:
			return
		case <-r.Context().Done():
			return
		}
		select {
		case result["content"] = <-call.Reply:
		case <-menu.Done:
			return
		case <-r.Context().Done():
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(object{"jsonrpc": "2.0", "id": req.ID, "result": result})
}
