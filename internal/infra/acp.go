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
	"regexp"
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
		Message string
		Data    json.RawMessage
	}
	Result *struct{ SessionID, StopReason string }
	Params struct {
		SessionID string
		Update    struct {
			SessionUpdate, Title, Kind string
			Content                    json.RawMessage
			Used                       int
		}
		ToolCall struct{ Name string }
		Options  []struct{ Kind, OptionID string }
	}
}

type reply struct {
	text  strings.Builder
	acted bool
	used  int // 会话现在有多长
	doing func(string, bool)
	said  func(string)
}

func (r *reply) flush() {
	if text := strings.TrimSpace(r.text.String()); text != "" {
		r.said(text)
	}
	r.text.Reset()
}

// 一个会话能动什么。
const (
	Guest  = "guest"  // 上网查，用她自己的工具，碰不到这台机器
	Owner  = "owner"  // 跑命令、改文件，都不再问，也用她自己的工具
	Life   = "life"   // 她自己的生活和项目，独立于聊天与后台工单
	Work   = "work"   // 跟 Owner 一样放开，但没有她的工具，后台干活用
	Core   = "core"   // 只写这次核心改动的工作区
	Review = "review" // 只读交付的差异和实跑记录
	Plan   = "plan"   // 只读眼前这份代码，给 Neon 出方案
)

