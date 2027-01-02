package infra

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
		return zero, errors.New("连接断了")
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
		Code    int
		Message string
		Data    json.RawMessage
	}
	Result *struct {
		ProtocolVersion                  int
		ConfigOptions                    []struct{ ConfigID, Category string }
		SessionID, StopReason, MessageID string
	}
	Params struct {
		SessionID string
		Update    update
		Subject   struct {
			Type     string
			ToolCall struct{ Name string }
		}
		ToolCall struct{ Name string }
		Options  []struct{ Kind, OptionID string }
	}
}

type update struct {
	SessionUpdate, Name, Title, Kind, MessageID, ToolCallID, SessionID, CursorID string
	Content, State, Capabilities, Used                                           json.RawMessage
	Anchor                                                                       struct{ Type, MessageID, Position string }
	Background                                                                   []json.RawMessage
	StopReason                                                                   string
	Error                                                                        *struct{ Message string }
}

// Claude 的 WebSearch 报为 fetch，展示标题带查询词。MCP 查询由聊天入口单独计数。
func (u update) search() bool {
	return !strings.HasPrefix(u.Title, "MCP ") && (u.Name == "WebSearch" || u.Kind == "search" || u.Title == "WebSearch" || u.Title == "search_web")
}

type reply struct {
	mu      sync.Mutex
	ctx     context.Context
	request int64
	text    strings.Builder
	acted   bool
	used    int // 会话现在有多长
	doing   func(string, bool)
	said    func(string)
}

func (r *reply) flush() {
	if text := strings.TrimSpace(r.text.String()); text != "" {
		r.said(text)
	}
	r.text.Reset()
}

// ACP 是一家模型的一个进程，一家一种权限一个。
type ACP struct {
	requests[packet]
	vendor   string
	access   Profile
	agents   *Agents
	Backup   bool
	writer   *json.Encoder
	writing  sync.Mutex
	opening  sync.Mutex
	replies  sync.Map
	v2       atomic.Bool
	sessions sync.Map // 根及其子会话 ID → 同一 session
}

type object map[string]any

// Agents 管这些进程：第一次用到才起，断了下次用到再起。
type Agents struct {
	Home            string
	Busy            atomic.Int64 // 有几处正忙着，全闲下来才能换版
	seats           sync.Map
	primary, backup atomic.Int64
}

type seat struct {
	sync.Mutex
	acp *ACP
}

func (g *Agents) Get(model string, access Profile) (*ACP, error) {
	return g.get(model, access, false)
}

func (g *Agents) get(model string, access Profile, backup bool) (*ACP, error) {
	if access.CodexOnly && vendor(model) != "codex" {
		return nil, errors.New("该权限配置需要 Codex")
	}
	key := struct {
		vendor  string
		profile Profile
		backup  bool
	}{vendor(model), access, backup}
	v, _ := g.seats.LoadOrStore(key, &seat{})
	s := v.(*seat)
	s.Lock()
	defer s.Unlock()
	if s.acp != nil {
		select {
		case <-s.acp.closed:
		default:
			return s.acp, nil
		}
	}
	a := &ACP{vendor: key.vendor, access: access, agents: g, Backup: backup}
	a.closed = make(chan struct{})
	if err := a.start(g.Home); err != nil {
		return nil, err
	}
	s.acp = a
	return a, nil
}

func vendor(model string) string {
	switch {
	case strings.HasPrefix(model, "claude-"):
		return "claude"
	case strings.HasPrefix(model, "gpt-"):
		return "codex"
	}
	return "agy"
}

