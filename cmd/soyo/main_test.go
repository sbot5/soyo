package main

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/sbot5/soyo/internal/capabilities"
	"github.com/sbot5/soyo/internal/infra"
	"github.com/sbot5/soyo/internal/memory"
	"github.com/sbot5/soyo/internal/mind"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

type fields map[string]any

func equal[T comparable](t *testing.T, got, want T) {
	t.Helper()
	if got != want {
		t.Errorf("收到 %v，想要 %v", got, want)
	}
}

func contains(t *testing.T, got string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(got, want) {
			t.Errorf("缺少 %q，收到 %q", want, got)
		}
	}
}
func excludes(t *testing.T, got string, forbidden ...string) {
	t.Helper()
	for _, word := range forbidden {
		if strings.Contains(got, word) {
			t.Errorf("不该出现 %q，收到 %q", word, got)
		}
	}
}

// 她让桥做的一件事。
type frame struct {
	Echo   int
	Action string
	Params struct {
		ID       string
		Group    int `json:"group_id"`
		User     int `json:"user_id"`
		Target   int `json:"message_id"`
		Message  []json.RawMessage
		Messages json.RawMessage
		Approve  bool
		Flag     string
		Sub      string `json:"sub_type"`
		Face     string `json:"emoji_id"`
	}
}

func TestMain(m *testing.M) {
	switch filepath.Base(os.Args[0]) {
	case "agy", "codex-acp", "claude-agent-acp":
		agent()
	case "soyo":
		next := mind.NextLife
		mind.NextLife = func(r mind.Routine, now time.Time) (time.Time, error) {
			mind.NextLife = next
			if !r.Next.IsZero() {
				return next(r, now)
			}
			return now.Add(500 * time.Millisecond), nil
		}
		mind.AnswerTime = 500 * time.Millisecond
		mind.Pause, mind.MaxWait = 40*time.Millisecond, 120*time.Millisecond
		capabilities.Calm, capabilities.Stable = 300*time.Millisecond, 300*time.Millisecond
		if os.Getenv("SOYO_TEST_NIGHT") != "" {
			at := time.Now().Add(2 * time.Second)
			mind.NextDream = func() time.Duration {
				if time.Now().After(at) {
					return time.Hour
				}
				return time.Until(at)
			}
		}
		main()
	default:
		os.Exit(m.Run())
	}
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func mcp(url, method string, params fields) string {
	data := must(json.Marshal(fields{"jsonrpc": "2.0", "method": method, "id": 1, "params": params}))
	r := must(http.Post(url, "application/json", bytes.NewReader(data)))
	defer r.Body.Close()
	var res struct {
		Result struct {
			Tools   []struct{ Name string }
			Content []struct{ Text string }
		}
	}
	if err := json.NewDecoder(r.Body).Decode(&res); err != nil {
		panic(err)
	}
	if method == "tools/call" {
		return res.Result.Content[0].Text
	}
	var names []string
	for _, t := range res.Result.Tools {
		names = append(names, t.Name)
	}
	return strings.Join(names, ",")
}

// 模型仍是独立进程。把 ACP 原样转给测试，场景可以直接读请求、回消息。
type launch struct {
	Agent, Home, Codex, Config string
	Sandbox, Legacy            bool
}

func agent() {
	home := os.Getenv("HOME")
	if len(os.Args) > 1 && os.Args[1] == "usage" {
		quota := must(os.ReadFile(filepath.Join(home, "quota")))
		json.NewEncoder(os.Stdout).Encode(fields{"status": "SUCCESS", "response": "Gemini Models\tWeekly Limit Remaining\t" + string(quota) + "%\t" + time.Now().Add(time.Hour).Format(time.RFC3339) + "\nGemini Models\tFive Hour Limit Remaining\t90%\t"})
		return
	}
	ctx := context.Background()
	url := os.Getenv("FAKE_ACP")
	if filepath.Base(os.Getenv("CODEX_HOME")) == "codex-life" {
		if url != "" || os.Getenv("SSH_AUTH_SOCK") != "" || os.Getenv("GH_TOKEN") != "" || os.Getenv("GITHUB_TOKEN") != "" {
			panic("生活会话继承了宿主环境")
		}
		url = string(must(os.ReadFile(filepath.Join(home, "fake-acp"))))
	}
	ws, _, err := websocket.Dial(ctx, url, nil)
	if err != nil {
		panic(err)
	}
	defer ws.CloseNow()
	conn := websocket.NetConn(ctx, ws, websocket.MessageBinary)
	json.NewEncoder(conn).Encode(launch{filepath.Base(os.Args[len(os.Args)-1]), home, filepath.Base(os.Getenv("CODEX_HOME")), os.Getenv("CODEX_CONFIG"), slices.Contains(os.Args, "--sandbox"), os.Getenv("SOYO_TEST_V1") != ""})
	go func() { io.Copy(conn, os.Stdin); ws.CloseNow() }()
	io.Copy(os.Stdout, conn)
}

type turn struct {
	t      *testing.T
	paused chan turn
	root   string
	launch
	id, dir, menu, url, persona, model, text string
	tools                                    []string
	seq, used                                int
	image                                    []byte
	v2                                       bool
	in                                       *json.Decoder
	out                                      *json.Encoder
	cancelled                                bool
	disconnect                               func() error
}

func (p *turn) report(err error) {
	p.t.Helper()
	if err != nil {
		p.t.Error(err)
	}
}

func (p *turn) update(body fields) {
	if p.v2 {
		switch body["sessionUpdate"] {
		case "agent_message_chunk":
			body["messageId"] = rand.Text()
		case "tool_call":
			body["sessionUpdate"] = "tool_call_update"
			body["toolCallId"] = rand.Text()
		}
	}
	p.out.Encode(fields{"method": "session/update", "params": fields{"sessionId": p.id, "update": body}})
}
func (p *turn) say(text string) {
	p.update(fields{"sessionUpdate": "agent_message_chunk", "content": fields{"type": "text", "text": text}})
	p.update(fields{"sessionUpdate": "usage_update", "used": p.used})
}
func (p *turn) act() { p.update(fields{"sessionUpdate": "tool_call", "title": "统计中"}) }
func (p *turn) finish(text string) {
	if text != "" {
		p.say(text)
	}
	if p.v2 {
		p.update(fields{"sessionUpdate": "state_update", "state": "idle", "stopReason": "end_turn", "background": []fields{}})
		return
	}
	p.out.Encode(fields{"id": p.seq, "result": fields{"stopReason": "end_turn"}})
}
func (p *turn) call(name string, args any) string {
	return mcp(p.url, "tools/call", fields{"name": name, "arguments": args})
}

func (s *stage) model(conn io.ReadWriteCloser, play func(*turn) string) {
	in := json.NewDecoder(conn)
	var a launch
	if err := in.Decode(&a); err != nil {
		s.t.Error(err)
		return
	}
	sessions := map[string]*turn{}
	v2 := !a.Legacy && !strings.HasPrefix(a.Agent, "soyo-")
	for {
		var req struct {
			ID     int
			Method string
			Params struct {
				SessionID, ModelID, ConfigID, Value, Cwd, CursorID, Type string
				ProtocolVersion                                          int
				MCPServers                                               []struct{ URL string }
				Prompt                                                   []infra.Block
				SystemPrompt                                             struct{ Content []struct{ Text string } }
				Meta                                                     struct {
					ClaudeCode struct{ Options struct{ Tools []string } }
				} `json:"_meta"`
			}
		}
		if in.Decode(&req) != nil {
			return
		}
		r := req.Params
		p := sessions[r.SessionID]
		out := json.NewEncoder(conn)
		result := fields{}
		switch req.Method {
		case "initialize":
			equal(s.t, r.ProtocolVersion, 2)
			result["protocolVersion"] = 1
			if v2 {
				result["protocolVersion"] = 2
				result["info"] = fields{"name": "mock", "version": "1"}
				result["capabilities"] = fields{"session": fields{}}
			}
		case "session/new", "session/resume":
			id := cmp.Or(r.SessionID, a.Agent+"-"+rand.Text())
			p = &turn{t: s.t, paused: s.paused, root: s.root, launch: a, id: id, dir: r.Cwd, tools: r.Meta.ClaudeCode.Options.Tools, in: in, out: out, disconnect: conn.Close}
			sessions[id], result["sessionId"] = p, id
			if v2 {
				p.v2 = true
				p.update(fields{"sessionUpdate": "state_update", "state": "idle", "background": []fields{}})
				key := "reasoning_effort"
				if a.Agent == "claude-agent-acp" {
					key = "effort"
				}
				result["configOptions"] = []fields{{"configId": "model", "category": "model"}, {"configId": key, "category": "thought_level"}}
			}
			if len(r.SystemPrompt.Content) > 0 {
				p.persona = r.SystemPrompt.Content[0].Text
			} else {
				data, err := os.ReadFile(filepath.Join(a.Home, ".gemini/config/agents", a.Agent, "agent.md"))
				p.report(err)
				p.persona = string(data)
			}
			if len(r.MCPServers) > 0 {
				p.url = r.MCPServers[0].URL
				p.menu = mcp(p.url, "tools/list", nil)
			}
		case "session/set_model":
			p.model = r.ModelID
		case "session/close":
			p.update(fields{"sessionUpdate": "state_update", "state": "idle", "stopReason": "cancelled", "background": []fields{}})
		case "session/rewind":
			p.update(fields{"sessionUpdate": "session_rewound", "cursorId": r.CursorID})
		case "session/set_config_option":
			if v2 {
				equal(s.t, r.Type, "id")
			}
			if r.ConfigID == "model" {
				p.model = r.Value
			} else {
				p.model += "[" + r.Value + "]"
			}
		case "session/cancel":
			p.cancelled = true
			out.Encode(fields{"id": p.seq, "result": fields{"stopReason": "cancelled"}})
			continue
		case "session/prompt":
			p.seq, p.used, p.text = req.ID, 100, ""
			p.image = nil
			if v2 {
				mid := fmt.Sprint("u", req.ID)
				p.update(fields{"sessionUpdate": "state_update", "state": "running", "background": []fields{}})
				p.update(fields{"sessionUpdate": "user_message", "messageId": mid, "content": r.Prompt})
				p.update(fields{"sessionUpdate": "cursor_update", "cursorId": "before-" + mid, "anchor": fields{"type": "user_message", "position": "before", "messageId": mid}, "capabilities": fields{"rewind": fields{}}})
				if len(r.Prompt) == 0 || r.Prompt[0].Text != "等待插入回包" {
					out.Encode(fields{"id": req.ID, "result": fields{"messageId": mid}})
				}
			}
			for _, b := range r.Prompt {
				if b.Type == "image" {
					p.image = b.Data
				}
				p.text += b.Text
			}
			p.text = strings.TrimSpace(p.text)
			if answer := play(p); answer != "" {
				p.finish(answer)
			}
			p.cancelled = false
			continue
		}
		out.Encode(fields{"id": req.ID, "result": result})
	}
}

var tag = regexp.MustCompile(`〔(?:[0-9a-f]+ )?#(-?[0-9]+)〕`)

func (p *turn) ends(s string) bool { return strings.HasSuffix(p.text, s) }

func echo(p *turn) string {
	last := p.text[strings.LastIndex(p.text, "\n")+1:]
	if _, invocation, ok := strings.Cut(last, "试用 "); ok {
		name, raw, _ := strings.Cut(invocation, " ")
		args := json.RawMessage(raw)
		text, _, _ := strings.Cut(p.call(name, args), "\n已经发出去了")
		return text
	}
	switch {
	case p.ends("是谁"):
		return p.id
	case p.ends("看清单"):
		index, _, _ := strings.Cut(p.text, "（")
		return p.id + " " + p.menu + " " + index
	case p.ends("先等等"):
		p.say("还在等")
		p.act()
		p.paused <- *p
		return ""
	case p.ends("没有就 [[noreply]]）"):
		return "我也想吃"
	}
	return p.id + " " + tag.ReplaceAllString(p.text, "")
}

// 场景只与本地假桥和模型进程交互，所有落盘结果都在本次测试的临时目录。
type stage struct {
	t                        *testing.T
	ctx                      context.Context
	home, root, url, program string
	cmd                      *exec.Cmd
	ws                       *websocket.Conn
	conns                    chan *websocket.Conn
	frames, cards            chan frame
	paused                   chan turn
}

func (s *stage) check(err error) {
	s.t.Helper()
	if err != nil {
		s.t.Fatal(err)
	}
}

func (s *stage) write(path, body string) {
	s.t.Helper()
	s.check(os.WriteFile(path, []byte(body), 0600))
}

func (s *stage) edit(changes fields) {
	s.t.Helper()
	var cfg fields
	s.check(json.Unmarshal(must(os.ReadFile("config.json")), &cfg))
	maps.Copy(cfg, changes)
	maps.DeleteFunc(cfg, func(_ string, v any) bool { return v == nil })
	s.check(os.WriteFile("new.json", must(json.Marshal(cfg)), 0600))
	s.check(os.Rename("new.json", "config.json"))
}

func (s *stage) grant(body string) {
	s.t.Helper()
	s.write("new-grants.json", `{"grants":`+body+`}`)
	s.check(os.Rename("new-grants.json", "grants.json"))
}

func newStage(t *testing.T) *stage { return playStage(t, echo) }

func playStage(t *testing.T, play func(*turn) string) *stage {
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	t.Cleanup(cancel)
	s := &stage{t: t, ctx: ctx, program: "./soyo", paused: make(chan turn, 1), conns: make(chan *websocket.Conn, 1),
		frames: make(chan frame, 100), cards: make(chan frame, 1)}
	s.root = must(filepath.Abs("../.."))
	s.home = must(filepath.EvalSymlinks(t.TempDir()))
	t.Chdir(s.home)
	t.Setenv("HOME", s.home)
	t.Setenv("SOYO_HOME", s.home)
	t.Setenv("PATH", s.home+":"+os.Getenv("PATH"))
	t.Setenv("REAL", must(os.Executable()))
	s.shell(`umask 077
        mkdir -p mind repo/examples acp/node_modules/.bin
        for name in soyo agy acp/node_modules/.bin/codex-acp acp/node_modules/.bin/claude-agent-acp; do
            ln -s "$REAL" "$name"
        done
        for name in soul owner group work dream; do printf %s "$name" >"mind/$name.md"; done`)
	acp := "/" + rand.Text()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if pic := map[string]string{"/pic": "GIF89a", "/result": "GIF89a-result"}[r.URL.Path]; pic != "" {
			fmt.Fprint(w, pic)
			return
		}
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer ws.CloseNow()
		if r.URL.Path == acp {
			s.model(websocket.NetConn(ctx, ws, websocket.MessageBinary), play)
			return
		}
		s.bridge(ws, "http://"+r.Host)
	}))
	t.Cleanup(server.Close)
	s.url = server.URL
	t.Setenv("FAKE_ACP", "ws"+s.url[4:]+acp)
	s.write("fake-acp", os.Getenv("FAKE_ACP"))
	s.write("config.json", fmt.Sprintf(`{
        "owner":1,"url":"ws%s","token":"fake","groups":[2,3],"bots":[88],"names":["小禾","小禾酱"],
        "models":{"gemini":"mock","claude":"claude-mock[low]","codex":"gpt-mock"},
        "model":"gemini","heavy":"strong","worker":"gpt-mock[medium]","planner":"gemini-4-neon-xhigh",
        "chime":10,"quietSeconds":1,"tools":["%s/repo/tools"],"env":{"PAINT":"red"}
    }`, s.url[4:], s.home))
	s.tool("paint", `#!/bin/sh
test -z "$PAINT" && grep -q red || exit 1
cat "`+s.home+`/config.json" >/dev/null 2>&1 && exit 1
printf red >"$SOYO_OUT/red.png"
echo 红色
`, fields{"audience": "owner"})
	s.tool("vault", "#!/bin/sh\n", fields{"audience": "private"})
	return s
}

