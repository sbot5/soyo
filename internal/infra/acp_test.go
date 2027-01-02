package infra

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"slices"
	"strings"
	"testing"
	"time"
)

type peer struct {
	*testing.T
	*ACP
	in   *json.Decoder
	out  *json.Encoder
	conn net.Conn
}

func (p *peer) send(msg object) {
	p.Helper()
	if err := p.out.Encode(msg); err != nil {
		p.Fatal(err)
	}
}
func (p *peer) readMethod(method string) object {
	p.Helper()
	var m object
	if err := p.in.Decode(&m); err != nil || m["method"] != method {
		p.Fatalf("want %q, got %v, %v", method, m, err)
	}
	return m
}
func (p *peer) respond(m object, result object) { p.send(object{"id": m["id"], "result": result}) }
func (p *peer) push(id, kind string, u object) {
	u["sessionUpdate"] = kind
	p.send(object{"method": "session/update", "params": object{"sessionId": id, "update": u}})
}
func (p *peer) state(id, state string) { p.push(id, "state_update", object{"state": state}) }

func connect(t *testing.T, v int) *peer {
	client, server := net.Pipe()
	server.SetDeadline(time.Now().Add(5 * time.Second))
	a := &ACP{vendor: "codex", access: Profile{MCP: true}, writer: json.NewEncoder(client), agents: &Agents{}}
	a.closed = make(chan struct{})
	p := &peer{t, a, json.NewDecoder(server), json.NewEncoder(server), server}
	go func() { a.read(json.NewDecoder(client)); close(a.closed); client.Close() }()
	t.Cleanup(func() { server.Close(); <-a.closed })
	ready := make(chan error, 1)
	go func() { ready <- a.initialize(t.Context()) }()
	m := p.readMethod("initialize")
	params := m["params"].(map[string]any)
	if params["protocolVersion"] != float64(2) || params["capabilities"].(map[string]any)["session"].(map[string]any)["rewind"] == nil {
		t.Fatal(params)
	}
	p.respond(m, object{"protocolVersion": v})
	if err := <-ready; err != nil {
		t.Fatal(err)
	}
	return p
}
func (p *peer) configure() {
	for _, key := range []string{"model", "reasoning_effort"} {
		m := p.readMethod("session/set_config_option")
		params := m["params"].(map[string]any)
		if params["type"] != "id" || params["configId"] != key || (key != "model" && params["value"] != "max") {
			p.Fatal(params)
		}
		p.respond(m, object{})
	}
}

func (p *peer) open(id string) {
	old, method := "", "session/new"
	if _, exists := p.sessions.Load(id); exists && p.NeedsResume(id) {
		old, method = id, "session/resume"
	}
	ready := make(chan error, 1)
	go func() {
		got, err := p.Open(p.Context(), old, "/tmp", "gpt-test[max]", "", []byte("test"))
		if got != id && err == nil {
			err = errors.New("wrong id")
		}
		ready <- err
	}()
	m := p.readMethod(method)
	if old != "" {
		p.state(id, "idle")
	}
	p.respond(m, object{"sessionId": id, "configOptions": []object{{"configId": "model", "category": "model"}, {"configId": "reasoning_effort", "category": "thought_level"}}})
	if p.v2.Load() {
		p.configure()
	} else {
		p.respond(p.readMethod("session/set_model"), object{})
	}
	if err := <-ready; err != nil {
		p.Fatal(err)
	}
}

type outcome struct {
	words         string
	tokens, tools int
	err           error
}

func (p *peer) startTurn(ctx context.Context, id string) <-chan outcome {
	done := make(chan outcome, 1)
	go func() {
		var o outcome
		o.tokens, o.err = p.Prompt(ctx, id, []Block{{Type: "text", Text: "go"}}, func(_ string, search bool) {
			if search {
				o.tools++
			}
		}, func(s string) { o.words += s })
		done <- o
	}()
	return done
}

func (p *peer) permission(id, name, want string) {
	p.Helper()
	opts := []object{{"kind": "allow_once", "optionId": "yes"}, {"kind": "reject_once", "optionId": "no"}, {"kind": "reject_once", "optionId": "cancel"}, {"kind": "allow_once", "optionId": "other"}}
	p.send(object{"method": "session/request_permission", "id": "perm", "params": object{"sessionId": id, "options": opts, "subject": object{"type": "tool_call", "toolCall": object{"name": name}}}})
	var m struct {
		Result struct{ Outcome struct{ OptionID string } }
	}
	if err := p.in.Decode(&m); err != nil || m.Result.Outcome.OptionID != want {
		p.Fatal(m, err)
	}
}