func (a *ACP) start(home string) error {
	bin := filepath.Join(home, "acp/node_modules/.bin")
	var cmd *exec.Cmd
	switch a.vendor {
	case "claude":
		cmd = exec.Command(filepath.Join(bin, "claude-agent-acp"))
	case "codex":
		dir := filepath.Join(home, "codex")
		if a.access.Files != FullAccess {
			dir = filepath.Join(home, "codex-"+a.access.Name)
		}
		config, err := a.codex(dir)
		if err != nil {
			return err
		}
		cmd = exec.Command(filepath.Join(bin, "codex-acp"))
		env := os.Environ()
		if a.access.Files == IsolatedHome {
			// 生活用 gh 自己的登录，不继承宿主的令牌、SSH 代理或额外工具配置。
			life, user := filepath.Join(home, "life"), os.Getenv("HOME")
			env = []string{
				"HOME=" + user, "LANG=" + os.Getenv("LANG"), "TMPDIR=" + filepath.Join(life, ".tmp"),
				"PATH=/opt/homebrew/bin:/Library/Developer/CommandLineTools/usr/bin:" + os.Getenv("PATH"),
				"GH_CONFIG_DIR=" + filepath.Join(user, ".config", "gh"), "GIT_CONFIG_GLOBAL=" + filepath.Join(life, ".gitconfig"),
				"XDG_CONFIG_HOME=" + filepath.Join(life, ".config"), "XDG_CACHE_HOME=" + filepath.Join(life, ".cache"), "XDG_STATE_HOME=" + filepath.Join(life, ".state"),
			}
		}
		cmd.Env = append(env, "CODEX_HOME="+dir, "CODEX_CONFIG="+string(config))
	default:
		if err := a.profile(nil); err != nil {
			return err
		}
		args := []string{"acp", "--disable-telemetry", "--include-default-customizations=false"}
		if !a.access.Shell {
			args = append(args, "--sandbox")
		}
		cmd = exec.Command("agy", append(args, "--agent", "soyo-"+a.access.Name)...)
		if a.Backup {
			cmd.Env = append(os.Environ(), "HOME="+a.agents.backupHome())
		}
	}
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
		log.Printf("%s 的进程断了：%v", a.vendor, a.read(json.NewDecoder(out)))
		close(a.closed)
		cmd.Process.Kill()
		cmd.Wait()
	}()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err = a.initialize(ctx); err != nil {
		cmd.Process.Kill()
	}
	return err
}

func (a *ACP) initialize(ctx context.Context) error {
	p, err := a.request(ctx, "initialize", object{
		"protocolVersion": 2, "info": object{"name": "soyo", "version": "1"},
		"capabilities":       object{"session": object{"rewind": object{}}},
		"clientCapabilities": object{"session": object{"notices": object{}}},
	})
	if err != nil {
		return err
	}
	v := p.Result.ProtocolVersion
	if v != 1 && v != 2 {
		return fmt.Errorf("不支持 ACP 版本 %d", v)
	}
	a.v2.Store(v == 2)
	return nil
}

func (a *ACP) write(msg object) error {
	a.writing.Lock()
	defer a.writing.Unlock()
	select {
	case <-a.closed:
		return errors.New("连接断了")
	default:
	}
	msg["jsonrpc"] = "2.0"
	return a.writer.Encode(msg)
}

// 读循环先摘掉已答复的请求，再唤醒 Prompt。迟到的 update 和授权不能只认会话号。
func (a *ACP) pending(r *reply) bool {
	if r == nil || r.ctx.Err() != nil {
		return false
	}
	_, ok := a.waiting.Load(r.request)
	return ok
}

func (a *ACP) update(r *reply, p packet) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !a.pending(r) {
		return nil
	}
	u := p.Params.Update
	switch u.SessionUpdate {
	case "agent_message_chunk":
		var chunk Block
		if err := json.Unmarshal(u.Content, &chunk); err != nil {
			return err
		}
		r.text.WriteString(chunk.Text)
	// 动手的时候，前面那句话刚好说完整。
	case "tool_call":
		r.acted = true
		r.flush()
		// AGY 有些版本只给双引号包着的查询标题，MCP 调用则另有工具名。
		search := u.search() || a.vendor == "agy" && strings.HasPrefix(u.Title, "\"")
		r.doing(u.Title, search)
	case "usage_update":
		if len(u.Used) == 0 {
			return nil
		}
		if err := json.Unmarshal(u.Used, &r.used); err != nil {
			return err
		}
		if a.vendor == "agy" {
			r.flush() // 命令转到后台等着的时候没有下一次动手，靠这个切
		}
	}
	return nil
}