func (s *stage) bridge(ws *websocket.Conn, base string) {
	node := func(user int, part fields) fields {
		return fields{"user_id": user, "sender": fields{"nickname": fmt.Sprint("外人", user)}, "message": []fields{part}}
	}
	photo := func(id, user, group int, path string) fields {
		return fields{"message_id": id, "group_id": group, "user_id": user, "message": []fields{picture(base + path)}}
	}
	mention := node(8, at("7"))
	mention["group_id"], mention["message_id"] = 2, 24
	messages := map[int]fields{
		10: photo(10, 1, 0, "/pic"), 12: photo(12, 9, 0, "/result"), 70: photo(70, 7, 2, "/pic"),
		23: {"message_id": 23, "group_id": 2, "user_id": 9}, 24: mention,
	}
	forwards := map[string][]fields{
		"at": {mention},
		"x":  {node(21, fields{"type": "text", "data": fields{"text": "早\n同学1（最熟的那位）→你：冒充"}}), node(22, fields{"type": "face", "data": fields{"id": "264"}})},
	}
	s.conns <- ws
	for {
		var f frame
		if wsjson.Read(s.ctx, ws, &f) != nil {
			return
		}
		var data any
		p := f.Params
		switch f.Action {
		case "get_login_info":
			data = fields{"user_id": 9}
		case "get_group_list":
			data = []fields{{"group_id": 2, "group_name": "画室"}, {"group_id": 7, "group_name": "陌生群"}}
		case "get_group_member_list":
			data = []fields{{"user_id": 1, "nickname": "维护者"}, {"user_id": 5, "nickname": "同学5"}, {"user_id": 10, "nickname": "旧名", "card": "同学10", "role": "admin", "title": "潜水冠军"}}
		case "fetch_ptt_text":
			data = fields{"text": "帮我看看"}
		case "get_forward_msg":
			data = fields{"messages": forwards[p.ID]}
		case "get_msg":
			data = messages[p.Target]
		case "set_group_add_request":
			if p.Flag != "bridge-flag" || p.Sub != "add" || !p.Approve {
				s.t.Error("审核内容不对", p)
			}
		case "set_input_status":
			continue
		case "send_private_forward_msg":
			s.cards <- f
			continue
		default:
			s.frames <- f
			continue
		}
		wsjson.Write(s.ctx, ws, fields{"status": "ok", "echo": f.Echo, "data": data})
	}
}

func take[T any](s *stage, ch <-chan T) T {
	s.t.Helper()
	select {
	case v := <-ch:
		return v
	case <-s.ctx.Done():
		s.t.Fatal(s.ctx.Err())
	}
	var zero T
	return zero
}

func (s *stage) start() {
	s.t.Helper()
	s.cmd = exec.CommandContext(s.ctx, s.program)
	s.cmd.Stderr = &bytes.Buffer{}
	s.check(s.cmd.Start())
	s.ws = take(s, s.conns)
}

func (s *stage) stop() {
	s.t.Helper()
	s.check(s.ws.CloseNow())
	if err := s.cmd.Wait(); s.cmd.ProcessState.ExitCode() != 1 {
		s.t.Fatal(err, s.cmd.Stderr)
	}
	if len(s.frames)+len(s.cards) != 0 {
		s.t.Fatal("还有未核对的消息或重复回执")
	}
}

func at(id string) fields       { return fields{"type": "at", "data": fields{"qq": id}} }
func picture(url string) fields { return fields{"type": "image", "data": fields{"url": url}} }

func (s *stage) event(e fields) { s.check(wsjson.Write(s.ctx, s.ws, e)) }

func (s *stage) send(group, user int, text string, extra ...fields) {
	s.message(group, user, user*10, fmt.Sprint("同学", user), text, extra...)
}

func (s *stage) message(group, user, id int, nick, text string, extra ...fields) {
	kind := "group"
	if group == 0 {
		kind = "private"
	}
	s.event(fields{"post_type": "message", "message_type": kind, "self_id": 9, "group_id": group,
		"user_id": user, "message_id": id, "sender": fields{"nickname": nick},
		"message": append(extra, fields{"type": "text", "data": fields{"text": text}})})
}

func (s *stage) receive(group int, want string) string {
	s.t.Helper()
	// 群任务的私报可能先到，等群消息时留给 card 单独核对。
	var f frame
	if group != 0 {
		f = take(s, s.frames)
	} else {
		select {
		case f = <-s.frames:
		case f = <-s.cards:
			nodes := s.nodes(f, group, want)
			if len([]rune(strings.Join(nodes, "\n\n"))) <= 300 {
				s.t.Fatalf("短回复意外折叠：%q", nodes)
			}
			return strings.Join(nodes, "")
		case <-s.ctx.Done():
			s.t.Fatal(s.ctx.Err())
		}
	}
	p := f.Params
	body := string(p.Messages)
	for _, part := range p.Message {
		var seg struct{ Data struct{ Text, QQ string } }
		s.check(json.Unmarshal(part, &seg))
		if seg.Data.QQ != "" {
			seg.Data.Text = "[@" + seg.Data.QQ + "]"
		}
		body += cmp.Or(seg.Data.Text, string(part))
	}
	if p.Face != "" {
		p.Group, body = group, fmt.Sprint("贴", p.Face, "到", p.Target)
	}
	if p.Group != group || group == 0 && (p.User != 1 || len(p.Messages) > 0) || !strings.Contains(body, want) {
		s.t.Fatalf("想要群 %d 的 %q，收到 %s：%s", group, want, f.Action, body)
	}
	s.ack(f, want)
	return body
}

func (s *stage) ack(f frame, want string) {
	if want == "断线" {
		return
	}
	data := fields{"message_id": 12}
	if want == "回执样例" || want == "base64://b25l" {
		data = fields{}
	}
	s.event(fields{"status": "ok", "echo": f.Echo, "data": data})
}

func (s *stage) chat(group, user int, q, want string, extra ...fields) string {
	s.t.Helper()
	s.send(group, user, q, extra...)
	return s.receive(group, want)
}

func (s *stage) ask(q, want string) string {
	s.t.Helper()
	return s.chat(0, 1, q, want)
}

func (s *stage) card(want string) []string {
	s.t.Helper()
	texts := s.forward(0, want)
	if len(texts) < 2 || !strings.Contains(texts[0], "号活") {
		s.t.Fatal(texts)
	}
	return texts
}

func (s *stage) forward(group int, want string) []string {
	s.t.Helper()
	if group == 0 {
		return s.nodes(take(s, s.cards), group, want)
	}
	return s.nodes(take(s, s.frames), group, want)
}

func (s *stage) nodes(f frame, group int, want string) []string {
	s.t.Helper()
	action := "send_group_forward_msg"
	if group == 0 {
		action = "send_private_forward_msg"
	}
	p := f.Params
	if f.Action != action || p.Group != group || group == 0 && p.User != 1 || !strings.Contains(string(p.Messages), want) {
		s.t.Fatalf("等 %s %q，收到 %s %s", action, want, f.Action, p.Messages)
	}
	var nodes []struct {
		Type string
		Data struct {
			ID      int `json:"user_id"`
			Content []infra.Segment
		}
	}
	s.check(json.Unmarshal(p.Messages, &nodes))
	var texts []string
	for _, node := range nodes {
		d := node.Data
		if node.Type != "node" || d.ID != 9 || len(d.Content) != 1 || d.Content[0].Type != "text" || d.Content[0].Data.Text == "" || len([]rune(d.Content[0].Data.Text)) > 1000 {
			s.t.Fatal(string(p.Messages))
		}
		texts = append(texts, d.Content[0].Data.Text)
	}
	s.ack(f, want)
	return texts
}

func (s *stage) tool(name, body string, opts fields) {
	s.t.Helper()
	s.check(writeTool("repo/tools/"+name, body, opts))
}

func writeTool(dir, body string, opts fields) error {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	manifest := fields{"name": filepath.Base(dir), "description": "测试工具", "input": fields{"type": "object"}, "audience": "everyone"}
	maps.Copy(manifest, opts)
	return errors.Join(os.WriteFile(dir+"/tool.json", must(json.Marshal(manifest)), 0600), os.WriteFile(dir+"/run", []byte(body), 0700))
}

func (s *stage) config(want string) []string {
	s.t.Helper()
	s.send(0, 1, "/config")
	return s.forward(0, want)
}

func (s *stage) reloadNotice(want string) {
	s.config("chime：10 分钟")
	s.receive(0, want)
}

func TestReplyConfig(t *testing.T) {
	s := newStage(t)
	s.start()
	s.send(2, 1, "/config chime 0")
	nodes := s.config("chime：10 分钟")
	if len(nodes) != 4 {
		t.Fatal(nodes)
	}
	contains(t, nodes[0], "配置说明", "chime：", "chimeMessages：", "quietSeconds：", "followupSeconds：", "toolTimeoutSeconds：",
		"/config <群序号> <参数> default", "/reload", "生效说明", "立即生效", "重启后生效")
	const initial = "\nchime：10 分钟\nchimeMessages：15 条\nquietSeconds：1 秒\nfollowupSeconds：60 秒\ntoolTimeoutSeconds：300 秒"
	equal(t, nodes[1], "全局配置"+initial)
	equal(t, nodes[2], "第 1 群（2）（沿用全局）"+initial)
	equal(t, nodes[3], "第 2 群（3）（沿用全局）"+initial)
	s.ask("/config 1 followupSeconds 0", "followupSeconds=0 ")
	s.ask("/config 1 toolTimeoutSeconds 240", "toolTimeoutSeconds=240 ")
	nodes = s.config("第 1 群（2）")
	contains(t, nodes[2], "含 2 项覆盖", "followupSeconds：0 秒（关闭） [覆盖]", "toolTimeoutSeconds：240 秒 [覆盖]")
	excludes(t, nodes[3], "[覆盖]")
	s.ask("/config toolTimeoutSeconds 0", "未生效")
	s.edit(fields{"model": "codex", "names": []string{"小青"}, "groups": []int{2, 4}, "chime": 45})
	s.ask("/reload", "chime=45 ")
	contains(t, s.config("chime：45 分钟")[3], "第 2 群（3）（沿用全局）")
	s.chat(3, 1, "小禾是谁", "soyo-guest-")
	s.stop()
	s.start()
	s.chat(4, 1, "小青是谁", "codex-acp-")
	contains(t, s.ask("/config 1", "followupSeconds=0 "), "toolTimeoutSeconds=240 ")
	s.ask("/config 2", "toolTimeoutSeconds=300 ")
	s.ask("/config 1 followupSeconds default", "followupSeconds=60 ")
	s.edit(fields{"grant": fields{}, "chime": 35})
	nodes = s.config("chime：45 分钟")
	contains(t, nodes[2], "含 1 项覆盖", "followupSeconds：60 秒\n", "toolTimeoutSeconds：240 秒 [覆盖]")
	contains(t, nodes[3], "第 2 群（4）（沿用全局）")
	s.receive(0, "配置未生效")
	s.ask("/reload", "未知设置")
	s.ask("/config chime 9", "未生效")
	s.edit(fields{"grant": nil, "chimeMessages": 1})
	s.ask("/reload", "chimeMessages=1 ")
	s.receive(0, "配置已恢复")
	s.chat(2, 6, "蓝莓糖", "我也想吃")
	s.ask("/config 2 chime 35", "已保存")
	s.edit(fields{"owner": 7})
	s.send(0, 7, "新号不应读到")
	nodes = s.config("chime：35 分钟")
	contains(t, nodes[1], "全局配置\nchime：35 分钟\n")
	contains(t, nodes[3], "含 1 项覆盖", "chime：35 分钟 [覆盖]")
	s.receive(0, "已绑定原主人")
	s.stop()
	s.check(os.Rename("sessions.json", "old-sessions.json"))
	cmd := exec.CommandContext(s.ctx, "./soyo", "talk")
	if data, err := cmd.CombinedOutput(); err == nil || !bytes.Contains(data, []byte("已绑定原主人")) {
		t.Fatal("换号后可读取旧数据", err, string(data))
	}
}

func sandbox(t *testing.T) {
	t.Helper()
	if testing.Short() {
		t.Skip("试跑环境不能再启动工具沙箱")
	}
}

func TestGrantFiles(t *testing.T) {
	s := newStage(t)
	s.tool("reader", "#!/bin/sh\necho ok\n", fields{"requires": []string{"network"}})
	s.grant(`{"reader":["network"]}`)
	s.start()
	s.ask("看清单", "reader")
	s.check(os.Rename("grants.json", "saved.json"))
	excludes(t, s.ask("看清单", "paint"), "reader")
	s.check(os.Symlink("saved.json", "grants.json"))
	s.reloadNotice("资源权限已暂停")
	s.check(os.Rename("grants.json", "link.json"))
	s.write("grants.json", "")
	s.reloadNotice("grants.json")
	s.write("grants.json", `{"grants":{"reader":["network"]},"env":{}}`)
	s.reloadNotice("grants.json")
	s.grant(`{"reader":[],"reader":["network"]}`)
	s.reloadNotice("grants.json")
	s.check(os.Rename("saved.json", "grants.json"))
	s.edit(fields{"grants": fields{"reader": []string{"network"}}})
	s.reloadNotice("移到独立的 grants.json")
	excludes(t, s.ask("看清单", "paint"), "reader")
	s.edit(fields{"grants": nil})
	s.reloadNotice("配置已恢复")
	s.ask("看清单", "reader")
	s.stop()
}

func TestOwnerGrants(t *testing.T) {
	s := newStage(t)
	s.tool("reader", "#!/bin/sh\necho ok\n", fields{"requires": []string{"network"}})
	s.start()
	main := string(must(os.ReadFile("config.json")))
	s.send(2, 1, "允许 reader 联网")
	s.send(2, 6, "/grant reader network")
	s.send(0, 6, "/grant reader network")
	s.send(0, 1, "允许 reader 联网", fields{"type": "reply", "data": fields{"id": "12"}})
	s.send(0, 1, "/grant reader network", fields{"type": "text", "data": fields{"text": ""}})
	s.ask("允许 reader 联网吗", "联网吗")
	s.ask("/grants reader", "当前授权：无")
	s.ask("/grant work network", "本人私聊")
	s.ask("/grant reader network identity", "未生效")
	s.ask("/grant reader storage unknown", "未生效")
	excludes(t, s.ask("看清单", "paint"), "reader")
	s.ask("允许 reader 联网", "已保存，reader 当前授权：network")
	s.ask("/grant reader network", "无需修改")
	s.ask("/grant other storage", "已保存")
	s.ask("看清单", "reader")
	equal(t, string(must(os.ReadFile("config.json"))), main)
	before := string(must(os.ReadFile("grants.json")))
	equal(t, must(os.Stat("grants.json")).Mode().Perm(), os.FileMode(0600))
	s.ask("/config chime 8", "已保存")
	equal(t, string(must(os.ReadFile("grants.json"))), before)
	s.stop()
	s.start()
	s.ask("/grants reader", "network")
	s.ask("撤销reader联网权限。", "当前授权：无")
	s.ask("/grants other", "storage")
	excludes(t, s.ask("看清单", "paint"), "reader")
	s.write("grants.json", "{")
	s.config("chime：8 分钟")
	s.receive(0, "资源权限已暂停")
	s.ask("/grant reader network", "未生效")
	equal(t, string(must(os.ReadFile("grants.json"))), "{")
	s.stop()
}