func TestACPTurn(t *testing.T) {
	for _, v := range []int{1, 2} {
		p := connect(t, v)
		p.open("s")
		done := p.startTurn(t.Context(), "s")
		m := p.readMethod("session/prompt")
		if v == 1 {
			if ok, err := p.Append(t.Context(), "s", nil); ok || err != nil {
				t.Fatal(ok, err)
			}
			p.push("s", "agent_message_chunk", object{"content": Block{Type: "text", Text: "ok"}})
			p.respond(m, object{"stopReason": "end_turn"})
			if o := <-done; o.words != "ok" || o.err != nil {
				t.Fatal(o)
			}
			continue
		}
		p.state("s", "idle")
		p.state("s", "running")
		p.push("s", "user_message", object{"messageId": "u"})
		p.push("s", "cursor_update", object{"cursorId": "c", "anchor": object{"type": "user_message", "position": "before", "messageId": "u"}, "capabilities": object{"rewind": object{}}})
		p.push("s", "agent_message_chunk", object{"messageId": "a", "content": Block{Type: "text", Text: "draft"}})
		for range 2 {
			p.push("s", "agent_message", object{"messageId": "a", "content": []Block{{Type: "text", Text: "ok"}}})
			p.push("s", "tool_call_update", object{"toolCallId": "t", "kind": "search"})
			p.push("s", "tool_call_update", object{"toolCallId": "web", "name": "WebSearch", "title": "Web search", "kind": "fetch"})
			p.push("s", "tool_call_update", object{"toolCallId": "fetch", "name": "WebFetch", "title": "Fetch", "kind": "fetch"})
		}
		p.push("s", "agent_message_chunk", object{"messageId": "a", "content": Block{Type: "text", Text: "!"}})
		p.push("s", "usage_update", object{"used": 13})
		p.push("s", "usage_update", object{"size": 14})
		p.push("s", "state_update", object{"state": "idle", "stopReason": "end_turn"})
		p.state("s", "idle")
		p.permission("s", "call_mcp_tool", "no")
		p.respond(m, object{"messageId": "u"})
		if o := <-done; o != (outcome{"ok!", 13, 2, nil}) {
			t.Fatal(o)
		}
		if msg, c := p.Turn("s"); msg != "u" || c != "c" {
			t.Fatal(msg, c)
		}
		err := make(chan error, 1)
		go func() { err <- p.Rewind(t.Context(), "s", "c") }()
		m = p.readMethod("session/rewind")
		p.push("s", "session_rewound", object{"cursorId": "c"})
		p.respond(m, object{})
		if e := <-err; e != nil {
			t.Fatal(e)
		}
		if e := p.Rewind(t.Context(), "s", "c"); e == nil {
			t.Fatal("cursor reused")
		}

		var said []string
		go func() {
			_, e := p.Prompt(t.Context(), "s", []Block{{Type: "text", Text: "review"}}, func(string, bool) {}, func(text string) { said = append(said, text) })
			err <- e
		}()
		m = p.readMethod("session/prompt")
		p.state("s", "running")
		p.push("s", "user_message", object{"messageId": "u2"})
		p.push("s", "agent_message_chunk", object{"messageId": "m1", "content": Block{Type: "text", Text: "先检查"}})
		p.push("s", "agent_message_chunk", object{"messageId": "m2", "content": Block{Type: "text", Text: "通过"}})
		p.push("s", "agent_message_chunk", object{"messageId": "m2", "content": Block{Type: "text", Text: "\n已核对"}})
		p.push("s", "state_update", object{"state": "idle", "stopReason": "end_turn"})
		p.respond(m, object{"messageId": "u2"})
		if e := <-err; e != nil || !slices.Equal(said, []string{"先检查", "通过\n已核对"}) {
			t.Fatalf("said = %q, err = %v", said, e)
		}
	}
}