func (a *ACP) read(d *json.Decoder) error {
	for {
		var p packet
		if err := d.Decode(&p); err != nil {
			return err
		}
		b, _ := a.replies.Load(p.Params.SessionID)
		r, _ := b.(*reply)
		switch p.Method {
		case "":
			id, err := strconv.ParseInt(string(p.ID), 10, 64)
			if err != nil {
				return err
			}
			a.answer(id, p)
		case "session/update":
			if a.v2.Load() {
				a.receive(p.Params.SessionID, p.Params.Update)
			} else if r != nil {
				if err := a.update(r, p); err != nil {
					return err
				}
			}
		case "session/request_permission":
			kind := "reject_once"
			active, name := a.pending(r), p.Params.ToolCall.Name
			if a.v2.Load() {
				active, name = a.active(p.Params.SessionID), ""
				if p.Params.Subject.Type == "tool_call" {
					name = p.Params.Subject.ToolCall.Name
				}
			}
			if active && (a.access.Files == FullAccess || a.access.MCP && name == "call_mcp_tool") {
				kind = "allow_once"
			}
			outcome := object{"outcome": "cancelled"}
			for _, opt := range p.Params.Options {
				if opt.Kind == kind {
					outcome = object{"outcome": "selected", "optionId": opt.OptionID}
					break
				}
			}
			if err := a.write(object{"id": p.ID, "result": object{"outcome": outcome}}); err != nil {
				return err
			}
		default:
			if p.ID != nil {
				if err := a.write(object{"id": p.ID, "error": object{"code": -32601, "message": "Method not found"}}); err != nil {
					return err
				}
			}
		}
	}
}

func (a *ACP) request(ctx context.Context, method string, params object) (packet, error) {
	if err := ctx.Err(); err != nil {
		return packet{}, err
	}
	p, err := a.call(ctx, func(id int64) error { return a.write(object{"id": id, "method": method, "params": params}) })
	if err != nil {
		return p, err
	}
	return p, p.check(method)
}

func (p packet) check(method string) error {
	if p.Error != nil {
		return fmt.Errorf("%s: %s %s", method, p.Error.Message, p.Error.Data)
	}
	if p.Result == nil {
		return fmt.Errorf("%s: 缺少结果", method)
	}
	return nil
}

func servers(url string) []object {
	if url == "" {
		return []object{}
	}
	return []object{{"type": "http", "name": "soyo", "url": url, "headers": []string{}}}
}

// Open 新开一个会话，给了 id 就接着原来那个。
func (a *ACP) Open(ctx context.Context, id, dir, model, url string, persona []byte) (string, error) {
	params := object{"cwd": dir, "mcpServers": servers(url)}
	text := []Block{{Type: "text", Text: string(persona)}}
	switch a.vendor {
	case "claude":
		params["systemPrompt"] = object{"mode": "override", "content": text}
		params["_meta"] = a.claude()
	case "codex":
		params["systemPrompt"] = object{"mode": "append", "content": text}
	default:
		// AGY 开会话时重读档案，所以改人格不用重启，但写档案和开会话不能被别的聊天插进来。
		a.opening.Lock()
		defer a.opening.Unlock()
		if err := a.profile(persona); err != nil {
			return "", err
		}
	}
	method := "session/new"
	var s *session
	if id != "" {
		method, params["sessionId"] = "session/resume", id
		if a.v2.Load() {
			s = a.session(id)
			if s.id != id || !s.op.TryLock() {
				return "", errors.New("不能接管子会话或忙碌的会话")
			}
			defer s.op.Unlock()
			s.Lock()
			a.reset(s)
			s.Unlock()
		} else if a.NeedsResume(id) {
			return "", errors.New("上一轮停止未确认")
		}
	}
	p, err := a.request(ctx, method, params)
	if err != nil {
		return "", err
	}
	if id == "" {
		id = p.Result.SessionID
	}
	if id == "" {
		return "", errors.New("ACP 缺少会话号")
	}
	if a.v2.Load() {
		if s == nil {
			s = a.session(id)
			if s.id != id || !s.op.TryLock() {
				return "", errors.New("ACP 返回了已占用的会话号")
			}
			defer s.op.Unlock()
		}
		s.Lock()
		if method == "session/new" && s.State == "" {
			s.State = "idle"
		}
		s.closed = s.busy()
		s.Unlock()
		if s.closed {
			return "", errors.New("会话仍有工作或状态未知，未投递消息")
		}
	}
	return id, a.model(ctx, id, model, p)
}