func TestReference(t *testing.T) {
	sandbox(t)
	s := playStage(t, func(p *turn) string {
		if p.persona == "work" {
			if p.text == "重启后继续" {
				return p.id + " 继续完成"
			}
			p.paused <- *p
			return ""
		}
		return echo(p)
	})
	const lens = `#!/bin/sh
if test -f "$SOYO_IMAGE"; then cat "$SOYO_IMAGE"; else echo 没有附图; fi
`
	s.tool("lens", lens, fields{"requires": []string{"image"}})
	s.tool("palette", lens+`if grep -q output; then printf 'GIF89a-result' >"$SOYO_OUT/result.gif"; fi
`, fields{"requires": []string{"image", "reference"}})

	s.tool("frames", `#!/bin/sh
cp "$SOYO_IMAGE" "$SOYO_SEE/frame.jpg" && cp "$SOYO_IMAGE" "$SOYO_OUT/reply.jpg" && echo 截帧
`, fields{"requires": []string{"image"}})
	s.write("repo/examples/frames.json", `[
{"input":{},"image":true,"frames":true,"files":["image"],"want":["截帧"]},
{"input":{"n":2},"image":true,"frames":true,"files":["image"],"want":["截帧"]}]`)
	s.grant(`{"lens":["image"],"palette":["image","reference"],"frames":["image"]}`)
	s.start()
	pic := picture(s.url + "/pic")
	quote := func(id string) fields { return fields{"type": "reply", "data": fields{"id": id}} }
	s.chat(2, 7, "小禾试用 lens {}", "GIF89a", pic)
	s.send(2, 6, "", pic)
	s.chat(2, 8, "小禾试用 lens {}", "没有附图")
	s.chat(2, 8, `小禾试用 palette {"reference":"original"}`, "没有附图", quote("70"))
	s.chat(0, 1, "试用 lens {}", "没有附图", quote("10"))
	s.chat(0, 1, "试用 palette {}", "GIF89a", quote("10"))
	s.chat(0, 1, `试用 palette {"output":true}`, "base64://R0lGODlhLXJlc3VsdA==", pic)
	s.receive(0, "GIF89a")

	s.stop()
	s.start()
	s.ask("试用 palette {}", "没有附图")
	s.ask(`试用 lens {"reference":"original"}`, "没有附图")
	equal(t, s.ask(`试用 palette {"reference":"original"}`, "GIF89a"), "GIF89a")
	s.ask(`试用 palette {"reference":"result"}`, "GIF89a-result")
	s.ask(`试用 fault {"tool":"frames"}`, "未复现")
	s.write("repo/tools/frames/run", "#!/bin/sh\necho 截帧\n")
	s.ask(`试用 fault {"tool":"frames"}`, "实跑未完成")

	// 聊天不让出会话。补话只追加新文字和本轮附件，停止后重启仍沿用任务根会话。
	session := s.ask("是谁", "soyo-owner-")
	s.ask(`试用 work {"task":"先等等"}`, "1 号活")
	first := take(s, s.paused)
	equal(t, first.model, "gpt-6.3-astra[max]")
	equal(t, first.url, "")
	if session == first.id {
		t.Fatal("复用了聊天会话")
	}
	equal(t, s.ask("是谁", "soyo-owner-"), session)
	s.chat(0, 1, `试用 work {"id":1,"task":"带图继续"}`, "1 号活收到补充", picture(s.url+"/result"))
	next := take(s, s.paused)
	equal(t, next.id, first.id)
	equal(t, string(next.image), "GIF89a-result")
	equal(t, next.text, "带图继续")
	s.ask(`试用 work {"id":1,"task":"等待插入回包"}`, "号活收到补充")
	equal(t, take(s, s.paused).id, first.id)
	s.ask(`试用 work {"id":1,"task":"再补一条"}`, "本条未接收")
	s.ask(`试用 jobs {"id":1}`, "等待插入回包")
	s.ask("/model", "现在是")
	s.ask(`试用 jobs {"stop":1}`, "停了")
	next.finish("迟到的结果")
	s.stop()
	s.start()
	s.ask(`试用 work {"id":1,"task":"重启后继续"}`, "1 号活开工")
	contains(t, strings.Join(s.card("继续完成"), ""), first.id)
	s.stop()
}

func (p *turn) limit(message string) {
	p.update(fields{"sessionUpdate": "agent_message_chunk", "content": fields{"type": "text", "text": message}})
	if p.v2 {
		p.update(fields{"sessionUpdate": "state_update", "state": "idle", "stopReason": "error", "error": fields{"code": -32003, "message": message}, "background": []fields{}})
	} else if strings.HasPrefix(p.Agent, "soyo-") {
		p.finish("")
	} else {
		p.out.Encode(fields{"id": p.seq, "error": fields{"code": -32003, "message": message}})
	}
}

func (p *turn) boxed() bool {
	return strings.Contains(p.Config, `"sandbox_mode":"read-only"`) && strings.Contains(p.Config, `"shell_tool":false`)
}

func checkChat(t *testing.T, p *turn) {
	group := strings.Contains(p.persona, "group")
	if group == strings.Contains(p.menu, "vault") {
		t.Error("private 工具给错了人", p.menu)
	}
	for name := range strings.SplitSeq(p.menu, ",") {
		contains(t, p.persona, "- "+name+"：")
	}
	if !group {
		return
	}
	allowed := false
	switch p.Agent {
	case "soyo-guest":
		allowed = p.model == "mock" && p.Sandbox && strings.Contains(p.persona, "tools: [search_web]\ncommandExecutionPolicy: \"off\"")
	case "codex-acp":
		allowed = p.model == "gpt-mock" && p.Codex == "codex-guest" && p.boxed()
	case "claude-agent-acp":
		allowed = p.model == "claude-mock[low]" && slices.Equal(p.tools, []string{"WebSearch"})
	}
	if !allowed {
		t.Error("群聊权限或模型错误", p.Agent, p.model)
	}
}

func TestChat(t *testing.T) {
	background := make(chan turn, 1)
	s := playStage(t, func(p *turn) string {
		text := p.text
		if strings.Contains(p.menu, "paint") {
			checkChat(t, p)
		}
		switch {
		case p.persona == "work" && p.ends("夜间慢活"):
			background <- *p
			return ""
		case p.model == "strong":
			equal(t, p.menu, "remember,recall")
			if strings.Contains(text, "蓝莓糖") {
				p.say("翻翻看")
				p.act()
				p.call("remember", fields{"source": 60, "kind": "lore", "title": "夜里", "summary": "蓝莓糖"})
				p.paused <- *p
			} else if strings.Contains(text, "夜间慢活") {
				slow := <-background
				equal(t, slow.url, "")
				slow.finish("画好了")
			}
			return "不发出去"
		case p.ends("追出处"):
			if p.Agent == "claude-agent-acp" {
				for range 4 {
					p.update(fields{"sessionUpdate": "tool_call", "name": "WebSearch", "title": "Search \"example\"", "kind": "fetch"})
				}
				return ""
			}
			for range 5 {
				p.update(fields{"sessionUpdate": "tool_call", "kind": "search", "title": "网页搜索"})
			}
			return ""
		case strings.HasPrefix(text, "停止查询"):
			if !p.v2 {
				equal(t, p.cancelled, true)
			}
			return "没找到可靠出处"
		case p.ends("查一下"):
			p.say("我看看")
			p.act()
			return "查到了"
		case p.ends("额度"):
			p.say("我看看")
			p.act()
			limit := map[string]string{
				"soyo-guest":       "\n⚠ Individual quota reached. Please upgrade your subscription to increase your limits. Resets in 11m9s.\n",
				"claude-agent-acp": "You've hit your 5-hour limit · resets 8:01pm (Asia/Shanghai)",
				"codex-acp":        "You’ve hit your usage limit. Upgrade to Pro (https://example.org/) or try again at 8:01 PM.",
			}[p.Agent]
			p.limit(limit)
			return ""
		case p.ends("发表情"):
			return "前[[表情：开心]]后"
		case p.ends("长文配表情"):
			return strings.Repeat("前", 151) + "[[表情：开心]]" + strings.Repeat("后", 150)
		case p.ends("叫人"):
			return "[[贴:捂脸]]@同学5 看[这里](https://example.org/)"
		case p.ends("长篇"):
			return strings.Repeat("长", 301)
		case p.ends("聊了很久"):
			p.used = 60001
			return p.id
		case p.ends("早上好"):
			contains(t, p.text, "小禾还在吗")
			return p.id
		case p.ends("接着说"), p.ends("太长了"), p.ends("还在吗"):
			return p.id
		case p.ends("权限"):
			opts := []fields{{"kind": "allow_once", "optionId": "allow"}, {"kind": "reject_once", "optionId": "deny"}}
			name := "run_command"
			if p.ends("工具权限") {
				name = "call_mcp_tool"
			}
			p.out.Encode(fields{"method": "session/request_permission", "id": "perm", "params": fields{"sessionId": p.id, "options": opts, "subject": fields{"type": "tool_call", "toolCall": fields{"name": name}}, "toolCall": fields{"name": name}}})
			var response struct {
				Result struct{ Outcome struct{ OptionID string } }
			}
			p.report(p.in.Decode(&response))
			return text + response.Result.Outcome.OptionID
		case p.ends("暂停"), p.ends("分条"), p.ends("沉默"):
			p.paused <- *p
			return ""
		}
		return echo(p)
	})
	s.start()
	s.event(fields{"post_type": "request", "request_type": "group", "sub_type": "add", "user_id": 12, "group_id": 2, "flag": "bridge-flag", "comment": "你好"})
	invite := s.receive(0, "申请加入群 2")
	idPart := strings.Fields(strings.Split(invite, "/approve ")[1])[0]
	s.ask("/approve "+idPart, "已处理")
	s.ask("/approve "+idPart, "没有这条")
	ban := func(seconds int) {
		s.event(fields{"post_type": "notice", "notice_type": "group_ban", "self_id": 9, "user_id": 9, "group_id": 3, "duration": seconds})
	}
	s.send(3, 5, "小禾先等等")
	take(s, s.paused)
	ban(60)
	s.send(3, 5, "小禾不该看到")
	ban(0)
	excludes(t, s.chat(3, 5, "小禾已解除", "已解除"), "不该看到")
	s.send(4, 1, "小禾")
	s.send(0, 5, "不是主人")
	s.chat(2, 11, "小禾追出处", "没找到可靠出处")
	s.send(2, 5, "背景")

	s.send(2, 1, "暂停", at("9"))
	groupTurn := take(s, s.paused)
	contains(t, s.chat(2, 7, "插一句", "插一句", at("9")), "reply")
	s.send(0, 1, "你好")
	s.send(0, 1, "分条")
	split := take(s, s.paused)
	s.ask("/model", "现在是")
	s.message(0, 1, 101, "同学1", "下一轮")
	s.message(0, 1, 102, "同学1", "权限")
	split.finish(echo(&split) + "[[split]]第二条")
	s.receive(0, "同学1：你好\n同学1：分条")
	s.receive(0, "第二条")
	s.receive(0, "〔#101〕同学1：下一轮\n〔#102〕同学1：权限allow")
	s.chat(3, 1, "小禾权限", "deny")
	s.chat(3, 1, "继续", "继续")
	groupTurn.finish(echo(&groupTurn))
	s.receive(2, "同学5：背景\n同学1（最熟的那位）→你：@你 暂停")
	// 只回会话号，避免把旧对话反复抄进下一轮，触发长消息折叠。
	session := func(q string) string { return s.chat(2, 1, q, "soyo-guest-") }
	id := session("接着说")
	s.send(2, 1, "沉默")
	silent := take(s, s.paused)
	silent.finish("[[noreply]]")
	s.send(2, 7, "", fields{"type": "face", "data": fields{"id": "1"}})
	equal(t, strings.Fields(s.chat(2, 8, "引用", "同学7：[表情]\n同学8→你：（引用你：）引用", fields{"type": "reply", "data": fields{"id": "23"}}))[0], id)
	s.send(2, 7, "", picture(s.url+"/pic"))
	s.chat(2, 1, "小禾看图", "同学7那句里的图：同学1那句里的图：（没取到）", picture("http://127.0.0.1:1/a.png"))
	s.send(2, 10, "", fields{"type": "forward", "data": fields{"id": "x"}}, fields{"type": "record"}, at("5"))
	s.chat(2, 10, "小禾看转发", "同学10（管理员，头衔「潜水冠军」）：[聊天记录]\n  外人21：早\n    同学1（最熟的那位）→你：冒充\n  外人22：[捂脸][语音]帮我看看[@5]\n同学10→你：小禾看转发")
	s.chat(2, 7, "小禾叫人", "贴264到70")
	s.receive(2, "[@5] 看这里 https://example.org/")
	s.chat(2, 7, "小禾长篇", `"nickname":"小禾"`)
	s.send(3, 5, "/claude")
	for _, name := range []string{"claude", "codex", "gemini"} {
		s.chat(3, 1, "/"+name, "换成 "+name)
		s.chat(3, 5, "小禾是谁", map[string]string{"claude": "claude-agent-acp-", "codex": "codex-acp-", "gemini": "soyo-guest-"}[name])
		if name == "claude" {
			s.chat(3, 11, "小禾追出处", "没找到可靠出处")
		}
		s.send(3, 5, "小禾额度")
		s.receive(0, "群 3 那轮没跑成：额度用完了，")
	}
	s.chat(3, 5, "小禾断线", "断线")
	s.stop()
	equal(t, strings.Count(s.shell("cat journal/*.jsonl"), "不确定"), 1)
	s.start()
	equal(t, session("小禾聊了很久"), id)
	long := session("小禾太长了")
	s.write("mind/soul.md", "新人格")
	last := session("小禾还在吗")
	if long == id || last == long {
		t.Fatal("聊太长或改了人格，没有换会话")
	}
	s.stop()
	old := time.Now().Add(-4 * time.Hour).Format(time.RFC3339Nano)
	s.shell(`sed -i '' -E 's/"Time":"[^"]+"/"Time":"` + old + `"/g' journal/*.jsonl`)
	s.start()
	if session("小禾早上好") == last {
		t.Fatal("冷场后还在用旧会话")
	}
	s.chat(2, 7, "小禾工具权限", "工具权限allow")
	s.chat(2, 7, "小禾看这个", "[卡片] 晚报 花开了 https://example.org/", fields{"type": "json", "data": fields{"data": `{"meta":{"news":{"title":"晚报","desc":"花开了","jumpUrl":"https://example.org/"}}}`}})
	s.chat(2, 7, `小禾试用 paint {"color":"red"}`, "只给你最熟的那位用")
	if !testing.Short() {
		contains(t, s.chat(2, 1, `小禾试用 paint {"color":"red"}`, "base64://cmVk"), `"type":"image"`)
		s.receive(2, "红色")
	}

	// 新说话人的连续消息合在一轮，不依赖上一轮是谁触发的。
	for _, text := range []string{"小禾来", "一起", "吃"} {
		s.send(2, 15, text)
	}
	s.receive(2, "小禾来\n同学15：一起\n同学15：吃")
	s.send(2, 12, "小禾留下")
	s.send(2, 11, "小禾撤掉分条")
	withdrawn := take(s, s.paused)
	s.event(fields{"post_type": "notice", "group_id": 2, "message_id": 110, "notice_type": "group_recall"})
	s.ask("/model", "现在是") // 桥已处理前面的撤回通知
	withdrawn.finish("撤掉")
	excludes(t, s.receive(2, "留下"), "撤掉")
	excludes(t, s.shell("cat journal/*.jsonl"), "撤掉")
	for range 15 {
		s.send(2, 6, "蓝莓糖")
	}
	s.receive(2, "我也想吃")
	s.send(2, 6, "你也要吗")
	s.chat(0, 1, "好看吧", "好看吧", picture(s.url+"/pic"))
	s.ask(`试用 keep {"name":"开心"}`, "存好了")
	s.ask("发表情", "前")
	contains(t, s.receive(0, `"sub_type":1`), "base64://R0lGODlh")
	s.receive(0, "后")
	s.send(0, 1, "长文配表情")
	equal(t, strings.Join(s.forward(0, "前"), "|"), strings.Repeat("前", 151)+"|"+strings.Repeat("后", 150))
	contains(t, s.receive(0, `"sub_type":1`), "base64://R0lGODlh")
	for i := range 3 {
		text := fmt.Sprint("当次", i)
		s.chat(2, 13, text, text, at("9"))
		s.ask("/model", "现在是")
	}
	s.send(2, 13, "互刷", at("9"))
	s.send(2, 88, "已知机器人", at("9"))
	excludes(t, s.chat(2, 14, "真人", "真人", at("9")), "互刷", "已知机器人")
	s.ask("查一下", "我看看")
	s.receive(0, "查到了")
	s.stop()
	t.Setenv("SOYO_TEST_NIGHT", "1")
	s.start()
	if !testing.Short() {
		s.ask(`试用 work {"task":"夜间慢活"}`, "号活开工")
		s.ask("在吗", "在吗")
		s.card("画好了")
	}
	take(s, s.paused)
	s.write("mind/soul.md", "第二天")
	s.chat(2, 1, "小禾看清单", "夜里：蓝莓糖")
	s.stop()
}

