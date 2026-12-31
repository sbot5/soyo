package infra

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type requests[T any] struct {
	next    atomic.Int64
	waiting sync.Map
	closed  chan struct{}
}

func (r *requests[T]) answer(id int64, msg T) {
	if ch, ok := r.waiting.LoadAndDelete(id); ok {
		ch.(chan T) <- msg
	}
}

func (r *requests[T]) call(ctx context.Context, send func(int64) error) (T, error) {
	var zero T
	id := r.next.Add(1)
	ch := make(chan T, 1)
	r.waiting.Store(id, ch)
	defer r.waiting.Delete(id)
	if err := send(id); err != nil {
		return zero, err
	}
	select {
	case result := <-ch:
		return result, nil
	case <-r.closed:
		return zero, io.EOF
	case <-ctx.Done():
		return zero, ctx.Err()
	}
}

type Block struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
	MIME string `json:"mimeType,omitempty"`
	Data []byte `json:"data,omitempty"`
}

type packet struct {
	ID     json.RawMessage
	Method string
	Error  *struct {
		Message string
		Data    json.RawMessage
	}
	Result *struct {
		SessionID string
		Usage     struct{ InputTokens, CachedReadTokens int }
	}
	Params struct {
		SessionID string
		Update    struct {
			SessionUpdate, Title string
			Content              json.RawMessage
		}
		ToolCall struct{ Name string }
		Options  []struct{ Kind, OptionID string }
	}
}

type reply struct {
	text        strings.Builder
	doing, said func(string)
}

func (r *reply) flush() {
	if text := strings.TrimSpace(r.text.String()); text != "" {
		r.said(text)
	}
	r.text.Reset()
}

type ACP struct {
	requests[packet]
	owner        bool
	agent, tools string // AGY 的档案，别家没有
	writer       *json.Encoder
	writing      sync.Mutex
	opening      sync.Mutex
	replies      sync.Map
}

type object map[string]any

// Start 起 AGY，聊天用它。
func Start(owner bool, persona []byte) (*ACP, error) {
	a := &ACP{owner: owner, agent: "soyo-guest", tools: "[search_web]\ncommandExecutionPolicy: \"off\""}
	args := []string{"acp", "--disable-telemetry", "--include-default-customizations=false"}
	if owner {
		a.agent, a.tools = "soyo-owner", "[read_file, write_file, edit_file, run_command, search_web]"
	} else {
		args = append(args, "--sandbox")
	}
	if err := a.profile(persona); err != nil {
		return nil, err
	}
	return a, a.start("agy", append(args, "--agent", a.agent)...)
}

// Codex 起 Codex 的转接程序，替主人干活用它。沙箱和出沙箱前的审查都用它自己的默认。
func Codex(path string) (*ACP, error) {
	a := &ACP{owner: true}
	return a, a.start(path)
}

func (a *ACP) start(name string, args ...string) error {
	cmd := exec.Command(name, args...)
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err = cmd.Start(); err != nil {
		return err
	}
	a.writer = json.NewEncoder(in)
	go func() {
		// 模型进程没了就整个退出，由 launchd 拉起来，会话按 id 接上。
		log.Fatal("模型进程断了：", a.read(json.NewDecoder(out)))
	}()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	_, err = a.request(ctx, "initialize", object{"protocolVersion": 1, "clientCapabilities": object{}})
	return err
}

// 工具权限和人格都在这个文件里，正文就是系统提示。
func (a *ACP) profile(persona []byte) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	dir := filepath.Join(home, ".gemini/config/agents", a.agent)
	if err = os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	head := fmt.Sprintf("---\nname: %s\ndescription: soyo\nmainAgent: true\nsubagent: false\ntools: %s\n---\n", a.agent, a.tools)
	return os.WriteFile(filepath.Join(dir, "agent.md"), append([]byte(head), persona...), 0600)
}

func (a *ACP) write(msg object) error {
	a.writing.Lock()
	defer a.writing.Unlock()
	msg["jsonrpc"] = "2.0"
	return a.writer.Encode(msg)
}