// model 选模型。强度写在方括号里，例如 claude-opus-5-6[high]，v2 和 Claude 拆开选。
func (a *ACP) model(ctx context.Context, id, model string, p packet) error {
	if !a.v2.Load() && a.vendor != "claude" {
		_, err := a.request(ctx, "session/set_model", object{"sessionId": id, "modelId": model})
		return err
	}
	name, effort, _ := strings.Cut(strings.TrimSuffix(model, "]"), "[")
	for _, opt := range [][3]string{{"model", "model", name}, {"effort", "thought_level", effort}} {
		key, category, value := opt[0], opt[1], opt[2]
		if value == "" {
			continue
		}
		if a.v2.Load() {
			key = ""
			for _, opt := range p.Result.ConfigOptions {
				if opt.Category == category {
					key = opt.ConfigID
					break
				}
			}
			if key == "" {
				return fmt.Errorf("模型未提供 %s 选项", category)
			}
		}
		params := object{"sessionId": id, "configId": key, "value": value}
		if a.v2.Load() {
			params["type"] = "id"
		}
		result, err := a.request(ctx, "session/set_config_option", params)
		if err != nil {
			return err
		}
		if result.Result.ConfigOptions != nil {
			p = result
		}
	}
	return nil
}

// Prompt 返回会话现在有多长。每动一次手叫一声 doing，每说完一句叫一声 said。
func (a *ACP) Prompt(ctx context.Context, id string, blocks []Block, doing func(string, bool), said func(string)) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	a.agents.Busy.Add(1)
	defer a.agents.Busy.Add(-1)
	r := &reply{ctx: ctx, doing: doing, said: said}
	if a.v2.Load() {
		return a.prompt2(id, r, blocks)
	}
	defer a.replies.CompareAndDelete(id, r)
	wait, finish := context.WithCancel(context.WithoutCancel(ctx))
	defer finish()
	var stop func() bool
	sent := make(chan struct{})
	p, err := a.call(wait, func(seq int64) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		r.request = seq
		if _, busy := a.replies.LoadOrStore(id, r); busy {
			return errors.New("该会话上一轮还没结束")
		}
		params := object{"sessionId": id, "prompt": blocks}
		if err := a.write(object{"id": seq, "method": "session/prompt", "params": params}); err != nil {
			return err
		}
		// 取消只能跟在本轮请求之后，并在下一轮开始前发完。
		stop = context.AfterFunc(ctx, func() {
			defer close(sent)
			time.AfterFunc(5*time.Second, finish)
			if _, ok := a.waiting.Load(seq); ok {
				if err := a.write(object{"method": "session/cancel", "params": object{"sessionId": id}}); err != nil {
					log.Print(err)
				}
			}
		})
		return nil
	})
	if stop != nil && !stop() {
		<-sent
	}
	// 超时退出也要等读循环里已经开始的回调收尾。
	r.mu.Lock()
	defer r.mu.Unlock()
	if ctx.Err() != nil {
		if stop != nil && (err != nil || p.Result == nil || p.Result.StopReason == "") {
			a.replies.CompareAndSwap(id, r, (*reply)(nil))
			return 0, errors.New("无法确认模型已停止")
		}
		return 0, ctx.Err()
	}
	if err == nil {
		err = p.check("session/prompt")
	}
	// 额度用完、出错、拒答，三家都把英文提示当成她的话吐出来，所以没正常收尾的，剩下那句不要。
	// AGY 出了事也说正常收尾，但它自己的话后面都跟着一次用量，提示后面没有。
	left := strings.TrimSpace(r.text.String())
	switch {
	case err != nil:
		return 0, a.spent(err, r.acted)
	case p.Result.StopReason != "end_turn":
		return 0, fmt.Errorf("模型没说完：%s %s", p.Result.StopReason, left)
	case a.vendor == "agy" && left != "":
		return 0, a.spent(errors.New(left), r.acted)
	}
	r.flush()
	return r.used, nil
}