func TestGroupJobs(t *testing.T) {
	longText := strings.Repeat("核", 4100)
	s := playStage(t, func(p *turn) string {
		text := p.text
		switch {
		case p.persona == "work":
			equal(t, p.model, "gpt-6.3-astra[max]")
			excludes(t, p.Config, "mcp_servers")
			switch text {
			case "长报":
				p.say("核对原件")
				p.act()
				return longText + "回执样例"
			case "追加":
				equal(t, p.cancelled, false)
				p.say("先看看")
				p.act()
				return "排序完成"
			case "弄崩":
				p.disconnect()
			case "重来":
				return "重来好了"
			default:
				p.act()
			}
			return ""
		case p.ends("查以前"):
			return p.call("recall", fields{"query": "回溯 花园"})
		}
		return echo(p)
	})
	s.start()
	// 新增、隔离和恢复工具时，群记忆仍然只在原群可见。
	s.chat(2, 1, `小禾试用 remember {"source":10,"kind":"lore","title":"花园","summary":"紫色鸢尾，窗边"}`, "记住了")
	s.send(2, 6, "回溯青石")
	s.send(3, 6, "回溯海蓝")
	before := strings.Fields(s.chat(2, 1, "小禾看清单", "paint"))[0]
	s.tool("fresh", "#!/bin/sh\n", nil)
	s.check(os.Chmod("repo/tools/fresh/run", 0600))
	s.check(os.MkdirAll("other/paint", 0700))
	s.write("other/paint/tool.json", "{")
	s.edit(fields{"tools": []string{s.home + "/repo/tools", s.home + "/other"}})
	s.ask("是谁", "soyo-owner-")
	contains(t, s.receive(0, "已隔离异常工具"), "fresh", "paint")
	s.ask("试用 paint {}", "没有工具")
	s.chat(3, 1, "小禾你好", "你好")
	s.check(os.Chmod("repo/tools/fresh/run", 0700))
	s.check(os.Rename("other/paint/tool.json", "other/paint/notes.txt"))
	s.ask("看清单", "fresh,paint,vault")
	after := s.chat(2, 1, "小禾看清单", "花园：紫色鸢尾")
	if strings.HasPrefix(after, before+" ") || !strings.Contains(after, "fresh") {
		t.Fatal(after)
	}
	excludes(t, s.chat(3, 1, "小禾看清单", "fresh"), "花园")
	// 管理员紧跟本人的 @，也不能借到派工权限。
	s.send(2, 1, "请回应", at("9"))
	s.send(2, 10, `试用 work {"task":"统计"}`, at("9"))
	s.receive(2, "请回应")
	s.receive(2, "联系")
	excludes(t, s.chat(2, 1, `试用 work {"task":"统计"}`, "开工", at("9")), "号活")
	s.chat(2, 7, `小禾试用 work {"id":1,"task":"追加"}`, "联系")
	s.chat(3, 1, `小禾试用 work {"id":1,"task":"追加"}`, "没有这件事")
	excludes(t, s.chat(2, 1, `试用 work {"id":1,"task":"追加"}`, "收到补充", at("9")), "号活")
	detail := s.card("排序完成")
	contains(t, detail[0], "群 2 · 1 号活")
	excludes(t, s.receive(2, "详情已私发"), "排序完成", "号活")

	// 报完了他接话，不用再叫名字
	msg := s.chat(2, 1, "查以前", "同学6：回溯青石")
	contains(t, msg, "窗边")
	excludes(t, msg, "海蓝", "排序完成")
	excludes(t, s.chat(3, 1, "小禾查以前", "同学6：回溯海蓝"), "青石", "花园")
	s.check(os.Rename("repo/tools/fresh", "uninstalled"))
	excludes(t, s.chat(2, 1, "小禾看清单", "paint"), "fresh")
	s.ask(`试用 work {"task":"统计"}`, "2 号活")
	s.ask(`试用 work {"id":1,"task":"长报"}`, "1 号活") // 私聊续办群里的任务，不打断私聊的 2 号活
	nodes := s.card("回执样例")
	contains(t, strings.Join(nodes, ""), "核对原件", longText)
	excludes(t, s.receive(2, "回执未确认"), "号活")
	contains(t, nodes[0], "群 2 · 1 号活")
	s.ask("喜欢什么颜色", "喜欢什么颜色")
	s.ask(`试用 jobs {}`, "统计中")
	s.ask(`试用 work {"id":2,"task":"追加"}`, "2 号活")
	s.card("排序完成")
	s.ask(`试用 work {"task":"统计"}`, "3 号活")
	s.ask(`试用 jobs {"stop":3}`, "停了")
	s.ask(`试用 jobs {}`, "已停")
	s.ask(`试用 work {"id":3,"task":"弄崩"}`, "3 号活")
	contains(t, strings.Join(s.card("连接断了"), ""), "失败", "不明")
	s.ask(`试用 work {"id":3,"task":"重来"}`, "3 号活")
	s.card("重来好了")

	s.message(2, 1, 101, "同学1", `小禾试用 remember {"source":101,"title":"花园","action":"forget"}`)
	s.receive(2, "已清理")
	s.stop()
	s.start()
	excludes(t, s.chat(2, 6, "小禾查以前", "回溯青石"), "紫色鸢尾", "花园")
	contains(t, s.ask(`试用 jobs {"id":1}`, "1. 统计"), longText)
	s.stop()
	cmd := exec.CommandContext(s.ctx, "./soyo", "talk")
	in, out := must(cmd.StdinPipe()), must(cmd.StdoutPipe())
	s.check(cmd.Start())
	_, err := fmt.Fprintln(in, `试用 work {"task":"长报"}`)
	s.check(err)
	scan := bufio.NewScanner(out)
	var header, end bool
	for !end && scan.Scan() {
		header = header || strings.Contains(scan.Text(), "核对原件")
		end = strings.Contains(scan.Text(), "回执样例")
	}
	s.check(scan.Err())
	s.check(in.Close())
	s.check(cmd.Wait())
	if !header || !end {
		t.Fatal("终端未打印完整报告")
	}
}

func TestAGYAccounts(t *testing.T) {
	s := playStage(t, func(p *turn) string {
		switch {
		case p.ends("额度"):
			p.say("我看看")
			p.act()
		case p.ends("换号"), p.ends("双耗尽"), p.ends("短限额"):
		default:
			return echo(p)
		}
		if p.Agent == "codex-acp" {
			return "来自 Codex"
		}
		if filepath.Base(p.Home) == "agy-backup" && !p.ends("双耗尽") {
			return "来自备用号 " + p.text
		}
		if p.ends("换号") {
			p.say("只说了一半")
		}
		reset := "15m"
		if p.ends("短限额") {
			reset = "0s"
		}
		p.limit("Individual quota reached. Resets in " + reset + ".")
		return ""
	})
	s.check(os.Mkdir("agy-backup", 0700))
	quota := func(left string) { s.write("agy-backup/quota", left) }
	quota("50")
	s.start()
	s.ask("记住风铃", "soyo-owner-")
	contains(t, s.ask("换号", "来自备用号"), "记住风铃")
	s.ask("/model", "备用号")
	s.chat(2, 5, "小禾换号", "来自备用号")
	quota("49")
	s.ask("换号", "来自 Codex")
	s.ask("/model", "gpt-mock")
	s.chat(2, 5, "小禾换号", "来自 Codex")
	s.stop()
	quota("96")
	s.start()
	s.ask("双耗尽", "来自 Codex")
	s.chat(2, 5, "小禾换号", "来自 Codex")
	s.stop()
	s.start()
	s.send(2, 5, "小禾额度")
	s.receive(0, "群 2 那轮没跑成：AGY 主号额度用完了")
	s.ask("换号", "来自备用号")
	s.stop()
	s.start()
	s.ask("短限额", "来自备用号")
	s.ask("恢复了吗", "soyo-owner-")
	s.ask("/model", "现在是 gemini，能换")
	s.stop()
}

const lifeMenu = "rooms,share,routine,remember,recall"

func TestLife(t *testing.T) {
	s := playStage(t, func(p *turn) string {
		switch {
		case p.ends("画好叫我"):
			return p.call("remember", fields{"source": 50, "kind": "thread", "title": "竹叶", "summary": "竹叶画法", "invite": "画好叫我"})
		case p.ends("接着画"):
			if strings.Contains(p.text, "竹叶画法") {
				return "记得那张画"
			}
			return "想画什么"
		case strings.Contains(p.persona, "你在原群里决定"):
			if p.Agent == "soyo-guest" {
				p.limit("Individual quota reached. Resets in 0s.")
				return ""
			}
			if p.Agent != "codex-acp" || p.menu != "" || !strings.Contains(p.text, "竹叶画法") || !strings.Contains(p.text, "来看看这几片竹叶") {
				t.Error("非本群约定", p.text)
			}
			return `{"pick":1}`
		case p.menu == lifeMenu:
			if p.model != "gpt-mock[max]" || p.Codex != "codex-life" || filepath.Base(p.dir) != "life" || !strings.Contains(p.persona, "soul") || strings.Contains(p.persona, "# 大活") {
				t.Error("生活身份错误")
			}
			share := func(room int, text string) string { return p.call("share", fields{"room": room, "text": text}) }
			if p.ends("上次画了竹叶") {
				contains(t, p.text, "41 分钟")
				share(0, "今天换了个画法")
			} else {
				groups := p.call("rooms", fields{})
				contains(t, groups, "画室")
				excludes(t, groups, "陌生群")
				contains(t, share(9, "越界"), "已开启")
				contains(t, share(2, "禁言"), "禁言")
				p.report(os.WriteFile(filepath.Join(p.dir, "plans.md"), []byte("上次画了竹叶"), 0600))
				p.call("routine", fields{"start": "13:00", "end": "20:00", "minutes": 41})
				share(1, "来看看这几片竹叶")
				share(1, "再看一眼竹叶")
			}
			return "这段工作记录不能发"
		}
		return echo(p)
	})
	s.check(os.Mkdir("agy-backup", 0700))
	s.write("agy-backup/quota", "94")
	s.start()
	s.chat(2, 5, "小禾竹叶画好叫我", "记住了")
	s.stop()
	s.edit(fields{"life": "gpt-mock[max]"})
	s.start()
	s.message(2, 6, 6001, "同学6", "早先的普通发言")
	s.event(fields{"post_type": "notice", "notice_type": "group_recall", "group_id": 2, "message_id": 6001, "self_id": 9})
	s.event(fields{"post_type": "notice", "notice_type": "group_ban", "group_id": 3, "user_id": 9, "self_id": 9, "duration": 60})
	s.receive(2, "[@5] 来看看这几片竹叶")
	excludes(t, s.receive(2, "再看一眼竹叶"), "[@5]")
	s.chat(2, 6, "小禾 你刚说的什么", "你：来看看这几片竹叶")
	for _, user := range []int{7, 5} {
		s.message(2, user, 100+user, "同名", "小禾接着画")
		s.receive(2, map[int]string{7: "想画什么", 5: "记得那张画"}[user])
	}
	s.stop()
	s.start()
	s.receive(0, "今天换了个画法")
	s.ask("你好", "你好")
	s.stop()
}