// ACP 是一家模型的一个进程，一家一种权限一个。
type ACP struct {
	requests[packet]
	vendor, role string
	agents       *Agents
	Backup       bool
	writer       *json.Encoder
	writing      sync.Mutex
	opening      sync.Mutex
	replies      sync.Map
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

func (g *Agents) Get(model, role string) (*ACP, error) {
	return g.get(model, role, false)
}

func (g *Agents) get(model, role string, backup bool) (*ACP, error) {
	a := &ACP{vendor: vendor(model), role: role, agents: g, Backup: backup}
	key := a.vendor + role
	if backup {
		key += "/backup"
	}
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
	a.closed = make(chan struct{})
	err := a.start(g.Home)
	if err == nil {
		s.acp = a
	}
	return a, err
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
		if a.role == Life || a.role == Core || a.role == Review {
			dir = filepath.Join(home, "codex-"+a.role)
		}
		config, err := a.codex(dir)
		if err != nil {
			return err
		}
		cmd = exec.Command(filepath.Join(bin, "codex-acp"))
		cmd.Env = append(os.Environ(), "CODEX_HOME="+dir, "CODEX_CONFIG="+string(config))
	default:
		if err := a.profile(nil); err != nil {
			return err
		}
		args := []string{"acp", "--disable-telemetry", "--include-default-customizations=false"}
		if a.role == Guest || a.role == Plan {
			args = append(args, "--sandbox")
		}
		cmd = exec.Command("agy", append(args, "--agent", "soyo-"+a.role)...)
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
	if _, err = a.request(ctx, "initialize", object{
		"protocolVersion": 1, "clientCapabilities": object{"session": object{"notices": object{}}}, // 声明了这个，Claude 那边的旁白才不混进她的话里
	}); err != nil {
		cmd.Process.Kill()
	}
	return err
}

func coreProfile(dir string) error {
	// 候选代码由受限试跑进程执行，开发模型只交付工作树的文件。
	profile := fmt.Sprintf(`default_permissions = "soyo-core"
approval_policy = "never"
[permissions.soyo-core.filesystem]
":minimal" = "read"
"/opt/homebrew" = "read"
%q = "deny"
[permissions.soyo-core.filesystem.":workspace_roots"]
"." = "write"
".git" = "deny"
`, filepath.Dir(dir))
	return os.WriteFile(filepath.Join(dir, "config.toml"), []byte(profile), 0600)
}

// 生活保留终端和网络，启动文件和宿主 Git 配置不可改。
func lifeProfile(dir string) error {
	home := filepath.Dir(dir)
	profile := fmt.Sprintf(`default_permissions = "soyo-life"
approval_policy = "never"
[permissions.soyo-life.filesystem]
":root" = "read"
":tmpdir" = "write"
":slash_tmp" = "write"
"~/.codex" = "deny"
"~/.ssh" = "deny"
"~/.gemini" = "deny"
"~/.claude" = "deny"
"~/.config/gh" = "read"
"~/Library/Keychains" = "deny"
%q = "deny"
%q = "write"
%q = "read"
[permissions.soyo-life.network]
enabled = true
`, home, filepath.Join(home, "life"), filepath.Join(home, "repo"))
	return os.WriteFile(filepath.Join(dir, "config.toml"), []byte(profile), 0600)
}

// codex 给 Codex 单独一个家，只借本人的登录，不带进本人的钩子、MCP 和全局说明。
func (a *ACP) codex(dir string) ([]byte, error) {
	user, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	if err = os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	for _, name := range []string{"auth.json", "auth.lock"} {
		if err = os.Symlink(filepath.Join(user, ".codex", name), filepath.Join(dir, name)); err != nil && !os.IsExist(err) {
			return nil, err
		}
	}
	if a.role == Core {
		if err := coreProfile(dir); err != nil {
			return nil, err
		}
	} else if a.role == Life {
		if err := lifeProfile(dir); err != nil {
			return nil, err
		}
	}
	config := object{"web_search": "live", "project_doc_fallback_filenames": []string{"CLAUDE.md"}}
	if a.role == Core || a.role == Review {
		config["web_search"] = "disabled"
	}
	if a.role == Guest {
		// 底子换成一句话，不然它总当自己在写代码。能碰到本机的开关全关，越界一律不问直接拒。
		base := filepath.Join(dir, "guest.md")
		if err = os.WriteFile(base, []byte("你在 QQ 群里聊天，照给你的人格来。\n"), 0600); err != nil {
			return nil, err
		}
		config["model_instructions_file"] = base
	}
	if a.role == Guest || a.role == Review {
		off := object{}
		for name := range strings.FieldsSeq("shell_tool unified_exec apps plugins browser_use computer_use multi_agent hooks image_generation view_image goals sleep_tool model_catalog_lookup") {
			off[name] = false
		}
		config["features"] = off
		config["sandbox_mode"], config["approval_policy"] = "read-only", "never"
	}
	if a.role != Work && a.role != Core && a.role != Review {
		// 不然每次用她自己的工具都要先审一遍，群里干脆用不了。没有工具服务的会话带上这条会起不来。
		config["mcp_servers"] = object{"soyo": object{"default_tools_approval_mode": "approve"}}
	}
	return json.Marshal(config)
}

// claude 是给 Claude 的工具名单。不加载本人的设置，也不带 claude.ai 账号上连着的服务。
func (a *ACP) claude() object {
	tools := map[string][]string{
		Guest: {"WebSearch"},
		Owner: {"WebSearch", "WebFetch", "Bash", "Read", "Write", "Edit"},
		Work:  {"WebSearch", "WebFetch", "Bash", "Read", "Write", "Edit"},
	}[a.role]
	allowed := append(tools, "mcp__soyo")
	return object{"claudeCode": object{"options": object{
		"settingSources": []string{}, "strictMcpConfig": true, "tools": tools, "allowedTools": allowed,
	}}}
}

// profile 写 AGY 的档案。工具权限和人格都在这个文件里，正文就是系统提示。
func (a *ACP) profile(persona []byte) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	if a.Backup {
		home = a.agents.backupHome()
	}
	dir := filepath.Join(home, ".gemini/config/agents/soyo-"+a.role)
	if err = os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	tools := "[read_file, write_file, edit_file, run_command, search_web]"
	if a.role == Guest {
		tools = "[search_web]\ncommandExecutionPolicy: \"off\""
	} else if a.role == Plan {
		tools = "[read_file, list_dir, grep_search]\ncommandExecutionPolicy: \"off\""
	}
	head := fmt.Sprintf("---\nname: soyo-%s\ndescription: soyo\nmainAgent: true\nsubagent: false\ntools: %s\n---\n", a.role, tools)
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
			// 动手的时候，前面那句话刚好说完整。
			case "tool_call":
				r.acted = true
				r.flush()
				// AGY 有些版本只给双引号包着的查询标题，MCP 调用则另有工具名。
				search := !strings.HasPrefix(u.Title, "MCP ") && (u.Kind == "search" || u.Title == "WebSearch" || u.Title == "search_web" ||
					a.vendor == "agy" && strings.HasPrefix(u.Title, "\""))
				r.doing(u.Title, search)
			case "usage_update":
				r.used = u.Used
				if a.vendor == "agy" {
					r.flush() // 命令转到后台等着的时候没有下一次动手，靠这个切
				}
			}
		case "session/request_permission":
			kind := "reject_once"
			if active && (a.role == Owner || a.role == Work || a.role == Guest && p.Params.ToolCall.Name == "call_mcp_tool") {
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
	if id != "" {
		method, params["sessionId"] = "session/resume", id
	}
	p, err := a.request(ctx, method, params)
	if err != nil {
		return "", err
	}
	if id == "" {
		id = p.Result.SessionID
	}
	return id, a.model(ctx, id, model)
}