func (a *ACP) read(d *json.Decoder) error {
	for {
		var p packet
		if err := d.Decode(&p); err != nil {
			return err
		}
		b, active := a.replies.Load(p.Params.SessionID)
		switch p.Method {
		case "":
			id, err := strconv.ParseInt(string(p.ID), 10, 64)
			if err != nil {
				return err
			}
			a.answer(id, p)
		case "session/update":
			if !active {
				break
			}
			r, u := b.(*reply), p.Params.Update
			switch u.SessionUpdate {
			case "agent_message_chunk":
				var chunk Block
				if err := json.Unmarshal(u.Content, &chunk); err != nil {
					return err
				}
				r.text.WriteString(chunk.Text)
			case "tool_call":
				r.doing(u.Title)
			case "usage_update":
				// 每想完一步报一次用量，这时她那句话刚好说完整。
				r.flush()
			}
		case "session/request_permission":
			kind := "reject_once"
			if active && (a.owner || p.Params.ToolCall.Name == "call_mcp_tool") {
				kind = "allow_once"
			}
			outcome := object{"outcome": "cancelled"}
			for _, opt := range p.Params.Options {
				if opt.Kind == kind {
					outcome = object{"outcome": "selected", "optionId": opt.OptionID}
				}
			}
			if err := a.write(object{"id": p.ID, "result": object{"outcome": outcome}}); err != nil {
				return err
			}
		}
	}
}

func (a *ACP) request(ctx context.Context, method string, params object) (packet, error) {
	p, err := a.call(ctx, func(id int64) error { return a.write(object{"id": id, "method": method, "params": params}) })
	if err != nil {
		return p, err
	}
	if p.Error != nil {
		return p, fmt.Errorf("%s: %s %s", method, p.Error.Message, p.Error.Data)
	}
	if p.Result == nil {
		return p, fmt.Errorf("%s: 缺少结果", method)
	}
	return p, nil
}

func servers(url string) []object {
	if url == "" {
		return []object{}
	}
	return []object{{"type": "http", "name": "soyo", "url": url, "headers": []string{}}}
}

func (a *ACP) New(ctx context.Context, dir, model, url string, persona []byte) (string, error) {
	params := object{"cwd": dir, "mcpServers": servers(url)}
	if a.agent == "" {
		params["systemPrompt"] = object{"mode": "append", "content": []Block{{Type: "text", Text: string(persona)}}}
	} else {
		// AGY 新开会话时重读人格文件，所以改人格不用重启，但写文件和开会话不能被别的聊天插进来。
		a.opening.Lock()
		defer a.opening.Unlock()
		if err := a.profile(persona); err != nil {
			return "", err
		}
	}
	p, err := a.request(ctx, "session/new", params)
	if err != nil {
		return "", err
	}
	return p.Result.SessionID, a.model(ctx, p.Result.SessionID, model)
}

func (a *ACP) Resume(ctx context.Context, id, dir, model, url string) error {
	if _, err := a.request(ctx, "session/resume", object{"sessionId": id, "cwd": dir, "mcpServers": servers(url)}); err != nil {
		return err
	}
	return a.model(ctx, id, model)
}

func (a *ACP) model(ctx context.Context, id, model string) error {
	_, err := a.request(ctx, "session/set_model", object{"sessionId": id, "modelId": model})
	return err
}

// Prompt 返回这一轮喂进去多少 token。每动一次手叫一声 doing，每说完一句叫一声 said。
func (a *ACP) Prompt(ctx context.Context, id string, blocks []Block, doing, said func(string)) (int, error) {
	r := &reply{doing: doing, said: said}
	a.replies.Store(id, r)
	defer a.replies.Delete(id)
	stop := context.AfterFunc(ctx, func() {
		if err := a.write(object{"method": "session/cancel", "params": object{"sessionId": id}}); err != nil {
			log.Print(err)
		}
	})
	defer stop()
	// 叫停以后要等 AGY 认了，同一个会话才能接着用，所以比 ctx 多等几秒。
	deadline, _ := ctx.Deadline()
	wait, finish := context.WithDeadline(context.WithoutCancel(ctx), deadline.Add(5*time.Second))
	defer finish()
	p, err := a.request(wait, "session/prompt", object{"sessionId": id, "prompt": blocks})
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}
	if err != nil {
		return 0, err
	}
	r.flush()
	// AGY 把命中缓存的部分单独报，加起来才是会话真正的长度。
	u := p.Result.Usage
	return u.InputTokens + u.CachedReadTokens, nil
}