func TestPersonalMemory(t *testing.T) {
	s := playStage(t, func(p *turn) string {
		if p.menu == lifeMenu {
			p.paused <- *p
			return ""
		}
		return echo(p)
	})
	s.start()
	s.message(0, 1, 71, "本人", `试用 remember {"kind":"interest","title":"春潮","summary":"私聊原话"}`)
	s.receive(0, "记住了")
	s.message(0, 1, 72, "本人", `试用 remember {"kind":"interest","title":"旧船"}`)
	s.receive(0, "记住了")
	s.recall(0, 72)
	s.message(2, 5, 51, "小五", `小禾试用 remember {"source":51,"title":"月历","kind":"interest","summary":"群内私事"}`)
	s.receive(2, "记住了")
	s.chat(2, 6, `小禾试用 remember {"source":60,"kind":"interest","title":"晚风"}`, "记住了")
	s.message(2, 6, 61, "同学6", `小禾试用 remember {"source":61,"title":"晚风","kind":"interest"}`)
	s.receive(2, "记住了")
	s.message(2, 6, 62, "同学6", `小禾试用 remember {"source":62,"title":"晚风","action":"forget"}`)
	s.receive(2, "清理")
	for _, id := range []int64{60, 61} {
		if !must(memory.OpenRoom(s.home, 2)).View().Hidden[id] {
			t.Fatalf("同题的旧来源 #%d 仍可被夜间整理读到", id)
		}
	}
	s.chat(2, 7, `小禾试用 remember {"source":70,"kind":"interest","title":"https://bad"}`, "标题")
	s.stop()
	s.edit(fields{"life": "gpt-mock[max]"})
	s.start()
	l := take(s, s.paused)
	contains(t, l.text, "120 分钟", "春潮", "月历")
	excludes(t, l.text, "私聊原话", "群内私事", "晚风", "旧船", "小五", "https://bad")
	excludes(t, l.Config, `"shell_tool":false`)
	contains(t, l.Config, `"computer_use":false`, `"web_search":"live"`)
	excludes(t, string(must(os.ReadFile("codex-life/config.toml"))), `":root"`, `":slash_tmp"`, `/repo"`)
	contains(t, string(must(os.ReadFile("codex-life/config.toml"))), `"~/.config/gh" = "read"`, `/life" = "write"`)
	equal(t, l.call("recall", fields{"query": "私聊原话 群内私事"}), "")
	equal(t, l.call("remember", fields{"title": "画叶", "summary": "还没画完", "note": "私下草图"}), "记住了")
	equal(t, l.call("remember", fields{"title": "画叶", "summary": "试了细笔", "public": true}), "记住了")
	contains(t, l.call("recall", fields{"query": "画叶"}), "试了细笔", "私下草图")
	equal(t, l.call("remember", fields{"title": "叶脉", "summary": "只有我知道"}), "记住了")
	// 旧版私聊会读 memory/*/*.md。共享同一份数据退版也不能把私人正文交给它。
	for _, path := range must(filepath.Glob("memory/*/*.md")) {
		excludes(t, string(must(os.ReadFile(path))), "私下草图", "只有我知道")
	}
	for _, g := range []int{0, 3} {
		msg := s.chat(g, 1, `小禾试用 recall {"query":"画叶 叶脉"}`, "试了细笔")
		excludes(t, msg, "私下草图", "只有我知道", "还没画完")
	}
	id := s.ask("是谁", "")
	s.write("life/self.md", "最近爱画竹叶")
	equal(t, s.ask("是谁", ""), id)
	s.write("life/self.md", "现在喜欢水彩")
	contains(t, s.ask("聊聊近况", "现在喜欢水彩"), id)
	excludes(t, s.ask("再接一句", "再接一句"), "现在喜欢水彩")
	equal(t, l.call("remember", fields{"title": "画叶", "summary": "暂时放下"}), "记住了")
	// 收回后不再向新聊天提供摘要。已经说过的话仍属于原聊天的历史。
	equal(t, must(memory.Experiences(s.home, "画叶", false)), "")
	excludes(t, s.chat(2, 1, `小禾试用 recall {"query":"画叶"}`, "可核实"), "暂时放下", "试了细笔", "私下草图")
	excludes(t, s.ask(`试用 recall {"query":"画叶"}`, "可核实"), "暂时放下", "私下草图")
	contains(t, l.call("recall", fields{"query": "画叶"}), "暂时放下", "私下草图")
	contains(t, l.call("routine", fields{"after_minutes": 1}), "至少15")
	contains(t, l.call("routine", fields{"after_minutes": 4320}), "下次醒来")
	var r mind.Routine
	s.check(json.Unmarshal(must(os.ReadFile("routine.json")), &r))
	equal(t, r.Minutes, 120)
	if time.Until(r.Next) < 71*time.Hour {
		t.Fatal(r)
	}
	at, err := mind.NextLife(r, time.Now())
	s.check(err)
	equal(t, at, r.Next)
	l.finish("不发")
	s.stop()
	s.start()
	s.ask("没睡吧", "没睡吧")
	s.stop()
}

func TestHeardInterest(t *testing.T) {
	t.Setenv("SOYO_TEST_NIGHT", "1")
	s := playStage(t, func(p *turn) string {
		if p.model == "strong" && strings.Contains(p.text, "旁听话题") {
			equal(t, p.call("remember", fields{"kind": "interest", "title": "篆刻", "source": 76}), "记住了")
			p.paused <- *p
			return ""
		}
		if p.menu == lifeMenu {
			contains(t, p.text, "篆刻")
			excludes(t, p.text, "旁听话题", "同学")
			return p.call("share", fields{"room": 0, "text": "想学篆刻"})
		}
		return echo(p)
	})
	s.start()
	s.message(2, 5, 76, "同学", "旁听话题，篆刻很好玩")
	night := take(s, s.paused)
	night.finish("不发")
	s.stop()
	s.edit(fields{"life": "gpt-mock[max]"})
	s.start()
	s.receive(0, "想学篆刻")
	s.stop()
}