// model 选模型。强度写在方括号里，例如 claude-opus-5-6[high]，只有 Claude 要拆开选。
func (a *ACP) model(ctx context.Context, id, model string) error {
	if a.vendor != "claude" {
		_, err := a.request(ctx, "session/set_model", object{"sessionId": id, "modelId": model})
		return err
	}
	name, effort, _ := strings.Cut(strings.TrimSuffix(model, "]"), "[")
	for _, option := range [][2]string{{"model", name}, {"effort", effort}} {
		if option[1] == "" {
			continue
		}
		if _, err := a.request(ctx, "session/set_config_option", object{"sessionId": id, "configId": option[0], "value": option[1]}); err != nil {
			return err
		}
	}
	return nil
}

// Prompt 返回会话现在有多长。每动一次手叫一声 doing，每说完一句叫一声 said。
func (a *ACP) Prompt(ctx context.Context, id string, blocks []Block, doing func(string, bool), said func(string)) (int, error) {
	a.agents.Busy.Add(1)
	defer a.agents.Busy.Add(-1)
	r := &reply{doing: doing, said: said}
	a.replies.Store(id, r)
	defer a.replies.Delete(id)
	// 同一会话再开工前，给模型五秒确认取消。
	wait, finish := context.WithCancel(context.WithoutCancel(ctx))
	defer finish()
	stop := context.AfterFunc(ctx, func() {
		time.AfterFunc(5*time.Second, finish)
		if err := a.write(object{"method": "session/cancel", "params": object{"sessionId": id}}); err != nil {
			log.Print(err)
		}
	})
	defer stop()
	p, err := a.request(wait, "session/prompt", object{"sessionId": id, "prompt": blocks})
	if ctx.Err() != nil {
		return 0, ctx.Err()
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

var (
	quota   = regexp.MustCompile(`(?i)quota|hit your .*limit`)
	resetIn = regexp.MustCompile(`Resets in (\w+)`)
	resetAt = regexp.MustCompile(`(?:resets|try again at) ([^.({]+)`)
)

// SwitchAGY 只在额度耗尽且没动过工具时允许换号重开。
type SwitchAGY struct{ error }

func (s SwitchAGY) Unwrap() error { return s.error }

// spent 把额度用完的英文提示换成一句中文，原话只进日志。别的错照旧。
func (a *ACP) spent(err error, acted bool) error {
	raw := err.Error()
	if !quota.MatchString(raw) {
		return err
	}
	log.Print(raw)
	until := time.Unix(0, 0)
	text := "额度用完了"
	if m := resetIn.FindStringSubmatch(raw); m != nil {
		if d, err := time.ParseDuration(m[1]); err == nil {
			until = time.Now().Add(d)
			text += until.Format("，1月2日 15:04 恢复")
		}
	} else if m := resetAt.FindStringSubmatch(raw); m != nil {
		text += "，" + strings.TrimSpace(m[1]) + " 恢复"
	}
	if a.vendor != "agy" {
		return errors.New(text)
	}
	g := a.agents
	if _, err := os.Stat(g.backupHome()); os.IsNotExist(err) {
		return errors.New(text)
	} else if err != nil {
		return err
	}
	if a.Backup {
		g.backup.Store(until.UnixNano())
		text = "AGY 备用号" + text
	} else {
		g.primary.Store(until.UnixNano())
		text = "AGY 主号" + text
	}
	if !acted {
		return SwitchAGY{errors.New(text)}
	}
	return errors.New(text)
}