func TestACPAppend(t *testing.T) {
	p := connect(t, 2)
	p.open("s")
	done := p.startTurn(t.Context(), "s")
	m := p.readMethod("session/prompt")
	p.state("s", "running")
	p.respond(m, object{"messageId": "u"})
	p.push("s", "user_message", object{"messageId": "u"})
	p.state("s", "requires_action")
	p.permission("s", "call_mcp_tool", "yes")
	p.permission("s", "shell", "no")
	appended := make(chan error, 1)
	go func() {
		ok, err := p.Append(t.Context(), "s", []Block{{Type: "image", Data: []byte("img")}})
		if !ok && err == nil {
			err = errors.New("not inserted")
		}
		appended <- err
	}()
	m = p.readMethod("session/prompt")
	p.push("s", "state_update", object{"state": "idle", "stopReason": "end_turn"})
	p.respond(m, object{"messageId": "extra"})
	if err := <-appended; err != nil {
		t.Fatal(err)
	}
	p.push("s", "user_message", object{"messageId": "extra"})
	p.state("s", "running")
	p.push("s", "subagent_update", object{"sessionId": "child", "state": object{"state": "running"}})
	p.permission("child", "call_mcp_tool", "yes")
	p.push("child", "agent_message_chunk", object{"messageId": "c", "content": Block{Type: "text", Text: "secret"}})
	p.push("s", "agent_message_chunk", object{"messageId": "a", "content": Block{Type: "text", Text: "ok"}})
	p.push("s", "state_update", object{"state": "idle", "stopReason": "end_turn", "background": []object{{"type": "subagent", "sessionId": "child"}}})
	p.state("child", "idle")
	p.state("s", "idle")
	p.permission("s", "call_mcp_tool", "yes")
	if p.agents.Busy.Load() != 1 {
		t.Fatal("finished during background work")
	}
	p.push("s", "state_update", object{"state": "idle", "background": []object{}})
	if o := <-done; o.words != "ok" || o.err != nil {
		t.Fatal(o)
	}
	if ok, err := p.Append(t.Context(), "s", nil); ok || err != nil {
		t.Fatal(ok, err)
	}
}

func TestACPCancel(t *testing.T) {
	p := connect(t, 2)
	p.open("s")
	p.open("other")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := p.startTurn(ctx, "s")
	p.respond(p.readMethod("session/prompt"), object{"messageId": "u"})
	p.state("s", "running")
	p.push("s", "subagent_update", object{"sessionId": "child"})
	p.push("s", "state_update", object{"state": "idle", "stopReason": "end_turn", "background": []object{{"type": "subagent", "sessionId": "child"}}})
	other := p.startTurn(t.Context(), "other")
	p.respond(p.readMethod("session/prompt"), object{"messageId": "v"})
	p.push("other", "user_message", object{"messageId": "v"})
	p.state("other", "running")
	cancel()
	m := p.readMethod("session/close")
	if m["params"].(map[string]any)["sessionId"] != "s" {
		t.Fatal(m)
	}
	p.permission("child", "call_mcp_tool", "no")
	p.permission("other", "call_mcp_tool", "yes")
	p.respond(m, object{})
	if o := <-done; !errors.Is(o.err, context.Canceled) {
		t.Fatal(o)
	}
	p.push("other", "state_update", object{"state": "idle", "stopReason": "end_turn"})
	if o := <-other; o.err != nil {
		t.Fatal(o)
	}
	if !p.NeedsResume("s") {
		t.Fatal("session still open")
	}
	p.open("s")
	done = p.startTurn(t.Context(), "s")
	p.respond(p.readMethod("session/prompt"), object{"messageId": "w"})
	p.state("s", "running")
	p.state("s", "unknown")
	p.permission("s", "call_mcp_tool", "no")
	p.push("s", "state_update", object{"state": "idle", "stopReason": "error", "error": object{"message": "failed"}})
	if o := <-done; o.err == nil || !strings.Contains(o.err.Error(), "failed") {
		t.Fatal(o)
	}
}

func TestACPDisconnect(t *testing.T) {
	p := connect(t, 2)
	p.open("s")
	done := p.startTurn(t.Context(), "s")
	p.respond(p.readMethod("session/prompt"), object{"messageId": "u"})
	p.state("s", "running")
	p.permission("s", "call_mcp_tool", "yes")
	added := make(chan error, 1)
	go func() { _, err := p.Append(t.Context(), "s", nil); added <- err }()
	p.readMethod("session/prompt")
	p.conn.Close()
	if err := <-added; err == nil {
		t.Fatal("uncertain delivery was queued")
	}
	if o := <-done; o.err == nil || p.agents.Busy.Load() != 0 {
		t.Fatal(o)
	}
}

func TestACPCloseFailure(t *testing.T) {
	p := connect(t, 2)
	p.open("s")
	ctx, cancel := context.WithCancel(t.Context())
	done := p.startTurn(ctx, "s")
	p.readMethod("session/prompt")
	cancel()
	m := p.readMethod("session/close")
	p.send(object{"id": m["id"], "error": object{"code": -32603, "message": "denied"}})
	if o := <-done; o.err == nil || errors.Is(o.err, context.Canceled) || !p.NeedsResume("s") {
		t.Fatal(o)
	}
}