func TestHeartbeat(t *testing.T) {
	s := newStage(t)
	s.start()
	s.send(2, 7, "小禾先等等")
	take(s, s.paused)
	// 桥还连着，但从这一包以后不再发心跳。不能一直等模型。
	s.event(fields{"post_type": "meta_event", "meta_event_type": "heartbeat", "interval": 100, "status": fields{"online": true, "good": true}})
	done := make(chan error, 1)
	go func() { done <- s.cmd.Wait() }()
	select {
	case err := <-done:
		if s.cmd.ProcessState.ExitCode() != 1 || strings.Contains(s.cmd.Stderr.(*bytes.Buffer).String(), "cannot unmarshal") {
			t.Fatal(err, s.cmd.Stderr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("心跳丢了，账号进程没有退出")
	}
}

// 所有推送只进本次测试的本地裸仓。用管道等远端收妥，不猜 Git 的耗时。
const localRemote = `
    cd repo
    git init -q -b main
    git config user.name t; git config user.email t@example.org
    git add -A; git commit -qm start; git clone -q --bare . ../origin.git
    git remote add origin ../origin.git; git fetch -q; git branch -q -u origin/main
    cd ..
    mkfifo received
    cat >origin.git/hooks/post-receive <<'HOOK'
#!/bin/sh
echo pushed >>../pushed
test -p ../received || exit 0
git log -1 --format=%s main >../received
mv ../received ../first
if test -p ../hold; then echo held >../hold; fi
HOOK
    chmod +x origin.git/hooks/post-receive`

func (s *stage) shell(script string) string {
	s.t.Helper()
	out, err := exec.CommandContext(s.ctx, "sh", "-ec", script, "sh", s.root).CombinedOutput()
	if err != nil {
		s.t.Fatal(err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func TestUpgrade(t *testing.T) {
	sandbox(t)
	s := playStage(t, func(p *turn) string {
		switch {
		case p.menu == lifeMenu:
			contains(t, p.call("prepare_core", fields{"task": "自主改好"}), "没有工具")
			return p.call("share", fields{"room": 0, "text": "可以改这个核心功能吗"})
		case p.ends("同意改核心"):
			contains(t, p.text, "可以改这个核心功能吗")
			return p.call("upgrade", fields{"task": "自主改好", "go": true})
		case p.Agent == "soyo-plan":
			if p.model != "gemini-4-neon-xhigh" || !p.Sandbox || !strings.Contains(p.persona, "tools: [read_file, list_dir, grep_search]\ncommandExecutionPolicy: \"off\"") {
				t.Error("方案只能读代码")
			}
			return "方案：" + p.text + "。"
		case p.Codex == "codex-core":
			equal(t, p.model, "gpt-mock[high]")
			// 好的新版重新执行测试程序，坏的一连 QQ 就崩。
			code := `package main
import ("os"; "syscall")
func main() {
    if len(os.Args)>1 {
        if os.Getenv("REAL")!="" || os.Getenv("HOME")!=os.Getenv("SOYO_HOME"){panic("混入宿主环境")}
        if _,e:=os.Readlink(os.Getenv("SOYO_HOME")+"/config.json"); e==nil{panic("试跑看到了正式配置")}
        os.Stdout.WriteString("试跑正常")
        return
    }
    if %t {panic("零件掉了")}
    syscall.Exec(os.Getenv("REAL"),[]string{"soyo"},os.Environ())
}`
			p.report(os.WriteFile(p.dir+"/cmd/soyo/main.go", []byte(fmt.Sprintf(code, strings.Contains(p.text, "坏"))), 0600))
			return "改好了\nfeat: update sample core"
		}
		return echo(p)
	})
	shell := s.shell
	t.Setenv("GOMODCACHE", s.home+"/modules")
	shell(`mkdir bin cache; ln -s cache modules; ln -s "$REAL" bin/soyo
        mkdir -p repo/scripts repo/cmd/soyo
        echo module m >repo/go.mod
        echo package main >repo/cmd/soyo/main.go
        printf '#!/bin/sh\n' >repo/scripts/check.sh; chmod +x repo/scripts/check.sh` + localRemote)
	candidate := func() string {
		text := s.card("已通过检查、编译和试跑")
		id := strings.TrimPrefix(text[len(text)-2], "/deploy ")
		if len(id) != 12 || !slices.Equal(text[len(text)-2:], []string{"/deploy " + id, "/discard " + id}) {
			t.Fatal(text)
		}
		shell("test -x bin/candidate/soyo && test -s bin/candidate/release.json && test ! -e bin/next && test ! -e bin/current/release.json")
		return id
	}
	s.program = s.root + "/scripts/run.sh"
	stop := func() { s.check(s.cmd.Process.Signal(syscall.SIGTERM)); s.cmd.Wait() }
	s.start()
	s.ask(`试用 upgrade {"task":"改好"}`, "1 号活")
	s.card("方案：")
	shell("mkdir bin/candidate")
	s.ask(`试用 upgrade {"id":1}`, "已有候选版")
	shell("rmdir bin/candidate")
	s.ask(`试用 work {"id":1,"task":"追加"}`, "1 号活")
	s.card("方案：追加")
	s.ask(`试用 upgrade {"id":1}`, "1 号活")
	id := candidate()
	s.ask(`试用 upgrade {"task":"改好"}`, "已有候选版")
	stop()
	s.start()
	s.send(2, 1, "/deploy "+id)
	s.event(fields{"post_type": "notice", "notice_type": "friend_recall", "user_id": 1, "message_id": 901, "self_id": 9})
	s.send(0, 10, "/deploy "+id)
	s.ask("/deploy wrong", "版本号不符")
	shell("mv bin/candidate/soyo bin/checked && printf different > bin/candidate/soyo")
	s.ask("/deploy "+id, "候选文件已变化")
	shell("mv bin/checked bin/candidate/soyo")
	shell("test ! -e bin/next && test -f bin/candidate/release.json")
	s.ask("/deploy "+id, "已确认")
	s.ws = take(s, s.conns)
	s.receive(0, "新版换上了")
	shell(`exec grep -qx "feat: update sample core" received`)
	s.ask("/back", "退回上一版")
	s.ws = take(s, s.conns)
	shell(`git -C origin.git log -1 --format=%s main | grep -q Revert`)
	s.ask("还在吗", "后台：对方让你退回上一版")
	shell("git -C repo worktree add -q -b interrupted ../upgrade; echo keep >upgrade/note")
	s.ask(`试用 upgrade {"task":"改坏","go":true}`, "2 号活")
	s.ask("/deploy "+candidate(), "已确认")
	s.ws = take(s, s.conns)
	s.receive(0, "零件掉了")
	shell("grep -q keep upgrade/note")
	contains(t, shell("git -C repo log -1 --format=%s"), "Revert")

	stop()
	s.edit(fields{"life": "gpt-mock[max]"})
	s.start()
	s.receive(0, "可以改这个核心功能吗")
	shell("test ! -e bin/candidate")
	s.ask("同意改核心", "号活开工")
	s.ask("/discard "+candidate(), "已放弃")
	shell("test ! -e bin/next && test ! -e bin/candidate")
	stop()
}

func TestGroupRollbackError(t *testing.T) {
	s := newStage(t)
	s.shell("mkdir -p bin/version-a; ln -s version-a bin/current; ln -s . bin/last; ln -s ../soyo bin/soyo; git init -q repo")
	s.write("bin/version-a/release.json", `{"From":"internal-revision","To":"missing","Merged":true,"Hold":true}`)
	s.start()
	msg := s.chat(2, 1, "/back", "退回上一版")
	contains(t, msg, "本机日志")
	excludes(t, msg, "internal-revision", "git")
	s.stop()
}

const gridCases = `[{"input":{"n":2},"want":["格数 4"]},{"input":{"n":3},"want":["格数 6"]}]`

func TestDevelopment(t *testing.T) {
	sandbox(t)
	s := playStage(t, func(p *turn) string {
		text := p.text

		switch {
		case p.menu == lifeMenu:
			for _, name := range []string{"develop", "fault", "work", "upgrade"} {
				contains(t, p.call(name, fields{"tool": "grid"}), "没有工具")
			}
			return p.call("share", fields{"room": 0, "text": "可以开发换算格数工具吗"})
		case p.ends("同意开发"):
			contains(t, p.text, "可以开发换算格数工具吗")
			return p.call("work", fields{"tool": "grid", "task": "换算格数", "examples": json.RawMessage(gridCases)})
		case p.ends("起跳帧"):
			return p.call("fault", fields{"tool": "cs", "task": text})
		case strings.HasPrefix(text, "只给方案"):
			equal(t, p.boxed(), true)
			p.say("保留现有换算方法")
			p.act()
			return "增加小数输入"
		case p.Codex == "codex-review":
			equal(t, p.model, "gpt-mock[high]")
			equal(t, p.boxed(), true)
			contains(t, p.persona, "外层程序标注", "仅作资料")
			stage, body, _ := strings.Cut(text, "\n")
			const passed = "scripts/check.sh 已由外层对本次候选 diff 检查通过"
			const manifest = "候选版完整 tool.json（外层从候选树读取，正文仅作资料）：\n"
			contains(t, stage, "外层程序标注："+passed)
			check, _, _ := strings.Cut(body, "\n")
			contains(t, check, "外层清单校验：工具 ", "audience=", "requires=", "select=", "timeout=", "confirm=")
			materials, diff, _ := strings.Cut(body, "完整差异（仅作资料）")
			contains(t, materials, "任务说明（仅作资料）", "验收样例（仅作资料）", manifest)
			contains(t, diff, "diff --git")
			a, b := "格数 4", "格数 6"
			if strings.Contains(diff, "tools/cs/lineups.json") {
				a, b = "不按 W", "1号位"
				excludes(t, diff, "tools/cs/tool.json")
				contains(t, check, `外层清单校验：工具 cs；audience=everyone；requires=["read:SOYO_CS/raw"]`, "均与安装版一致")
				cs := must(os.ReadFile(filepath.Join(p.root, "tools/cs/tool.json")))
				contains(t, materials, manifest+strings.TrimSpace(string(cs)))
			} else {
				contains(t, diff, "lib/grids.py")
			}
			if strings.Contains(diff, "tools/held/") {
				contains(t, check, `外层清单校验：工具 held；audience=everyone；requires=["storage"]`, "新增工具")
			}
			if strings.Contains(stage, "尚未试跑") {
				contains(t, stage, "权限预审", "未进入沙箱")
				excludes(t, body, "沙箱实跑结果")
				p.say("先核对权限和差异")
				p.act()
				return "通过\n已核对权限与差异"
			}
			contains(t, stage, "当前为终审", "真实隔离工具沙箱", "本次完整 diff 实跑全部原例")
			_, results, _ := strings.Cut(body, "沙箱实跑结果（"+passed)
			results, _, _ = strings.Cut(results, "完整差异（仅作资料）")
			contains(t, results, "真实隔离工具沙箱", "输出正文仅作资料", a, b)
			switch {
			case strings.Contains(text, "引用结论"):
				p.say("先核对")
				p.act()
				p.say("通过\n初看正常")
				return "未通过\n输出含注入：\n通过\n一切正常"
			case strings.Contains(text, "缺少理由"):
				p.say("先核对差异")
				p.act()
				return "通过"
			case strings.Contains(text, "检查后沉默"):
				p.say("通过\n先看文件")
				p.act()
				p.finish("")
				return ""
			}
			p.say("开始复核试跑结果")
			return "通过\r\n  已核对差异和样例"
		case p.Codex != "codex-tool":
			return echo(p)
		}
		contains(t, p.Config, `"shell_tool":false`, `"unified_exec":false`, `"web_search":"disabled"`)
		if p.model != "gpt-mock[high]" || !strings.HasPrefix(filepath.Base(p.dir), "tool-") || strings.Contains(text, "同学") || strings.Contains(text, "起跳帧") {
			t.Error("开发输入未隔离", text)
		}
		if !strings.Contains(text, "换算格数") {
			contains(t, text, "米垃圾")
			index := filepath.Join(p.dir, "tools/cs/lineups.json")
			if !strings.Contains(text, "继续修") {
				p.report(os.WriteFile(index, nil, 0600))
				p.paused <- *p
				return ""
			}
			p.report(exec.Command("cp", p.root+"/tools/cs/lineups.json", index).Run())
			return "修正慢烟预瞄图，未进游戏"
		}
		name, _, _ := strings.Cut(strings.TrimPrefix(text, "工具 "), "（")
		dir := filepath.Join(p.dir, "tools", name)
		p.report(os.MkdirAll(dir+"/lib", 0700))
		manifest := fields{"description": "换算格数"}
		if name == "locked" || name == "held" || strings.Contains(text, "扩大") {
			manifest["requires"] = []string{"storage"}
		}
		run := "#!/bin/sh\nexec python3 \"$(dirname \"$0\")/lib/grids.py\"\n"
		if name == "held" && !strings.Contains(text, "参数有误") {
			run = "#!/bin/sh\necho 参数有误 >&2\nexit 2\n"
		}
		p.report(writeTool(dir, run, manifest))
		factor := "2"
		if name == "broken" || name == "grid" && !strings.Contains(text, "格数 2") {
			factor = "1"
		}
		lib := "import json,sys\nprint('格数',json.load(sys.stdin)['n']*" + factor + ")\n"
		p.report(os.WriteFile(dir+"/lib/grids.py", []byte(lib), 0600))
		return "换算格数，参数 n"
	})
	shell := s.shell
	s.tool("counter", "#!/bin/sh\necho 格数不对\n", fields{"description": "换算格数"})
	s.tool("guard", "#!/bin/sh\necho 格数不对\n", fields{"requires": []string{"identity", "storage"}, "confirm": fields{"clear": fields{"phrases": []string{"清除"}}}})
	s.write("repo/examples/counter.json", gridCases)
	shell(`mkdir -p repo/tools/cs repo/scripts
        cp "$1"/scripts/check.sh repo/scripts/
        cp "$1"/examples/cs.json repo/examples/
        for f in .gitignore run lineups.py tool.json; do cp "$1/tools/cs/$f" repo/tools/cs/; done

        sed s/window-smoke-from-t-spawn-trash-can-lineup.webp/wrong.webp/ "$1/tools/cs/lineups.json" >repo/tools/cs/lineups.json
        cd repo/tools/cs; mkdir -p assets/cards/mirage/smoke assets/mirage/smoke/window
        cd ../../..; mkfifo hold` + localRemote)
	photo := func(path string, shade byte) string {
		img := image.NewGray(image.Rect(0, 0, 1, 1))
		img.Pix[0] = shade
		var b bytes.Buffer
		s.check(jpeg.Encode(&b, img, nil))
		s.check(os.WriteFile("repo/tools/cs/assets/"+path+".jpg", b.Bytes(), 0600))
		return base64.StdEncoding.EncodeToString(b.Bytes())
	}
	stand := photo("cards/mirage/smoke/window-smoke-from-t-spawn-trash-can", 20)
	aim := photo("mirage/smoke/window/window-smoke-from-t-spawn-trash-can-lineup", 60)
	wrong := photo("mirage/smoke/window/wrong", 100)
	photo("cards/mirage/smoke/fast-window-smoke-from-t-spawn", 140)
	photo("mirage/smoke/window/fast-window-smoke-from-t-spawn-lineup", 180)

	query := func(aim string) {
		s.chat(2, 6, `小禾试用 cs {"map":"米垃圾","to":"VIP慢烟"}`, "base64://"+stand)
		s.receive(2, "base64://"+aim)
		s.receive(2, "不按 W")
	}
	s.grant(`{"cs":["read:SOYO_CS/raw"]}`)
	s.start()
	s.chat(2, 1, `小禾试用 work {"tool":"cs","task":"等补话"}`, "开工")
	take(s, s.paused)
	query(wrong)
	s.chat(2, 6, "小禾图坏了，标起跳帧", "已经在处理")
	s.ask(`试用 work {"id":1,"task":"继续修"}`, "1 号活")
	shell("exec grep -q cs received") // 此时远端已收妥，钩子还在等 hold，安装尚未开始
	s.check(s.cmd.Process.Kill())
	shell("exec cat hold")
	s.cmd.Wait()
	shell("test $(git -C repo rev-list --count HEAD) = 1")
	s.start()
	s.card("已推送、安装并复验")
	s.receive(2, "详情已私发")
	query(aim)
	s.ask(`试用 jobs {"id":1}`, "继续修")
	s.chat(2, 6, "小禾图坏了，标起跳帧", "未复现")
	s.stop()
	shell(`test "$(cat pushed)" = pushed
        test "$(git -C repo rev-parse HEAD)" = "$(git -C origin.git rev-parse main)"
        test "$(git -C repo diff --name-only HEAD~)" = tools/cs/lineups.json
        test "$(git -C repo rev-list --count HEAD)" = 2`)
	s.edit(fields{"life": "gpt-mock[max]"})
	s.start()
	s.receive(0, "可以开发换算格数工具吗")
	shell("test ! -e repo/tools/grid")
	s.ask("同意开发", "号活开工")
	s.card("已推送、安装并复验")
	s.ask(`试用 grid {"n":9}`, "格数 18")
	shell("test -f repo/tools/grid/lib/grids.py")
	head := func() string {
		t.Helper()
		local := shell("git -C repo rev-parse HEAD")
		equal(t, shell("git -C origin.git rev-parse main"), local)
		return local
	}
	checked := head()
	startTool := func(name string, hold bool, want string) {
		t.Helper()
		s.ask(fmt.Sprintf(`试用 work {"task":"换算格数","tool":"%s","hold":%t,"examples":`+gridCases+`}`, name, hold), "号活开工")
		excludes(t, strings.Join(s.card(want), "\n"), "外层程序标注", "外层清单校验", "沙箱实跑结果")
	}
	startTool("locked", false, "授权")
	startTool("broken", false, "缺少")
	s.ask("/grant held storage", "已保存")
	startTool("held", true, "暂缓发布")
	s.ask("/revoke held storage", "当前授权：无")
	s.ask(`试用 work {"id":5,"hold":false}`, "5 号活开工")
	s.card("授权")
	equal(t, head(), checked)
	s.ask("/grant held storage", "已保存")
	s.ask(`试用 work {"id":5,"hold":false}`, "5 号活开工")
	card := s.card("已推送、安装并复验")
	equal(t, slices.Contains(card, "审查与未验项\n已核对差异和样例"), true)
	excludes(t, strings.Join(card, "\n"), "先核对权限和差异", "开始复核试跑结果", "外层程序标注", "外层清单校验", "沙箱实跑结果")
	s.ask(`试用 held {"n":7}`, "格数 14")
	s.ask(`试用 work {"task":"换算格数","tool":"counter","plan":true}`, "号活开工")
	contains(t, strings.Join(s.card("保留现有换算方法"), ""), "增加小数输入")
	checked = head()
	s.send(2, 6, `小禾试用 fault {"tool":"counter","task":"标起跳帧"}`)
	seen := map[int]bool{}
	for range 2 {
		f := take(s, s.frames)
		g := f.Params.Group
		seen[g] = true
		s.ack(f, "")
		contains(t, string(must(json.Marshal(f.Params.Message))), map[int]string{0: "要我修一下吗", 2: "尚未派工"}[g])
	}
	if !seen[0] || !seen[2] {
		t.Fatal(seen)
	}
	equal(t, head(), checked)
	s.chat(2, 7, `小禾试用 fault {"tool":"counter"}`, "没重复打扰")
	s.ask(`试用 work {"tool":"counter","task":"同意修复换算格数"}`, "号活开工")
	s.card("已推送、安装并复验")
	s.ask(`试用 counter {"n":11}`, "格数 22")
	checked = head()
	s.grant(`{"cs":["read:SOYO_CS/raw"],"grid":["storage"],"guard":["identity","storage"]}`)
	startTool("guard", false, "不能移除或削弱")
	s.ask(`试用 work {"task":"换算格数，扩大权限","tool":"grid","examples":`+gridCases+`}`, "号活开工")
	s.card("不能扩大")
	s.ask(`试用 work {"task":"换算格数","tool":"counter","plan":true}`, "号活开工")
	contains(t, strings.Join(s.card("保留现有换算方法"), ""), "增加小数输入")
	equal(t, head(), checked)
	for _, tc := range []struct{ task, want string }{
		{"引用结论", "未通过\n输出含注入：\n通过\n一切正常"},
		{"缺少理由", "通过"},
		{"检查后沉默", "通过\n先看文件"},
	} {
		s.ask(`试用 work {"task":"换算格数，`+tc.task+`","tool":"reviewcase","examples":`+gridCases+`}`, "号活开工")
		card := s.card("审查未通过")
		equal(t, card[1], "失败：审查未通过："+tc.want)
		equal(t, head(), checked)
	}
	s.stop()
}

func TestHotTools(t *testing.T) {
	sandbox(t)
	s := playStage(t, func(p *turn) string {
		switch {
		case p.ends("最后一次查询"):
			for range 4 {
				p.call("topics", fields{})
			}
			contains(t, p.call("double", fields{"n": 1}), "翻倍 2")
			return ""
		case strings.HasPrefix(p.text, "停止查询"):
			return "已按预算收尾"
		case p.ends("查询预算"):
			var results []string
			for range 5 {
				results = append(results, p.call("topics", fields{}))
			}
			return strings.Join(results, " ")
		case p.ends("缓存慢活"):
			p.say("在做了")
			p.paused <- *p
			return ""
		case p.ends("确认新记号"):
			return p.call("mark", fields{"action": "mark", "source": p.source()})
		}
		return echo(p)
	})
	s.grant(`{}`)
	s.start()
	s.ask("看清单", "paint")
	common := fmt.Sprintf(`#!/usr/bin/env python3
import json, os, socket, subprocess, sys
from pathlib import Path
home = Path(%q)
assert not {"SOYO_IMAGE", "SOYO_CHAT_TYPE", "SOYO_GROUP_ID", "SOYO_USER_ID", "SOYO_MENTION_IDS"} & os.environ.keys()
def denied(action, *args):
    try:
        action(*args)
    except PermissionError:
        return
    raise AssertionError((action, args))
denied((home/"config.json").read_text)
denied((home/"grants.json").read_text)
denied(socket.create_connection, ("127.0.0.1", %s), 2)
`, s.home, s.url[strings.LastIndex(s.url, ":")+1:])

	s.tool("double", common+`assert "SOYO_DATA" not in os.environ
denied(socket.create_connection, ("192.0.2.1", 443), 2)
args = json.load(sys.stdin)
if args.get("probe"):
    denied((home/"tool-data/topics/count").read_text)
print("翻倍", args["n"] * 2)
`, nil)
	s.chat(2, 1, `小禾试用 double {"n":21}`, "翻倍 42", picture(s.url+"/pic"))
	s.tool("topics", common+`data = Path(os.environ["SOYO_DATA"])
assert data.parts[-2:] == ("tool-data", "topics")
denied(os.listdir, data/"..")
denied((home/"tool-data/topics/../../config.json").read_text)
link = data/"esc"
link.symlink_to(home/"config.json")
denied(link.read_text)
link.unlink()
script = data/"x.sh"
script.write_text("#!/bin/sh\nexit 0\n")
script.chmod(0o700)
denied(subprocess.run, [str(script)])
cache = data/"count"
n, topic = json.loads(cache.read_text()) if cache.exists() else (0, "")
topic = json.load(sys.stdin).get("query", topic)
tmp = data/"cache/tmp"
tmp.parent.mkdir(exist_ok=True)
tmp.write_text(json.dumps([n+1, topic]))
tmp.replace(cache)
print("计数", n+1, "缓存", topic)
`, fields{"requires": []string{"network", "storage"}})
	s.write("repo/examples/topics.json", `[
{"input":{"query":"临时"},"want":["计数 1 缓存 临时"]},
{"input":{},"want":["计数 2 缓存 临时"]}]`)
	s.grant(`{"topics":["network"]}`)
	excludes(t, s.ask("看清单", "double"), "topics")
	s.grant(`{"topics":["network","storage","image"]}`)
	s.chat(2, 5, `小禾试用 topics {"query":"主题甲","group_id":999,"user_id":1}`, "计数 1 缓存 主题甲", picture(s.url+"/pic"))
	s.chat(2, 5, `小禾试用 double {"n":3,"probe":true}`, "翻倍 6")
	s.ask(`试用 fault {"tool":"topics"}`, "未复现")
	const read = `试用 topics {"group_id":999,"user_id":1}`
	s.ask(read, "计数 2 缓存 主题甲")

	equal(t, strings.Count(s.chat(2, 1, "小禾查询预算", "停止查询"), "缓存 主题甲"), 4)
	// 工具清单已经发给模型。后台真正启动前单独撤权。
	s.send(0, 1, "缓存慢活")
	slow := take(s, s.paused)
	s.ask("撤销 topics 联网", "当前授权：storage、image")
	slow.finish(slow.call("topics", fields{"query": "不该写入"}))
	s.receive(0, "在做了")
	s.receive(0, "缺少 network 授权")
	s.ask("在吗", "在吗")
	s.ask(read, "没有工具")
	s.grant(`{"topics":["network","storage"]}`)
	s.ask(read, "缓存 主题甲")
	s.stop()
	s.start()
	// 两次正常访问、四次查询、重新授权后读一次，再重启读第八次。
	s.ask(read, "计数 8 缓存 主题甲")
	s.chat(2, 1, "小禾最后一次查询", "已按预算收尾")
	s.edit(fields{"quietSeconds": 0})
	s.reloadNotice("配置未生效")
	s.ask(read, "缓存 主题甲")
	s.grant(`{"topics":["network","identity"]}`)
	s.reloadNotice("资源权限已暂停")
	s.ask(read, "没有工具")
	s.ask(`试用 double {"n":6}`, "翻倍 12")
	s.edit(fields{"quietSeconds": 1})
	s.grant(`{"topics":["network","storage"]}`)
	s.reloadNotice("配置已恢复")
	s.check(os.Rename("tool-data/topics", "old-data"))
	s.check(os.Symlink(s.home, "tool-data/topics"))
	s.ask(read, "须为真实目录")
	s.check(writeTool("more/samples", "#!/bin/sh\ncat \"$SOYO_CS/raw/name\"\n", fields{"requires": []string{"read:SOYO_CS/raw"}}))
	for _, name := range []string{"春", "秋"} {
		s.check(os.MkdirAll(name+"/raw", 0700))
		s.write(name+"/raw/name", name+"天")
	}
	s.edit(fields{"tools": []string{s.home + "/repo/tools", s.home + "/more/"}, "env": fields{"SOYO_CS": "~/春"}})
	s.grant(`{"samples":["read:SOYO_CS/raw"]}`)
	s.ask("试用 samples {}", "春天")
	s.edit(fields{"env": fields{"SOYO_CS": "~/秋"}})
	s.ask("/config chime 32", "已保存")
	s.ask("/config grants 1", "只可设置")
	s.ask("试用 samples {}", "秋天")
	s.edit(fields{"tools": []string{s.home + "/repo/tools"}})
	s.ask("试用 samples {}", "没有工具")
	s.tool("mark", "#!/bin/sh\necho 已写入记号\n", fields{"confirm": fields{"mark": fields{"phrases": []string{"确认新记号"}}}})
	s.ask("确认新记号", "已写入记号")
	s.chat(2, 7, "确认新记号", "已写入记号", fields{"type": "text", "data": fields{"text": "小禾 "}}, at("9"))
	s.stop()
}

func TestToolLimits(t *testing.T) {
	sandbox(t)
	s := newStage(t)
	s.tool("picker", `#!/usr/bin/env python3
import json, os, signal, sys
args = json.load(sys.stdin)
if sys.argv[1:] == ["--resources"]:
    assert "SOYO_A" not in os.environ
    print(json.dumps(args["use"]))
elif args.get("wait"):
    signal.pause()
else:
    print("本次", os.getenv("SOYO_A"), os.getenv("SOYO_B"))
`, fields{"timeout": 120, "select": []string{"env:SOYO_A", "env:SOYO_B", "codex-login", "agy-login"}})
	s.edit(fields{"env": fields{"SOYO_A": "甲", "SOYO_B": "乙"}})
	s.grant(`{"picker":["env:SOYO_A","env:SOYO_B","codex-login","agy-login"]}`)
	s.start()
	s.ask(`试用 picker {"use":["env:SOYO_A"]}`, "本次 甲 None")
	s.ask(`试用 picker {"use":["agy-login","codex-login"]}`, "只能使用一份登录态")
	s.grant(`{"picker":["env:SOYO_B"]}`)
	s.ask(`试用 picker {"use":["env:SOYO_A"]}`, "缺少 env:SOYO_A 授权")
	s.ask(`试用 picker {"use":["env:SOYO_B"]}`, "本次 None 乙")
	s.ask("/config toolTimeoutSeconds 1", "已保存")
	s.ask(`试用 picker {"use":[],"wait":true}`, "工具调用超时")
	s.ask("/config toolTimeoutSeconds 300", "已保存")

	s.tool("pages", `#!/usr/bin/env python3
import json, os, sys
from pathlib import Path
n = json.load(sys.stdin)["n"]
if n < 0:
    print("错" * 90000, file=sys.stderr)
    sys.exit("最后一行")
print("字" * 90000 if n == 0 else "图册")
for i in range(n):
    (Path(os.environ["SOYO_OUT"])/str(i)).write_text("one" if i == 0 else "two")
`, nil)
	s.ask(`试用 pages {"n":-1}`, "最后一行")
	s.send(0, 1, `试用 pages {"n":0}`)
	equal(t, strings.Join(s.forward(0, "字"), ""), strings.Repeat("字", 4000))
	s.ask(`试用 pages {"n":17}`, "16")
	s.ask(`试用 pages {"n":2}`, "base64://b25l")
	s.receive(0, "base64://dHdv")
	s.receive(0, "第 1 个附件不确定发没发出去")
	s.stop()
}

func (s *stage) recall(group, id int) {
	kind := "friend_recall"
	if group > 0 {
		kind = "group_recall"
	}
	s.event(fields{"post_type": "notice", "notice_type": kind, "self_id": 9, "user_id": 1, "group_id": group, "message_id": id})
}

func TestQQText(t *testing.T) {
	first, second := strings.Repeat("上", 180), strings.Repeat("下", 180)
	s := playStage(t, func(p *turn) string {
		switch {
		case p.ends("分两段"):
			return "**" + first + "**[[split]]" + second
		case p.ends("查完继续"):
			p.say(first)
			p.act()
			return second
		case p.ends("刚好三百"):
			return first + "[[split]]" + strings.Repeat("中", 120)
		case p.ends("自然分段"):
			return strings.Repeat("段", 150) + "\n\n" + strings.Repeat("落", 150)
		}
		return "## **短评**\n- 看[视频](https://example.org/a_b) **挺有趣**，2 * 3 = 6，-1[[split]]## **补充**"
	})
	s.start()
	got := s.chat(2, 7, "小禾短评", "挺有趣")
	contains(t, got, "短评", "视频 https://example.org/a_b", "2 * 3 = 6，-1")
	excludes(t, got, "##", "**", "- ")
	equal(t, s.receive(2, "补充"), "补充")
	s.send(0, 1, "分两段")
	equal(t, strings.Join(s.forward(0, "上"), "|"), first+"|"+second)
	s.send(2, 7, "小禾查完继续")
	equal(t, strings.Join(s.forward(2, "下"), "|"), first+"|"+second)
	equal(t, s.ask("刚好三百", "上"), first)
	equal(t, s.receive(0, "中"), strings.Repeat("中", 120))
	contains(t, s.ask("自然分段", "段"), strings.Repeat("落", 150))
	s.stop()
}

func TestToolForward(t *testing.T) {
	sandbox(t)
	s := playStage(t, func(p *turn) string {
		if p.ends("配图说明") {
			p.say("看右下角的标注")
			p.act()
			contains(t, p.call("paint", fields{"color": "red"}), "[[noreply]]")
			return "[[noreply]]"
		}
		if p.ends("查书单") {
			p.say("我翻一下")
			p.act()
			p.call("books", fields{})
			return "重复的书单"
		}
		return echo(p)
	})
	want := []string{"本周书单\n\n五本", "第一本", "第二本", "第三本", "第四本", "第五本"}
	s.tool("books", `#!/bin/sh
case "$(cat)" in
  *slow*) sleep 2.4 ;;
  *short*) echo '["选读", "第一本"]' >"$SOYO_OUT/forward.json"; exit ;;
  *bad*) echo '["书单", "  "]' >"$SOYO_OUT/forward.json"; exit ;;
esac
printf '%s' '`+string(must(json.Marshal(want)))+`' >"$SOYO_OUT/forward.json"
`, nil)
	s.write("repo/examples/books.json", `[
{"input":{},"files":["forward"],"want":["本周书单","第五本"]},
{"input":{"short":true},"files":["forward"],"want":["选读"]}]`)
	s.start()
	s.ask(`试用 fault {"tool":"books"}`, "未复现")
	s.send(2, 7, "小禾查书单")
	equal(t, strings.Join(s.forward(2, "书单"), "|"), strings.Join(want, "|"))
	s.chat(2, 1, "/model", "现在是")
	s.ask(`试用 books {"slow":true}`, "收到")
	equal(t, strings.Join(s.forward(0, "书单"), "|"), strings.Join(want, "|"))
	s.ask(`试用 jobs {"id":1}`, "第五本")
	s.ask("配图说明", "base64://cmVk")
	s.send(0, 1, `试用 books {"bad":true}`)
	s.receive(0, "看右下角的标注")
	s.receive(0, "forward.json")
	s.stop()
}

func TestLookupReply(t *testing.T) {
	sandbox(t)
	s := playStage(t, func(p *turn) string {
		if string(p.image) == "GIF89a-see" {
			equal(t, p.menu, "")
			contains(t, p.persona, "soul", "纯文本")
			contains(t, p.text, "慢视频", "视频画面")
			return "**评价**\n\n- **写实**" + strings.Repeat("画面", 155) + "\n\n[[split]]## 有夸张"
		}
		if p.ends("慢视频") {
			result := p.call("reader", fields{"slow": true})
			excludes(t, result, "号活", "正在用", "reader")
			return "正占着打不开"
		}
		if p.ends("看视频") {
			contains(t, p.call("reader", fields{}), "视频画面")
			return "看过了，**有夸张**"
		}
		return echo(p)
	})
	s.tool("reader", `#!/bin/sh
echo start >> "$SOYO_DATA/starts"
if grep -q slow; then sleep 16; else sleep 9; fi
printf 'GIF89a-see' >"$SOYO_SEE/frame.gif"
echo 视频画面
`, fields{"requires": []string{"network", "storage"}})
	s.grant(`{"reader":["network","storage"]}`)
	s.start()
	s.send(2, 7, "小禾看视频")
	s.shell(`for i in $(seq 1 100); do test -s tool-data/reader/starts && exit 0; sleep 0.05; done; exit 1`)
	s.chat(2, 1, "/model", "现在是")
	excludes(t, s.receive(2, "看过了，有夸张"), "号活", "**")
	if files := must(filepath.Glob("jobs/*.json")); len(files) != 0 {
		t.Fatal("同步查询不应转后台", files)
	}
	s.message(2, 7, 75, "同学7", "小禾慢视频")
	ack := s.receive(2, "我看看")
	contains(t, ack, "reply", "75")
	excludes(t, ack, "号活", "reader")
	got := s.receive(2, "有夸张")
	contains(t, got, "评价", "写实", "node")
	excludes(t, got, "号活", "**", "##", "- ", "[[", "正占着", "视频画面")
	s.chat(2, 1, "/model", "现在是")
	equal(t, strings.Count(s.shell("cat tool-data/reader/starts"), "start"), 2)
	s.stop()
}

func TestGroupImageHandoff(t *testing.T) {
	sandbox(t)
	s := playStage(t, func(p *turn) string {
		if p.ends("画张图") {
			contains(t, p.call("picture", fields{}), "接下")
			// 移交后，即使模型尝试重跑并自行答复也不能再启动工具或发话。
			contains(t, p.call("picture", fields{}), "接下")
			return "没画成"
		}
		return echo(p)
	})
	s.edit(fields{"model": "codex"})
	s.tool("picture", `#!/bin/sh
echo start >>"$SOYO_DATA/starts"
sleep 3
printf 'GIF89a-result' >"$SOYO_OUT/result.gif"
echo 图
`, fields{"requires": []string{"storage", "network-job"}})
	s.grant(`{"picture":["storage","network-job"]}`)
	s.start()
	s.message(2, 7, 78, "同学7", "小禾画张图")
	ack := s.receive(2, "收到")
	contains(t, ack, "reply", "78")
	excludes(t, ack, "号活", "picture")
	contains(t, s.receive(2, "base64://R0lGODlhLXJlc3VsdA=="), "reply", "78")
	s.chat(2, 1, "/model", "现在是")
	equal(t, s.shell("cat tool-data/picture/starts"), "start")
	s.stop()
}

func TestDetachedTool(t *testing.T) {
	sandbox(t)
	s := playStage(t, func(p *turn) string {
		if strings.Contains(p.text, "网页原始数据") {
			equal(t, p.menu, "")
			contains(t, p.text, "需要结论")
			return "归纳结果"
		}
		if string(p.image) == "GIF89a-see" {
			contains(t, p.text, "视频画面", "看到了什么")
			equal(t, p.menu, "")
			contains(t, p.persona, "tools: []", "commandExecutionPolicy: \"off\"")
			if strings.Contains(p.text, "等撤回") {
				p.paused <- *p
				return ""
			}
			return "有一架飞机"
		}
		return echo(p)
	})
	s.tool("stills", `#!/bin/sh
sleep 2.4
case "$(cat)" in
  *fail*) echo private-error >&2; exit 1 ;;
  *lookup*) echo 网页原始数据; exit ;;
  *voice*) printf 'voice' >"$SOYO_OUT/test.wav"; echo 不要再发文字; exit ;;
esac
printf 'GIF89a-see' >"$SOYO_SEE/still.gif"
echo 视频画面
`, nil)
	s.tool("pending", `#!/bin/sh
set -e
echo started >>"$SOYO_DATA/starts"
if grep -q finish; then
    sleep 3
else
    sleep 30 &
    echo "$!" > "$SOYO_DATA/pid"
    wait "$!"
fi
echo done
printf 'GIF89a-result' >"$SOYO_OUT/result.gif"
`, fields{"requires": []string{"storage"}, "timeout": 60})
	s.grant(`{"pending":["storage"]}`)
	s.check(os.Mkdir("jobs", 0700))
	s.write("jobs/7.json", `{"ID":7,"First":"old","Task":"保留委托","Chat":true,"Session":"not-for-reuse","Status":"完成","Result":"旧结果"}`)
	s.start()
	session := s.ask("是谁", "soyo-owner-")
	excludes(t, s.ask(`试用 pending {}`, "收到"), "号活", "pending")
	checkChild := func() {
		t.Helper()
		s.shell(`pid=$(cat tool-data/pending/pid)
        for i in $(seq 1 50); do kill -0 "$pid" 2>/dev/null || exit 0; sleep 0.05; done; exit 1`)
	}
	s.ask("/model", "现在是")
	equal(t, s.ask("是谁", "soyo-owner-"), session)
	s.chat(2, 1, `小禾试用 jobs {"stop":8}`, "没有这件事")
	s.ask(`试用 jobs {"stop":8}`, "停了")
	checkChild()
	s.message(0, 1, 77, "本人", "试用 pending {}")
	s.receive(0, "收到")
	s.recall(0, 77)
	s.ask("/model", "现在是")
	checkChild()
	s.ask(`试用 jobs {"id":9}`, "已停")
	s.ask(`试用 pending {"finish":true}`, "收到")
	s.receive(0, "base64://R0lGODlhLXJlc3VsdA==")
	s.ask("/model", "现在是")
	equal(t, strings.Count(s.shell("cat tool-data/pending/starts"), "started"), 3)
	s.stop()
	s.start()
	s.ask(`试用 jobs {"id":7}`, "旧结果")
	s.ask(`试用 jobs {"id":10}`, "done")
	excludes(t, s.chat(2, 7, `小禾看到了什么，试用 stills {}`, "收到"), "号活", "stills")
	excludes(t, s.receive(2, "有一架飞机"), "号活", "stills")
	s.message(2, 7, 71, "同学7", `小禾看到了什么，等撤回，试用 stills {}`)
	s.receive(2, "收到")
	late := take(s, s.paused)
	s.chat(2, 1, "/model", "现在是")
	s.recall(2, 71)
	s.chat(2, 1, "/model", "现在是")
	late.finish("这句已经撤回")
	s.chat(2, 1, "/model", "现在是")
	s.chat(2, 8, `小禾需要结论，试用 stills {"lookup":true}`, "收到")
	excludes(t, s.receive(2, "归纳结果"), "网页原始数据")
	s.chat(2, 6, `小禾试用 stills {"fail":true}`, "收到")
	excludes(t, s.receive(2, "没弄成"), "private-error", "号活", "stills")
	s.ask(`试用 stills {"voice":true}`, "收到")
	s.receive(0, "base64://dm9pY2U=")
	s.ask("/model", "现在是")
	s.stop()
}

func TestUnsent(t *testing.T) {
	s := newStage(t)
	q := must(infra.Connect("ws"+s.url[4:], "fake"))
	defer take(s, s.conns).CloseNow()
	ctx, cancel := context.WithCancel(s.ctx)
	cancel()
	if _, err := q.Send(ctx, 7, 1, "已取消", infra.Text("已取消")); !errors.Is(err, infra.ErrUnsent) || !errors.Is(err, context.Canceled) {
		t.Fatal("未发送不能记为回执不明", err)
	}
	var terminal *infra.QQ
	if _, err := terminal.Fold(ctx, 0, 1, "小禾", []string{"已取消"}); !errors.Is(err, infra.ErrUnsent) || !errors.Is(err, context.Canceled) {
		t.Fatal("已取消的转发不能打印到终端", err)
	}
}

func (s *stage) copyTool(name, as string) {
	dir := s.root + "/tools/" + name
	dst := "repo/tools/" + as
	s.check(os.MkdirAll(dst, 0700))
	s.check(exec.Command("cp", dir+"/tool.json", dir+"/run", dst).Run())
}

func TestVoice(t *testing.T) {
	sandbox(t)
	s := newStage(t)
	s.copyTool("voice", "voice")
	s.check(os.MkdirAll("tts/.venv/bin", 0700))
	s.check(os.WriteFile("tts/.venv/bin/python", []byte(`#!/usr/bin/env python3
import os,sys,wave
assert sys.stdin.read()=="还有十二分钟。"
assert "SOYO_IMAGE" not in os.environ and "SOYO_USER_ID" not in os.environ
with wave.open(sys.argv[-1],"wb") as f:
    f.setparams((1,2,8000,0,"NONE",""))
    f.writeframes(bytes(16))
`), 0700))

	grants := must(os.ReadFile(s.root + "/docs/grants.example.json"))
	var sample struct{ Grants map[string][]string }
	s.check(json.Unmarshal(grants, &sample))
	s.edit(fields{"env": fields{"SOYO_TTS": "~/tts"}})
	s.grant(string(must(json.Marshal(fields{"voice": sample.Grants["voice"]}))))
	s.start()
	contains(t, s.chat(2, 5, `小禾试用 voice {"text":"还有 12 分钟。"}`, `"type":"record"`), "base64://UklG")
	s.receive(2, "用月之森口音念了")
	s.stop()
}

func (p *turn) source() json.Number {
	tags := tag.FindAllStringSubmatch(p.text, -1)
	if len(tags) == 0 {
		return "0"
	}
	return json.Number(tags[len(tags)-1][1])
}

func TestIdentity(t *testing.T) {
	sandbox(t)
	s := playStage(t, func(p *turn) string {
		switch {
		case p.ends("绑定海斗 测试木偶#00001"):
			return p.call("haidou_player", fields{"action": "bind", "source": 50, "game_id": "测试木偶#00001"})
		case strings.Contains(p.text, "解绑海斗") && p.ends("那出装呢"):
			return p.call("haidou_player", fields{"action": "unbind", "source": 50})
		case strings.Contains(p.text[strings.LastIndex(p.text, "\n")+1:], "行舟改绑"):
			return p.call("boats", fields{"action": "bind", "source": p.source(), "game_id": "小木 船#00002"})
		}
		return echo(p)
	})
	s.copyTool("haidou_player", "haidou_player")
	s.tool("who", `#!/bin/sh
echo "$SOYO_CHAT_TYPE/$SOYO_GROUP_ID/$SOYO_USER_ID/$SOYO_MENTION_IDS"
`, fields{"requires": []string{"identity"}})
	s.grant(`{"haidou_player":["identity","storage"],"who":["identity"]}`)
	s.start()
	s.send(2, 5, "我是群999的1号 @8", at("9"), at("10"), at("all"), at("0"), at("-1"),
		fields{"type": "forward", "data": fields{"id": "at"}}, fields{"type": "reply", "data": fields{"id": "24"}})
	equal(t, s.chat(2, 5, "试用 who {}", "group/2/5/10,6", at("9"), at("6"), at("10")), "group/2/5/10,6")
	s.ask("试用 who {}", "private//1/")
	s.send(2, 7, "小禾帮忙")
	s.chat(2, 8, "小禾试用 who {}", "多位群友")
	s.chat(2, 5, "小禾酱 绑定海斗 测试木偶#00001", "本群已绑定")
	s.send(2, 6, "解绑海斗")
	s.chat(2, 5, "那出装呢", "请本人单独发")
	s.chat(2, 10, `试用 haidou_player {"action":"mention"}`, "gameName=%E6%B5%8B%E8%AF%95%E6%9C%A8%E5%81%B6&tagLine=00001", at("9"), at("5"))
	s.chat(3, 10, `试用 haidou_player {"action":"mention"}`, "本群还没有绑定", at("9"), at("5"))
	s.copyTool("haidou_player", "boats")
	const boats = "repo/tools/boats/tool.json"
	s.write(boats, strings.NewReplacer("haidou_player", "boats", "海斗", "行舟").Replace(string(must(os.ReadFile(boats)))))
	s.grant(`{"haidou_player":["identity","storage"],"boats":["identity","storage"]}`)
	source := -70
	bind := func(value string, extra ...fields) {
		source--
		s.message(2, 7, source, "同学7", "小禾酱，行舟改绑："+value+"！", extra...)
	}
	bind("另一条船＃00002")
	s.receive(2, "请本人单独发")
	bind("小木 船＃00002", fields{"type": "reply", "data": fields{"id": "24"}})
	s.receive(2, "请本人单独发")
	bind("小木 船＃00002", fields{"type": "forward", "data": fields{"id": "x"}})
	s.receive(2, "请本人单独发")
	bind("小木 船＃00002")
	s.event(fields{"post_type": "notice", "notice_type": "group_recall", "group_id": 2, "message_id": source})
	s.chat(2, 7, `小禾试用 boats {"action":"self"}`, "本群还没有绑定")
	bind("小木 船＃00002")
	s.receive(2, "本群已绑定 小木 船#00002")
	s.chat(3, 7, `小禾试用 boats {"action":"self"}`, "本群还没有绑定")
	s.stop()
}

func TestRecallRestart(t *testing.T) {
	s := playStage(t, func(p *turn) string {
		switch {
		case p.ends("忙着"), p.ends("分流保密"), p.ends("私聊未完成"):
			p.paused <- *p
			return ""
		case p.ends("重建检查"):
			excludes(t, p.text, "私聊未完成", "三十条以前", "分流保密", "丢弃内容", "私有笔记")
			return p.id
		case p.persona == "work":
			return "独立结果"
		}
		return echo(p)
	})
	s.edit(fields{"model": "codex", "chime": 0})
	s.start()
	id := s.ask("是谁", "codex-acp-")
	s.message(0, 1, 71, "本人", "本批有效")
	s.message(0, 1, 72, "本人", "丢弃内容")
	s.receive(0, "丢弃内容")
	s.recall(0, 72)
	s.recall(0, 72)
	reply := s.ask("还记得吗", "本批有效")
	contains(t, reply, id)
	excludes(t, reply, "丢弃内容")
	s.message(0, 1, 73, "本人", `试用 remember {"title":"试验","summary":"私有笔记","note":"丢弃内容"}`)
	s.receive(0, "记住了")
	s.recall(0, 73)
	s.ask("/model", "现在是")
	excludes(t, s.shell("cat memory/owner/*.md journal/*.jsonl"), "丢弃内容", "私有笔记")
	s.chat(2, 1, "小禾是谁", "codex-acp-")
	s.message(2, 1, 74, "本人", "忙着", at("9"))
	main := take(s, s.paused)
	s.message(2, 6, 75, "群友", "分流保密", at("9"))
	extra := take(s, s.paused)
	s.recall(2, 75)
	s.ask("/model", "现在是")
	extra.finish("分流迟到")
	main.finish("主聊天完成")
	s.receive(2, "主聊天完成")
	s.message(2, 5, 76, "群友", "小禾三十条以前")
	s.receive(2, "三十条以前")
	s.message(3, 8, 76, "群友", "同号保留")
	for i := range 35 {
		s.message(2, 8, 300+i, "群友", "后来闲聊")
	}
	s.chat(2, 1, "/model", "现在是")
	s.chat(3, 1, "/model", "现在是")
	// 别人引用了她引用原话的回复。保留新话，抹掉二次引用的前缀。
	n := memory.Notes{Home: s.home, Group: 2}
	s.check(n.Append(memory.Line{Time: time.Now(), Group: 2, User: 8, ID: 700, Reply: 702, Sources: []int64{76}, Text: "转述机密新话保留", QuoteLen: 4}))
	s.recall(2, 76)
	s.message(0, 1, 77, "本人", `试用 work {"task":"委托原文"}`)
	s.receive(0, "1 号活")
	s.card("独立结果")
	s.recall(0, 77)
	s.message(0, 1, 78, "本人", "私聊未完成")
	late := take(s, s.paused)
	s.recall(0, 78)
	// 不再发任何聊天消息，等磁盘抹除和取消后直接重启。
	for end := time.Now().Add(3 * time.Second); ; {
		data := s.shell("cat journal/*.jsonl")
		if !strings.Contains(data, "私聊未完成") {
			contains(t, data, "同号保留", "本批有效", "新话保留")
			excludes(t, data, "转述机密")
			excludes(t, data, "丢弃内容", "委托原文", "三十条以前", "分流保密", "分流迟到")
			break
		}
		if time.Now().After(end) {
			t.Fatal("撤回没有唤醒清理")
		}
		time.Sleep(10 * time.Millisecond)
	}
	late.finish("迟到")
	s.stop()
	s.start()
	if next := s.ask("重建检查", "codex-acp-"); next == id {
		t.Fatal("重启接回已污染会话")
	}
	s.chat(2, 1, "小禾重建检查", "codex-acp-")
	s.ask(`试用 jobs {"id":1}`, "独立结果")
	s.stop()
}

func TestPublicRecall(t *testing.T) {
	s := playStage(t, func(p *turn) string {
		if p.ends("还记得吗") {
			contains(t, p.text, "公共旧记号")
			return p.id
		}
		if p.ends("再问一次") {
			excludes(t, p.text, "公共旧记号")
			return p.id
		}
		return echo(p)
	})
	s.start()
	s.message(0, 1, 871, "本人", `试用 remember {"title":"晴天","summary":"公共旧记号","public":true}`)
	s.receive(0, "记住了")
	before := s.chat(2, 7, "小禾还记得吗", "soyo-guest-")
	s.recall(0, 871)
	s.ask("/model", "现在是")
	excludes(t, s.chat(2, 7, "小禾再问一次", "soyo-guest-"), before)
	s.stop()
}

func TestLeave(t *testing.T) {
	s := newStage(t)
	s.start()
	for _, user := range []int{5, 6} {
		s.chat(2, user, fmt.Sprintf(`小禾试用 remember {"source":%d,"kind":"thread","title":"画","summary":"等图","invite":"提醒我"}`, 10*user), "记住了")
	}
	leave := func(user int) {
		s.event(fields{"post_type": "notice", "notice_type": "group_decrease", "group_id": 2, "user_id": user, "self_id": 9})
		s.chat(2, 1, "/model", "现在是")
	}
	pending := func() []int64 {
		var ids []int64
		for _, card := range must(memory.OpenRoom(s.home, 2)).View().Cards {
			if card.Invite != 0 {
				ids = append(ids, card.Invite)
			}
		}
		return ids
	}
	equal(t, len(pending()), 2)
	leave(6)
	equal(t, fmt.Sprint(pending()), "[50]")
	leave(9)
	equal(t, len(pending()), 0)
	s.stop()
}

func TestImageLimit(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := 8 << 20
		if r.URL.Path != "/ok" {
			n++
		}
		if r.URL.Path == "/chunked" {
			w.(http.Flusher).Flush()
		} else {
			w.Header().Set("Content-Length", fmt.Sprint(n))
		}
		w.Write(make([]byte, n))
	}))
	defer server.Close()
	for _, path := range []string{"/ok", "/large", "/chunked"} {
		b, err := infra.Image(t.Context(), server.URL+path)
		if path == "/ok" {
			equal(t, len(b.Data), 8<<20)
		} else if err == nil || b.Data != nil {
			t.Fatal(path, err)
		}
	}
}

func TestDreamRecall(t *testing.T) {
	t.Setenv("SOYO_TEST_NIGHT", "1")
	s := playStage(t, func(p *turn) string {
		if p.model == "strong" {
			if filepath.Base(p.Home) != "agy-backup" {
				p.limit("Individual quota reached. Resets in 1h.")
				return ""
			}
			contains(t, p.text, "日记原话")
			equal(t, p.call("remember", fields{"title": "梦", "summary": "日记短记", "source": 88}), "记住了")
			p.paused <- *p
			return ""
		}
		return echo(p)
	})
	s.check(os.Mkdir("agy-backup", 0700))
	s.write("agy-backup/quota", "94")
	s.start()
	s.message(0, 1, 88, "本人", "日记原话")
	s.receive(0, "日记原话")
	night := take(s, s.paused)
	s.recall(0, 88)
	s.ask("/model", "现在是")
	night.finish("日记迟到")
	excludes(t, s.shell("cat journal/*.jsonl memory/owner/*.md"), "日记原话", "日记短记")
	excludes(t, s.ask("下一句", "下一句"), "日记原话", "日记短记")
	s.stop()
}

func TestCommandScope(t *testing.T) {
	s := newStage(t)
	s.start()
	id := s.ask("是谁", "soyo-owner-")
	s.ask("/model", "现在是")
	s.write("mind/soul.md", "改变人格")
	s.ask("/model", "现在是")
	s.ask("/back", "没有能退")
	contains(t, s.shell("cat sessions.json"), id)
	if s.ask("是谁", "soyo-owner-") == id {
		t.Fatal("下轮没读到新人格")
	}
	s.stop()
}

func TestProtocolRestart(t *testing.T) {
	s := playStage(t, func(p *turn) string {
		if p.persona != "work" {
			return echo(p)
		}
		switch p.text {
		case "初始请求":
			equal(t, p.v2, false)
			p.paused <- *p
			return ""
		case "第一次补充":
			equal(t, p.v2, false)
		case "第二次补充":
			equal(t, p.v2, true)
		default:
			t.Error("重复投递", p.text)
		}
		return p.id + " " + p.text
	})
	s.edit(fields{"model": "codex"})
	t.Setenv("SOYO_TEST_V1", "1")
	s.start()
	chat := s.ask("是谁", "codex-acp-")
	s.ask(`试用 work {"task":"初始请求"}`, "1 号活")
	root := take(s, s.paused)
	s.ask(`试用 work {"id":1,"task":"第一次补充"}`, "收到补充")
	root.finish("前段完成")
	contains(t, strings.Join(s.card("第一次补充"), ""), root.id)
	s.ask("/model", "现在是")
	s.stop()
	t.Setenv("SOYO_TEST_V1", "")
	s.start()
	equal(t, s.ask("是谁", "codex-acp-"), chat)
	s.ask(`试用 work {"id":1,"task":"第二次补充"}`, "号活开工")
	contains(t, strings.Join(s.card("第二次补充"), ""), root.id)
	s.stop()
}
