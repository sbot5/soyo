package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/jpeg"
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

	"github.com/sbot5/soyo/internal/infra"
	"github.com/sbot5/soyo/internal/mind"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

type fields map[string]any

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
		model()
	case "soyo":
		next := mind.NextLife
		first := true
		mind.NextLife = func(r mind.Routine, now time.Time) (time.Time, error) {
			if first {
				first = false
				return now.Add(500 * time.Millisecond), nil
			}
			return next(r, now)
		}
		mind.Pause, mind.MaxWait, mind.Busy = 40*time.Millisecond, 120*time.Millisecond, 600*time.Millisecond
		mind.Calm, mind.Stable = 300*time.Millisecond, 300*time.Millisecond
		if _, err := os.Stat("night"); err == nil {
			at := time.Now().Add(500 * time.Millisecond)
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

func mcp(url, method string, params fields) string {
	data, err := json.Marshal(fields{"jsonrpc": "2.0", "method": method, "id": 1, "params": params})
	if err != nil {
		panic(err)
	}
	r, err := http.Post(url, "application/json", bytes.NewReader(data))
	if err != nil {
		panic(err)
	}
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

const lifeMenu = "rooms,share,routine,fault,develop,prepare_core"

func model() {
	backup := filepath.Base(os.Getenv("HOME")) == "agy-backup"
	if len(os.Args) > 1 && os.Args[1] == "usage" {
		quota, err := os.ReadFile(filepath.Join(os.Getenv("HOME"), "quota"))
		if err != nil || !backup {
			panic("备用号额度查询错误")
		}
		json.NewEncoder(os.Stdout).Encode(fields{"status": "SUCCESS", "response": "Gemini Models\tWeekly Limit Remaining\t" + string(quota) + "%\t" + time.Now().Add(time.Hour).Format(time.RFC3339) + "\nGemini Models\tFive Hour Limit Remaining\t90%\t"})
		return
	}
	in, out := json.NewDecoder(os.Stdin), json.NewEncoder(os.Stdout)
	var release, wake func()
	pending := map[string]int{}
	urls, menus, dirs := map[string]string{}, map[string]string{}, map[string]string{}
	agent := filepath.Base(os.Args[len(os.Args)-1])
	profile := os.Getenv("HOME") + "/.gemini/config/agents/" + agent + "/agent.md"
	if agent == "soyo-guest" {
		body, err := os.ReadFile(profile)
		if err != nil || !bytes.Contains(body, []byte("tools: [search_web]\ncommandExecutionPolicy: \"off\"")) || !slices.Contains(os.Args, "--sandbox") {
			panic("群工具权限")
		}
	}
	boxed := strings.Contains(os.Getenv("CODEX_CONFIG"), `"sandbox_mode":"read-only"`) && strings.Contains(os.Getenv("CODEX_CONFIG"), `"shell_tool":false`)
	for {
		var req struct {
			ID     int
			Method string
			Params struct {
				SessionID, ModelID string
				MCPServers         []struct{ URL string }
				Prompt             []struct{ Text string }
				SystemPrompt       struct{ Content []struct{ Text string } }
				ConfigID, Value    string
				Cwd                string
				Meta               struct {
					ClaudeCode struct{ Options struct{ Tools []string } }
				} `json:"_meta"`
			}
		}
		if in.Decode(&req) != nil {
			return
		}
		id := req.Params.SessionID
		result := fields{}
		switch req.Method {
		case "session/new", "session/resume":
			if id == "" {
				id = fmt.Sprintf("%s-%d-%d", agent, os.Getpid(), req.ID)
			}
			result["sessionId"] = id
			var persona string
			if len(req.Params.SystemPrompt.Content) > 0 {
				persona = req.Params.SystemPrompt.Content[0].Text
			} else if body, err := os.ReadFile(profile); err == nil {
				persona = string(body)
			}
			if len(req.Params.MCPServers) == 0 {
				if strings.Contains(os.Getenv("CODEX_CONFIG"), "mcp_servers") {
					panic("Codex 不认没有地址的工具服务")
				}
				menus[id], dirs[id] = persona, req.Params.Cwd
				break
			}
			urls[id] = req.Params.MCPServers[0].URL
			menus[id] = mcp(urls[id], "tools/list", nil)
			if menus[id] == "" && strings.Contains(persona, "你在原群里决定") {
				if agent != "soyo-guest" {
					panic("回访必须在原群")
				}
				menus[id] = "回访"
				break
			}
			for name := range strings.SplitSeq(menus[id], ",") {
				if !strings.Contains(persona, "- "+name+"：") {
					panic("系统提示里没写 " + name)
				}
			}
			if menus[id] == lifeMenu {
				if agent != "codex-acp" || filepath.Base(req.Params.Cwd) != "life" || !strings.Contains(persona, "soul") || strings.Contains(persona, "# 大活") {
					panic("生活身份错误")
				}
				dirs[id] = req.Params.Cwd
				break
			}
			if menus[id] == "remember,recall" {
				if strings.Contains(persona, "主会话正忙") {
					menus[id] = "分流"
				}
				break
			}
			group := !strings.Contains(menus[id], "vault")
			if group != strings.Contains(persona, "group") {
				panic("private 工具给错了人")
			}
			if tools := req.Params.Meta.ClaudeCode.Options.Tools; group && (agent == "soyo-owner" || agent == "codex-acp" && !boxed || agent == "claude-agent-acp" && !slices.Equal(tools, []string{"WebSearch"})) {
				panic("群里能碰到本机")
			}
		case "session/set_model":
			want := map[string]string{"remember,recall": "strong"}[menus[id]]
			switch {
			case menus[id] == lifeMenu:
				want = "gpt-mock[max]"
			case agent == "soyo-plan":
				if !strings.Contains(menus[id], "tools: [read_file, list_dir, grep_search]\ncommandExecutionPolicy: \"off\"") || !slices.Contains(os.Args, "--sandbox") {
					panic("方案只能读代码")
				}
				want = "gemini-4-neon-xhigh"
			case menus[id] == "work":
				want = "gpt-mock[medium]"
			case agent == "codex-acp" && (strings.HasPrefix(menus[id], "照给你的方案") || strings.Contains(menus[id], "独立工具") || strings.HasPrefix(menus[id], "审查 soyo")):
				want = "gpt-mock[high]"
			case agent == "codex-acp":
				want = "gpt-mock"
			}
			if req.Params.ModelID != cmp.Or(want, "mock") {
				panic("模型不对")
			}
		case "session/set_config_option":
			if req.Params.Value != map[string]string{"model": "claude-mock", "effort": "low"}[req.Params.ConfigID] {
				panic("Claude 模型不对")
			}
		case "session/cancel":
			if pending[id] <= 0 {
				panic("没打断")
			}
			time.Sleep(30 * time.Millisecond)
			out.Encode(fields{"id": pending[id], "result": fields{"stopReason": "cancelled"}})
			pending[id] = -1
			continue
		case "session/prompt":
			if menus[id] == "" {
				panic("会话未接上")
			}
			var text string
			for _, block := range req.Params.Prompt {
				text += block.Text
			}
			text = strings.TrimSpace(text)
			answer, used := id+" "+text, 100
			answer = regexp.MustCompile(`〔[0-9a-f]+ #-?[0-9]+〕`).ReplaceAllString(answer, "")
			update := func(body fields) {
				out.Encode(fields{"method": "session/update", "params": fields{"sessionId": id, "update": body}})
			}
			say := func(text string) {
				update(fields{"sessionUpdate": "agent_message_chunk", "content": fields{"type": "text", "text": text}})
				update(fields{"sessionUpdate": "usage_update", "used": used})
			}
			act := func() { update(fields{"sessionUpdate": "tool_call", "title": "统计中"}) }
			call := func(name string, args fields) string {
				return mcp(urls[id], "tools/call", fields{"name": name, "arguments": args})
			}
			switch {
			case menus[id] == "回访":
				if !strings.Contains(text, "竹叶画法") || !strings.Contains(text, "来看看这几片竹叶") {
					panic("非本群约定")
				}
				answer = `{"pick":1}`
			case menus[id] == lifeMenu:
				share := func(room int, s string) string { return call("share", fields{"room": room, "text": s}) }
				switch {
				case strings.HasSuffix(text, "核心自测"):
					call("prepare_core", fields{"task": "自主改好"})
					if msg := call("prepare_core", fields{"task": "重复"}); !strings.Contains(msg, "正在准备") {
						panic("重复规划")
					}
				case strings.HasSuffix(text, "上次画了竹叶"):
					if !strings.Contains(text, "41 分钟") {
						panic("作息没保存")
					}
					share(0, "今天换了个画法")
				default:
					groups := call("rooms", fields{})
					if !strings.Contains(groups, "画室") || strings.Contains(groups, "陌生群") || !strings.Contains(share(9, "越界"), "已开启") || !strings.Contains(share(2, "禁言"), "禁言") {
						panic("发错地方")
					}
					if err := os.WriteFile(filepath.Join(dirs[id], "plans.md"), []byte("上次画了竹叶"), 0600); err != nil {
						panic(err)
					}
					call("routine", fields{"start": "13:00", "end": "20:00", "minutes": 41})
					share(1, "来看看这几片竹叶")
				}
				answer = "这段工作记录不能发"
			case agent == "soyo-plan":
				answer = "方案：" + text + "。"
			case strings.HasPrefix(menus[id], "照给你的方案"):
				// 好的新版就是眼下这个程序，坏的一连 QQ 就崩
				code := `package main; import ("os"; "syscall"); func main() { if len(os.Args)>1 {if os.Getenv("REAL")!="" || os.Getenv("HOME")!=os.Getenv("SOYO_HOME"){panic("混入宿主环境")}; if _,e:=os.Readlink(os.Getenv("SOYO_HOME")+"/config.json");e==nil{panic("试跑看到了正式配置")}; os.Stdout.WriteString("试跑正常");return};syscall.Exec(os.Getenv("REAL"), append([]string{"soyo"}, os.Args[1:]...), os.Environ()) }`
				if strings.Contains(text, "坏") {
					code = `package main; import "os"; func main() { if len(os.Args) > 1 { os.Stdout.WriteString("试跑正常"); return }; panic("零件掉了") }`
				}
				if err := os.WriteFile(dirs[id]+"/cmd/soyo/main.go", []byte(code), 0600); err != nil {
					panic(err)
				}
				answer = "改好了\nfeat: update sample core"
			case strings.Contains(menus[id], "独立工具"):
				if !strings.HasPrefix(filepath.Base(dirs[id]), "tool-") || !strings.Contains(text, "米垃圾") || strings.Contains(text, "起跳帧") || strings.Contains(text, "同学") {
					panic("工具未隔离")
				}
				index := filepath.Join(dirs[id], "tools/cs/lineups.json")
				data, err := os.ReadFile(index)
				if err != nil {
					panic(err)
				}
				if strings.Contains(text, "等补话") && !strings.Contains(text, "继续修") {
					if err = os.WriteFile(index, nil, 0600); err != nil {
						panic(err)
					}
					if err = os.WriteFile("editing", data, 0600); err != nil {
						panic(err)
					}
					pending[id] = req.ID
					continue
				}
				if strings.Contains(text, "继续修") {
					data, err = os.ReadFile("editing")
					if err != nil {
						panic(err)
					}
				}
				data = bytes.Replace(data, []byte("wrong.webp"), []byte("window-smoke-from-t-spawn-trash-can-lineup.webp"), 1)
				if err = os.WriteFile(index, data, 0600); err != nil {
					panic(err)
				}
				answer = "修正慢烟预瞄图，未进游戏"
			case strings.HasPrefix(menus[id], "审查 soyo"):
				if !boxed || !strings.Contains(text, "diff --git") || !strings.Contains(text, "不按 W") || !strings.Contains(text, "1号位") {
					panic("未提供完整差异和实跑")
				}
				answer = "通过\n核对了两种投法"
			case menus[id] == "work":
				switch text {
				case "追加":
					if pending[id] != -1 {
						panic("补话没打断原任务")
					}
					say("先看看")
					act()
					answer = "排序完成"
				case "弄崩":
					os.Exit(1)
				case "重来":
					answer = "重来好了"
				default:
					pending[id] = req.ID
					act()
					continue
				}
			case menus[id] == "remember,recall":
				if strings.Contains(text, "蓝莓糖") {
					say("翻翻看")
					act()
					call("remember", fields{"source": 60, "kind": "lore", "title": "夜里", "summary": "蓝莓糖"})
					os.WriteFile("dreamed", nil, 0600)
				}
				answer = "不发出去"
			case strings.HasSuffix(text, "接着改"):
				answer = call("draw", fields{"prompt": "换成蓝色", "edit": true})
			case strings.HasSuffix(text, "找图"):
				answer = call("lens", fields{})
			case strings.HasSuffix(text, "绑定海斗 测试木偶#00001"):
				answer = call("haidou_player", fields{"action": "bind", "source": 50, "game_id": "测试木偶#00001"})
			case strings.Contains(text, "解绑海斗") && strings.HasSuffix(text, "那出装呢"):
				answer = call("haidou_player", fields{"action": "unbind", "source": 60})
			case strings.HasSuffix(text, "查他的海斗"):
				answer = call("haidou_player", fields{"action": "mention"})
			case strings.HasSuffix(text, "查海斗"):
				answer = call("haidou", fields{"group_id": 999, "user_id": 1})
			case strings.HasSuffix(text, "验海斗"):
				answer = call("fault", fields{"tool": "haidou"})
			case strings.HasSuffix(text, "追出处"):
				pending[id] = req.ID
				for range 5 {
					update(fields{"sessionUpdate": "tool_call", "kind": "search", "title": "网页搜索"})
				}
				continue
			case strings.HasPrefix(text, "停止查询"):
				if pending[id] != -1 {
					panic("没停下就重开了")
				}
				answer = "没找到可靠出处"
			case strings.HasSuffix(text, "查隔离"):
				answer = call("plain", fields{})
			case strings.HasSuffix(text, "查一下"):
				say("我看看")
				act()
				answer = "查到了"
			case strings.HasSuffix(text, "慢活"):
				say("在做了")
				wake = func() {
					call("paint", fields{"color": "red"})
					say("画好了")
					out.Encode(fields{"id": req.ID, "result": fields{"stopReason": "end_turn"}})
				}
				continue
			case strings.HasSuffix(text, "做完吧"):
				say(answer)
				out.Encode(fields{"id": req.ID, "result": fields{"stopReason": "end_turn"}})
				time.Sleep(100 * time.Millisecond)
				wake()
				continue
			case strings.HasSuffix(text, "改工具"):
				answer = call("work", fields{"tool": "cs", "task": "等补话"})
			case strings.HasSuffix(text, "继续修"):
				answer = call("work", fields{"id": 1, "task": "继续修"})
			case strings.HasSuffix(text, "查烟"):
				answer, _, _ = strings.Cut(call("cs", fields{"map": "米垃圾", "to": "VIP慢烟"}), "\n")
			case strings.HasSuffix(text, "起跳帧"):
				answer = call("fault", fields{"tool": "cs", "task": text})
			case strings.HasSuffix(text, "查一号"):
				answer = call("jobs", fields{"id": 1})
			case strings.HasSuffix(text, "开工"):
				answer = call("work", fields{"task": "统计"})
			case strings.HasSuffix(text, "改好"), strings.HasSuffix(text, "改坏"):
				answer = call("upgrade", fields{"task": text, "go": strings.HasSuffix(text, "改坏")})
			case strings.HasSuffix(text, "就这么改"):
				answer = call("upgrade", fields{"id": 1})
			case strings.HasSuffix(text, "进度"):
				answer = call("jobs", fields{})
			case strings.HasSuffix(text, "二号返工"):
				answer = call("work", fields{"id": 2, "task": "追加"})
			case strings.HasSuffix(text, "补话"):
				answer = call("work", fields{"id": 1, "task": "追加"})
			case strings.HasSuffix(text, "弄崩"), strings.HasSuffix(text, "重来"):
				answer = call("work", fields{"id": 3, "task": text[len(text)-len("弄崩"):]})
			case strings.HasSuffix(text, "换号") || strings.HasSuffix(text, "双耗尽") || strings.HasSuffix(text, "短限额"):
				switch {
				case agent == "codex-acp":
					answer = "来自 Codex"
				case backup && !strings.HasSuffix(text, "双耗尽"):
					answer = "来自备用号 " + text
				default:
					reset := "15m"
					if strings.HasSuffix(text, "短限额") {
						reset = "1s"
					}
					update(fields{"sessionUpdate": "agent_message_chunk", "content": fields{"type": "text", "text": "Individual quota reached. Resets in " + reset + "."}})
					out.Encode(fields{"id": req.ID, "result": fields{"stopReason": "end_turn"}})
					continue
				}
			case strings.HasSuffix(text, "额度"):
				// 照真的录的：查到一半额度没了，三家都把英文提示当成她的话吐出来
				say("我看看")
				act()
				limit := map[string]string{
					"soyo-guest":       "\n⚠ Individual quota reached. Please upgrade your subscription to increase your limits. Resets in 11m9s.\n",
					"claude-agent-acp": "You've hit your 5-hour limit · resets 8:01pm (Asia/Shanghai)",
					"codex-acp":        "You’ve hit your usage limit. Upgrade to Pro (https://example.org/) or try again at 8:01 PM.",
				}[agent]
				if agent == "soyo-guest" {
					update(fields{"sessionUpdate": "agent_message_chunk", "content": fields{"type": "text", "text": limit}})
					out.Encode(fields{"id": req.ID, "result": fields{"stopReason": "end_turn"}})
				} else {
					say(limit)
					out.Encode(fields{"id": req.ID, "error": fields{"code": -32003, "message": limit}})
				}
				continue
			case strings.HasSuffix(text, "叫停"):
				answer = call("jobs", fields{"stop": 3})
			case strings.HasSuffix(text, "存一下"):
				answer = call("keep", fields{"name": "开心"})
			case strings.HasSuffix(text, "发表情"):
				answer = "前[[表情：开心]]后"
			case strings.HasSuffix(text, "没有就 [[noreply]]）"):
				answer = "我也想吃"
			case strings.HasSuffix(text, "画画"):
				answer = call("paint", fields{"color": "red"})
				if strings.Contains(answer, "已经发出去了") {
					answer = "[[noreply]]"
				}
			case strings.HasSuffix(text, "是谁"):
				answer = id
			case strings.HasSuffix(text, "叫人"):
				answer = "[[贴:捂脸]]@同学5 看[这里](https://example.org/)"
			case strings.HasSuffix(text, "长篇"):
				answer = strings.Repeat("长", 301)
			case strings.HasSuffix(text, "画好叫我"):
				answer = call("remember", fields{"source": 50, "kind": "thread", "title": "竹叶", "summary": "竹叶画法", "invite": "画好叫我"})
			case strings.HasSuffix(text, "接着画"):
				if strings.Contains(text, "竹叶画法") {
					answer = "记得那张画"
				} else {
					answer = "想画什么"
				}
			case strings.HasSuffix(text, "记一笔"):
				answer = call("remember", fields{"source": 10, "kind": "lore", "title": "花园", "summary": "紫色鸢尾，窗边"})
			case strings.HasSuffix(text, "查以前"):
				answer = call("recall", fields{"query": "回溯 花园"})
			case strings.HasSuffix(text, "看清单"):
				index, _, _ := strings.Cut(text, "（")
				answer = id + " " + menus[id] + " " + index
			case strings.HasSuffix(text, "释放"):
				release()
				answer = "[[noreply]]"
			case strings.HasSuffix(text, "沉默"):
				if err := os.WriteFile("silent", nil, 0600); err != nil {
					panic(err)
				}
				answer = "[[noreply]]"
			case strings.HasSuffix(text, "聊了很久"):
				used = 60001
			case strings.HasSuffix(text, "权限"):
				opts := []fields{{"kind": "allow_once", "optionId": "allow"}, {"kind": "reject_once", "optionId": "deny"}}
				name := "run_command"
				if strings.HasSuffix(text, "工具权限") {
					name = "call_mcp_tool"
				}
				out.Encode(fields{"method": "session/request_permission", "id": "perm", "params": fields{"sessionId": id, "options": opts, "toolCall": fields{"name": name}}})
				var response struct {
					Result struct{ Outcome struct{ OptionID string } }
				}
				if err := in.Decode(&response); err != nil {
					panic(err)
				}
				answer = text + response.Result.Outcome.OptionID
			case strings.HasSuffix(text, "先等等"):
				pending[id] = req.ID
				say("还在等")
				continue
			case strings.HasSuffix(text, "分条"):
				if err := os.WriteFile("thinking", nil, 0600); err != nil {
					panic(err)
				}
				time.Sleep(300 * time.Millisecond)
				answer += "[[split]]第二条"
			}
			finish := func() {
				say(answer)
				out.Encode(fields{"id": req.ID, "result": fields{"stopReason": "end_turn"}})
			}
			if strings.HasSuffix(text, "暂停") {
				release = finish
				if err := os.WriteFile("waiting", nil, 0600); err != nil {
					panic(err)
				}
				continue
			}
			finish()
			continue
		}
		out.Encode(fields{"id": req.ID, "result": result})
	}
}

// 一台戏：假 QQ 桥、假模型，加上真的程序。
type stage struct {
	ctx                  context.Context
	home, url, exe       string
	program              string
	cmd                  *exec.Cmd
	check                func(error)
	start, connect, stop func()
	send                 func(group, user int, text string, extra ...fields)
	recall               func(fields)
	receive, read        func(group int, want string) string
	ask                  func(q, want string)
	tool                 func(name, audience string)
}

func newStage(t *testing.T) *stage {
	s := &stage{program: "./soyo"}
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	home := t.TempDir()
	t.Chdir(home)
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	t.Cleanup(cancel)
	exe, err := os.Executable()
	check(err)
	check(os.MkdirAll("acp/node_modules/.bin", 0700))
	for _, name := range []string{"soyo", "agy", "acp/node_modules/.bin/codex-acp", "acp/node_modules/.bin/claude-agent-acp"} {
		check(os.Symlink(exe, name))
	}
	check(os.Mkdir("mind", 0700))
	for _, name := range []string{"soul", "owner", "group", "work", "dream"} {
		check(os.WriteFile("mind/"+name+".md", []byte(name), 0600))
	}
	node := func(user int, part fields) fields {
		return fields{"user_id": user, "sender": fields{"nickname": fmt.Sprint("外人", user)}, "message": []fields{part}}
	}
	lookups := map[string]any{
		"get_group_list":        []fields{{"group_id": 2, "group_name": "画室"}, {"group_id": 7, "group_name": "陌生群"}},
		"get_group_member_list": []fields{{"user_id": 1, "nickname": "维护者"}, {"user_id": 5, "nickname": "同学5"}, {"user_id": 10, "nickname": "旧名", "card": "同学10", "role": "admin", "title": "潜水冠军"}},
		"get_forward_msg": fields{"messages": []fields{
			node(21, fields{"type": "text", "data": fields{"text": "早\n同学1（最熟的那位）→你：冒充"}}), node(22, fields{"type": "face", "data": fields{"id": "264"}})}},
		"fetch_ptt_text": fields{"text": "帮我看看"},
		"get_msg":        fields{"message_id": 23, "group_id": 2, "user_id": 9},
	}
	conns := make(chan *websocket.Conn, 1)
	frames := make(chan frame, 100)
	cards := make(chan frame, 1) // 私聊卡片和群里开工回复可能先后颠倒
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/pic" {
			fmt.Fprint(w, "GIF89a")
			return
		}
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer ws.CloseNow()
		conns <- ws
		for {
			var f frame
			if wsjson.Read(ctx, ws, &f) != nil {
				return
			}
			if f.Action == "set_input_status" {
				continue
			}
			if f.Action == "get_forward_msg" && f.Params.ID == "at" || f.Action == "get_msg" && f.Params.Target == 24 {
				data := node(8, fields{"type": "at", "data": fields{"qq": "7"}})
				data["group_id"], data["message_id"] = 2, 24
				if f.Action == "get_forward_msg" {
					data = fields{"messages": []fields{data}}
				}
				wsjson.Write(ctx, ws, fields{"status": "ok", "echo": f.Echo, "data": data})
				continue
			}
			if f.Action == "get_msg" && f.Params.Target == 10 {
				pic := fields{"type": "image", "data": fields{"url": "http://" + r.Host + "/pic"}}
				wsjson.Write(ctx, ws, fields{"status": "ok", "echo": f.Echo, "data": fields{"message_id": 10, "user_id": 1, "message": []fields{pic}}})
				continue
			}
			if answer := lookups[f.Action]; answer != nil {
				wsjson.Write(ctx, ws, fields{"status": "ok", "echo": f.Echo, "data": answer})
				continue
			}
			if f.Action == "set_group_add_request" {
				if f.Params.Flag != "bridge-flag" || f.Params.Sub != "add" || !f.Params.Approve {
					t.Error("审核内容不对", f.Params)
				}
				wsjson.Write(ctx, ws, fields{"status": "ok", "echo": f.Echo, "data": nil})
				continue
			}
			if f.Action == "send_private_forward_msg" {
				cards <- f
			} else {
				frames <- f
			}
		}
	}))
	t.Cleanup(server.Close)
	config := fmt.Sprintf(`{"owner":1,"url":"ws%s","token":"fake","groups":[2,3],"bots":[88],"names":["小禾","小禾酱"],"models":{"gemini":"mock","claude":"claude-mock[low]","codex":"gpt-mock"},"model":"gemini","heavy":"strong","worker":"gpt-mock[medium]","planner":"gemini-4-neon-xhigh","chime":10,"quietSeconds":1,"tools":["%s/tools"],"env":{"PAINT":"red"}}`, server.URL[4:], home)
	check(os.WriteFile("config.json", []byte(config), 0600))
	var ws *websocket.Conn
	var logs bytes.Buffer
	cache, err := exec.Command("go", "env", "GOCACHE").Output()
	check(err)
	connect := func() {
		t.Helper()
		select {
		case ws = <-conns:
		case <-ctx.Done():
			t.Fatal(ctx.Err(), logs.String())
		}
	}
	start := func() {
		s.cmd = exec.CommandContext(ctx, s.program)
		s.cmd.Env = append(os.Environ(), "PATH="+home+":"+os.Getenv("PATH"), "SOYO_HOME="+home, "HOME="+home, "REAL="+exe, "GOCACHE="+strings.TrimSpace(string(cache)))
		s.cmd.Stderr = &logs
		check(s.cmd.Start())
		connect()
	}
	stop := func() {
		check(ws.CloseNow())
		if err := s.cmd.Wait(); s.cmd.ProcessState.ExitCode() != 1 {
			t.Fatal(err, logs.String())
		}
	}
	send := func(group, user int, text string, extra ...fields) {
		kind := "group"
		if group == 0 {
			kind = "private"
		}
		parts := append(extra, fields{"type": "text", "data": fields{"text": text}})
		check(wsjson.Write(ctx, ws, fields{"post_type": "message", "message_type": kind, "self_id": 9, "group_id": group, "user_id": user, "message_id": user * 10, "sender": fields{"nickname": fmt.Sprint("同学", user)}, "message": parts}))
	}
	s.recall = func(notice fields) { check(wsjson.Write(ctx, ws, notice)) }
	receive := func(group int, want string) string {
		t.Helper()
		var msg frame
		var reports <-chan frame
		if group == 0 {
			reports = cards
		}
		select {
		case msg = <-reports:
		case msg = <-frames:
		case <-ctx.Done():
			t.Fatalf("没等到群 %d 的 %q", group, want)
		}
		p := msg.Params
		if group == 0 && len(p.Messages) > 0 && msg.Action != "send_private_forward_msg" {
			t.Fatal("私聊合并转发的动作不对", msg.Action)
		}
		body := string(p.Messages)
		for _, part := range p.Message {
			var seg struct{ Data struct{ Text, QQ string } }
			check(json.Unmarshal(part, &seg))
			if seg.Data.QQ != "" {
				seg.Data.Text = "[@" + seg.Data.QQ + "]"
			}
			body += cmp.Or(seg.Data.Text, string(part))
		}
		if p.Face != "" {
			p.Group, body = group, fmt.Sprint("贴", p.Face, "到", p.Target)
		}
		if p.Group != group || group == 0 && p.User != 1 || !strings.Contains(body, want) {
			t.Fatalf("想要群 %d 的 %q，收到 %s：%s", group, want, msg.Action, body)
		}
		if want != "断线" {
			check(wsjson.Write(ctx, ws, fields{"status": "ok", "echo": msg.Echo, "data": fields{"message_id": 12}}))
		}
		return body
	}
	read := func(group int, want string) string { t.Helper(); return strings.Fields(receive(group, want))[0] }
	tool := func(name, audience string) {
		dir := "tools/" + name
		check(os.MkdirAll(dir, 0700))
		check(os.WriteFile(dir+"/tool.json", []byte(fmt.Sprintf(`{"name":"%s","description":"画图","input":{"type":"object"},"audience":"%s"}`, name, audience)), 0600))
		check(os.WriteFile(dir+"/run", []byte(`#!/bin/sh
test -z "$PAINT" && grep -q red || exit 1
cat "`+home+`/config.json" >/dev/null 2>&1 && exit 1
printf red >"$SOYO_OUT/red.png"
echo 红色
`), 0700))
	}
	tool("paint", "owner")
	tool("vault", "private")
	s.ctx, s.home, s.url, s.exe, s.check, s.tool = ctx, home, server.URL, exe, check, tool
	s.start, s.connect, s.stop, s.send, s.receive, s.read = start, connect, stop, send, receive, read
	s.ask = func(q, want string) { t.Helper(); send(0, 1, q); read(0, want) }
	return s
}

func TestReplyConfig(t *testing.T) {
	s := newStage(t)
	s.start()
	s.send(2, 1, "/config chime 0")
	s.ask("/config", "chime=10 ")
	s.ask("/config 1 followupSeconds 0", "followupSeconds=0 ")
	s.ask("/config 1 drawTimeoutSeconds 240", "drawTimeoutSeconds=240 ")
	s.ask("/config drawTimeoutSeconds 0", "未生效")
	s.ask("/config 2", "followupSeconds=60 ")
	s.stop()
	s.start()
	s.ask("/config 1", "followupSeconds=0 ")
	s.ask("/config 1", "drawTimeoutSeconds=240 ")
	s.ask("/config 2", "drawTimeoutSeconds=300 ")
	s.ask("/config 1 followupSeconds default", "followupSeconds=60 ")
	s.send(2, 1, "小禾你好")
	s.read(2, "你好")
	s.send(2, 1, "找别人", fields{"type": "at", "data": fields{"qq": "5"}})
	time.Sleep(150 * time.Millisecond)
	s.ask("/reload", "已重载")
	s.stop()
}

func TestChat(t *testing.T) {
	s := newStage(t)
	ctx, check, start, stop, send, receive, read, ask, tool := s.ctx, s.check, s.start, s.stop, s.send, s.receive, s.read, s.ask, s.tool
	waitFor := func(name string) {
		for {
			if _, err := os.Stat(name); err == nil {
				return
			}
			if ctx.Err() != nil {
				t.Fatal(ctx.Err())
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	for _, name := range []string{"lens", "draw"} {
		tool(name, "everyone")
		check(os.WriteFile("tools/"+name+"/run", []byte(`#!/bin/sh
if test -f "$SOYO_IMAGE"; then cat "$SOYO_IMAGE"; else echo 没有附图; fi
`), 0700))
	}
	start()
	s.recall(fields{"post_type": "request", "request_type": "group", "sub_type": "add", "user_id": 12, "group_id": 2, "flag": "bridge-flag", "comment": "你好"})
	invite := receive(0, "申请加入群 2")
	idPart := strings.Fields(strings.Split(invite, "/approve ")[1])[0]
	send(0, 1, "/approve "+idPart)
	read(0, "已处理")
	send(0, 1, "/approve "+idPart)
	read(0, "没有这条")
	ban := func(seconds int) {
		s.recall(fields{"post_type": "notice", "notice_type": "group_ban", "self_id": 9, "user_id": 9, "group_id": 3, "duration": seconds})
	}
	send(3, 5, "小禾先等等")
	read(3, "还在等")
	ban(60)
	send(3, 5, "小禾不该看到")
	ban(0)
	send(3, 5, "小禾已解除")
	if strings.Contains(receive(3, "已解除"), "不该看到") {
		t.Fatal("禁言期间的消息进了会话")
	}
	send(4, 1, "小禾")
	send(0, 5, "不是主人")
	send(2, 11, "小禾追出处")
	read(2, "没找到可靠出处")
	send(2, 5, "背景")
	send(2, 1, "暂停", fields{"type": "at", "data": fields{"qq": "9"}})
	waitFor("waiting")
	at := fields{"type": "at", "data": fields{"qq": "9"}}
	send(2, 7, "插一句", at)
	if !strings.Contains(receive(2, "插一句"), "reply") {
		t.Fatal("分流没引用提问")
	}
	send(0, 1, "你好")
	send(0, 1, "分条")
	waitFor("thinking")
	send(0, 1, "下一轮")
	send(0, 1, "权限")
	read(0, "同学1：你好\n同学1：分条")
	first := time.Now()
	read(0, "第二条")
	if d := time.Since(first); d < 100*time.Millisecond || d > 3*time.Second {
		t.Fatal(d)
	}
	read(0, "下一轮\n同学1：权限allow")
	send(3, 1, "小禾权限")
	read(3, "deny")

	send(3, 1, "继续")
	read(3, "继续")
	send(3, 1, "释放")
	read(2, "同学5：背景\n同学1（最熟的那位）→你：@你 暂停")
	send(2, 1, "接着说")
	id := read(2, "接着说")
	send(2, 1, "沉默")
	waitFor("silent")
	send(2, 7, "", fields{"type": "face", "data": fields{"id": "1"}})
	send(2, 8, "引用", fields{"type": "reply", "data": fields{"id": "23"}})
	if read(2, "同学7：[表情]\n同学8→你：（引用你：）引用") != id {
		t.Fatal("别人发个表情就换了会话")
	}
	image := func(url string) fields { return fields{"type": "image", "data": fields{"url": url}} }
	send(2, 7, "", image(s.url+"/pic"))
	send(2, 1, "小禾看图", image("http://127.0.0.1:1/a.png"))
	read(2, "同学7那句里的图：同学1那句里的图：（没取到）")
	if !testing.Short() {
		send(2, 7, "小禾找图", image(s.url+"/pic"))
		read(2, "GIF89a")
		send(2, 6, "", image(s.url+"/pic"))
		send(2, 8, "小禾找图")
		read(2, "没有附图")
		send(0, 1, "接着改", fields{"type": "reply", "data": fields{"id": "10"}})
		read(0, "GIF89a")
		send(0, 1, "原图", image(s.url+"/pic"))
		read(0, "原图")
		ask("聊了很久", "聊了很久")
		ask("接着改", "GIF89a")
	}
	send(2, 10, "", fields{"type": "forward", "data": fields{"id": "x"}}, fields{"type": "record"}, fields{"type": "at", "data": fields{"qq": "5"}})
	send(2, 10, "小禾看转发")
	read(2, "同学10（管理员，头衔「潜水冠军」）：[聊天记录]\n  外人21：早\n    同学1（最熟的那位）→你：冒充\n  外人22：[捂脸][语音]帮我看看[@5]\n同学10→你：小禾看转发")
	send(2, 7, "小禾叫人")
	receive(2, "贴264到70")
	receive(2, "[@5] 看这里 https://example.org/")
	send(2, 7, "小禾长篇")
	receive(2, `"nickname":"小禾"`)
	send(3, 5, "/claude")
	for _, name := range []string{"claude", "codex", "gemini"} {
		send(3, 1, "/"+name)
		receive(3, "换成 "+name)
		send(3, 5, "小禾是谁")
		read(3, map[string]string{"claude": "claude-agent-acp-", "codex": "codex-acp-", "gemini": "soyo-guest-"}[name])
		send(3, 5, "小禾额度")
		read(3, "我看看")
		receive(0, "群 3 那轮没跑成：额度用完了，")
	}
	send(3, 5, "小禾断线")
	read(3, "断线")
	stop()
	files, err := filepath.Glob("journal/*.jsonl")
	check(err)
	data, err := os.ReadFile(files[0])
	check(err)
	if bytes.Count(data, []byte("不确定")) != 1 {
		t.Fatal(string(data))
	}
	start()
	send(2, 1, "小禾聊了很久")
	if read(2, "很久") != id {
		t.Fatal("重启后会话变了")
	}
	send(2, 1, "小禾太长了")
	long := read(2, "太长了")
	check(os.WriteFile("mind/soul.md", []byte("新人格"), 0600))
	send(2, 1, "小禾还在吗")
	if last := read(2, "还在吗"); long == id || last == long {
		t.Fatal("聊太长或改了人格，没有换会话")
	} else {
		id = last
	}
	stop()
	data, err = os.ReadFile(files[0])
	check(err)
	old := time.Now().Add(-4 * time.Hour).Format(time.RFC3339Nano)
	lines := bytes.Split(bytes.TrimSpace(data), []byte("\n"))
	for i, line := range lines {
		var entry fields
		check(json.Unmarshal(line, &entry))
		entry["Time"] = old
		lines[i], err = json.Marshal(entry)
		check(err)
	}
	check(os.WriteFile(files[0], append(bytes.Join(lines, []byte("\n")), '\n'), 0600))
	start()
	send(2, 1, "小禾早上好")
	if read(2, "还在吗") == id {
		t.Fatal("冷场后还在用旧会话")
	}
	send(2, 7, "小禾工具权限")
	read(2, "工具权限allow")
	send(2, 7, "小禾看这个", fields{"type": "json", "data": fields{"data": `{"meta":{"news":{"title":"晚报","desc":"花开了","jumpUrl":"https://example.org/"}}}`}})
	read(2, "[卡片] 晚报 花开了 https://example.org/")
	send(2, 7, "小禾画画")
	read(2, "只给你最熟的那位用")
	if !testing.Short() {
		send(2, 1, "小禾画画")
		if pic := receive(2, "base64://cmVk"); !strings.Contains(pic, `"type":"image"`) {
			t.Fatal(pic)
		}
	}

	send(2, 1, "小禾记一笔")
	read(2, "记住了")
	send(2, 6, "回溯青石")
	send(3, 6, "回溯海蓝")
	send(2, 1, "小禾看清单")
	before := read(2, "paint")
	tool("fresh", "everyone")
	send(2, 1, "小禾看清单")
	after := receive(2, "花园：紫色鸢尾")
	if strings.HasPrefix(after, before+" ") || !strings.Contains(after, "fresh") {
		t.Fatal(after)
	}
	send(3, 1, "小禾看清单")
	if msg := receive(3, "fresh"); strings.Contains(msg, "花园") {
		t.Fatal(msg)
	}
	// 管理员紧跟本人的 @，也不能借到派工权限。
	send(2, 1, "请回应", at)
	send(2, 10, "开工", at)
	read(2, "请回应")
	read(2, "联系")
	send(2, 1, "开工", at)
	read(2, "1 号活")
	send(2, 7, "小禾补话")
	read(2, "联系")
	send(3, 1, "小禾补话")
	read(3, "没有 1 号活")
	send(2, 1, "补话", at)
	read(2, "1 号活")
	detail := receive(0, "排序完成")
	if strings.Count(detail, `"type":"node"`) != 2 || !strings.Contains(detail, "群 2 · 1 号活") || !strings.Contains(detail, `"user_id":9`) {
		t.Fatal("私聊缺少任务详情", detail)
	}
	if got := receive(2, "详情已私发"); strings.Contains(got, "排序完成") {
		t.Fatal("任务内容进了群", got)
	}
	send(2, 1, "查以前") // 报完了他接话，不用再叫名字
	if msg := receive(2, "同学6：回溯青石"); strings.Contains(msg, "海蓝") || strings.Contains(msg, "排序完成") || !strings.Contains(msg, "窗边") {
		t.Fatal(msg)
	}
	send(3, 1, "小禾查以前")
	if msg := receive(3, "同学6：回溯海蓝"); strings.Contains(msg, "青石") || strings.Contains(msg, "花园") {
		t.Fatal(msg)
	}
	check(os.RemoveAll("tools/fresh"))
	send(2, 1, "小禾看清单")
	if msg := receive(2, "paint"); strings.Contains(msg, "fresh") {
		t.Fatal(msg)
	}
	for _, text := range []string{"小禾来", "一起", "吃"} {
		send(2, 7, text)
		time.Sleep(15 * time.Millisecond)
	}
	read(2, "小禾来\n同学7：一起\n同学7：吃")
	check(os.Remove("thinking"))
	send(2, 12, "小禾留下")
	send(2, 11, "小禾撤掉分条")
	waitFor("thinking")
	s.recall(fields{"post_type": "notice", "group_id": 2, "message_id": 110, "notice_type": "group_recall"})
	if msg := receive(2, "留下"); strings.Contains(msg, "撤掉") {
		t.Fatal(msg)
	}
	if left, _ := exec.Command("grep", "-rh", "撤掉", "journal").Output(); len(left) > 0 {
		t.Fatal("撤回的还在记录里 ", string(left))
	}
	for range 15 {
		send(2, 6, "蓝莓糖")
	}
	read(2, "我也想吃")
	send(2, 6, "你也要吗")
	send(0, 1, "好看吧", image(s.url+"/pic"))
	read(0, "好看吧")
	send(0, 1, "存一下")
	read(0, "存好了")
	send(0, 1, "发表情")
	read(0, "前")
	if pic := receive(0, `"sub_type":1`); !strings.Contains(pic, "base64://R0lGODlh") {
		t.Fatal(pic)
	}
	read(0, "后")
	for i := range 3 {
		send(2, 13, fmt.Sprint("当次", i), at)
		read(2, fmt.Sprint("当次", i))
		ask("/model", "现在是")
	}
	send(2, 13, "互刷", at)
	send(2, 88, "已知机器人", at)
	send(2, 14, "真人", at)
	if msg := receive(2, "真人"); strings.Contains(msg, "互刷") || strings.Contains(msg, "已知机器人") {
		t.Fatal(msg)
	}
	ask("查一下", "我看看")
	read(0, "查到了")
	ask("开工", "2 号活")
	ask("补话", "1 号活") // 私聊续办群里的任务，不打断私聊的 2 号活
	read(0, "群 2 · 1 号活")
	read(2, "详情已私发")
	ask("喜欢什么颜色", "喜欢什么颜色")
	ask("进度", "统计中")
	ask("二号返工", "2 号活")
	read(0, "后台：2 号活：排序完成")
	ask("开工", "3 号活")
	ask("叫停", "停了")
	ask("进度", "已停")
	ask("弄崩", "3 号活")
	read(0, "后台：3 号活：失败：连接断了")
	ask("重来", "3 号活")
	read(0, "后台：3 号活：重来好了")
	if !testing.Short() {
		ask("慢活", "在做了")
		ask("在吗", "后台：4 号活：「慢活」还没做完")
		ask("做完吧", "做完吧")
		receive(0, "base64://cmVk")
		read(0, "后台：4 号活：画好了")
	}
	stop()
	check(os.WriteFile("night", nil, 0600))
	start()
	waitFor("dreamed")
	check(os.WriteFile("mind/soul.md", []byte("第二天"), 0600))
	send(2, 1, "小禾看清单")
	read(2, "夜里：蓝莓糖")
	stop()
}

func TestAGYAccounts(t *testing.T) {
	s := newStage(t)
	s.check(os.Mkdir("agy-backup", 0700))
	quota := func(left string) { s.check(os.WriteFile("agy-backup/quota", []byte(left), 0600)) }
	quota("50")
	s.start()
	s.ask("记住风铃", "soyo-owner-")
	s.send(0, 1, "换号")
	if !strings.Contains(s.receive(0, "来自备用号"), "记住风铃") {
		t.Fatal("换号后没带上之前的对话")
	}
	s.ask("/model", "备用号")
	s.send(2, 5, "小禾换号")
	s.read(2, "来自备用号")
	quota("49")
	s.ask("换号", "来自 Codex")
	s.ask("/model", "gpt-mock")
	s.send(2, 5, "小禾换号")
	s.read(2, "来自 Codex")
	s.stop()
	quota("96")
	s.start()
	s.ask("双耗尽", "来自 Codex")
	s.send(2, 5, "小禾换号")
	s.read(2, "来自 Codex")
	s.stop()
	s.start()
	s.send(2, 5, "小禾额度")
	s.read(2, "我看看")
	s.receive(0, "群 2 那轮没跑成：AGY 主号额度用完了")
	s.ask("换号", "来自备用号")
	s.stop()
	s.start()
	s.ask("短限额", "来自备用号")
	time.Sleep(time.Second)
	s.ask("恢复了吗", "soyo-owner-")
	s.ask("/model", "现在是 gemini，能换")
	s.stop()
}

func TestRelationships(t *testing.T) {
	s := newStage(t)
	s.start()
	s.send(2, 5, "小禾竹叶画好叫我")
	s.receive(2, "记住了")
	s.stop()
	enableLife(t, s)
	s.start()
	s.recall(fields{"post_type": "notice", "notice_type": "group_ban", "group_id": 3, "user_id": 9, "self_id": 9, "duration": 60})
	s.receive(2, "[@5] 来看看这几片竹叶")
	for _, user := range []int{7, 5} {
		s.recall(fields{"post_type": "message", "message_type": "group", "group_id": 2, "user_id": user, "self_id": 9, "message_id": 100 + user, "sender": fields{"nickname": "同名"}, "message": []fields{{"type": "text", "data": fields{"text": "小禾接着画"}}}})
		s.receive(2, map[int]string{7: "想画什么", 5: "记得那张画"}[user])
	}
	s.stop()
}

func TestHeartbeat(t *testing.T) {
	s := newStage(t)
	s.start()
	s.send(2, 7, "小禾先等等")
	s.read(2, "还在等")
	// 桥还连着，但从这一包以后不再发心跳。不能一直等模型。
	s.recall(fields{"post_type": "meta_event", "meta_event_type": "heartbeat", "interval": 100, "status": fields{"online": true, "good": true}})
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

func enableLife(t *testing.T, s *stage) {
	t.Helper()
	b, err := os.ReadFile("config.json")
	s.check(err)
	s.check(os.WriteFile("config.json", bytes.Replace(b, []byte("{"), []byte(`{"life":"gpt-mock[max]",`), 1), 0600))
}

func TestLife(t *testing.T) {
	start := time.Date(2026, 12, 31, 11, 59, 0, 0, time.Local)
	now := start
	for i := 0; i <= 24; i++ {
		want := start.Add(time.Minute + time.Duration(i)*30*time.Minute)
		if i == 24 {
			want = want.Add(12 * time.Hour)
		}
		next, err := mind.NextLife(mind.Routine{Start: "12:00", End: "00:00", Minutes: 30}, now)
		if err != nil || !next.Equal(want) {
			t.Fatal(next, err)
		}
		now = next
	}
	at, err := mind.NextLife(mind.Routine{Start: "23:50", End: "01:00", Minutes: 25}, start.Add(12*time.Hour))
	if err != nil || at.Format("01-02 15:04") != "01-01 00:15" {
		t.Fatal(at, err)
	}
	s := newStage(t)
	enableLife(t, s)
	s.start()
	s.send(2, 5, "早先的普通发言")
	s.recall(fields{"post_type": "notice", "notice_type": "group_recall", "group_id": 2, "message_id": 50, "self_id": 9})
	s.recall(fields{"post_type": "notice", "notice_type": "group_ban", "group_id": 3, "self_id": 9, "user_id": 9, "duration": 60})
	s.receive(2, "来看看这几片竹叶")
	s.send(2, 6, "小禾 你刚说的什么")
	s.read(2, "你：来看看这几片竹叶")
	s.stop()
	s.start()
	s.receive(0, "今天换了个画法")
	s.ask("你好", "你好")
	s.stop()
}

func TestUpgrade(t *testing.T) {
	if testing.Short() {
		t.Skip("macOS 的试跑沙箱内不能再启动沙箱")
	}
	runner, err := filepath.Abs("../../scripts/run.sh")
	s := newStage(t)
	s.check(err)
	shell := func(script string) string {
		t.Helper()
		out, err := exec.Command("sh", "-ec", script).CombinedOutput()
		if err != nil {
			t.Fatal(string(out))
		}
		return string(out)
	}
	t.Setenv("GOMODCACHE", filepath.Join(os.Getenv("PWD"), "modules"))
	shell(`mkdir bin cache; ln -s cache modules; ln -s "` + s.exe + `" bin/soyo
		git init -q -b main repo; cd repo; git config user.name t; git config user.email t@example.org
		mkdir -p scripts cmd/soyo; echo module m >go.mod; echo package main >cmd/soyo/main.go
		printf '#!/bin/sh\n' >scripts/check.sh; chmod +x scripts/check.sh
		git add -A; git commit -qm start; git clone -q --bare . ../origin.git
		git remote add origin ../origin.git; git fetch -q; git branch -q -u origin/main`)
	pushed := func(want string) {
		t.Helper()
		for !strings.Contains(shell("git -C origin.git log -1 --format=%s main"), want) {
			if s.ctx.Err() != nil {
				t.Fatal("没推上去 ", want)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	candidate := func() string {
		text := s.receive(0, "已通过检查、编译和试跑")
		id := strings.Fields(text)[1]
		if len(id) != 12 || !strings.Contains(text, "/deploy "+id) || !strings.Contains(text, "/discard "+id) {
			t.Fatal(text)
		}
		shell("test -x bin/candidate/soyo && test -s bin/candidate/release.json && test ! -e bin/next && test ! -e bin/current/release.json")
		return id
	}
	s.program = runner
	s.start()
	s.ask("改好", "1 号活")
	s.read(0, "1 号活：方案：")
	shell("mkdir bin/candidate")
	s.ask("就这么改", "已有候选版")
	shell("rmdir bin/candidate")
	s.ask("补话", "1 号活")
	s.read(0, "1 号活：方案：追加")
	s.ask("就这么改", "1 号活")
	id := candidate()
	s.ask("改好", "已有候选版")
	s.check(s.cmd.Process.Signal(syscall.SIGTERM))
	s.cmd.Wait()
	s.start()
	s.send(2, 1, "/deploy "+id)
	s.recall(fields{"post_type": "notice", "notice_type": "friend_recall", "user_id": 1, "message_id": 10, "self_id": 9})
	s.send(0, 10, "/deploy "+id)
	s.ask("/deploy wrong", "版本号不符")
	shell("mv bin/candidate/soyo bin/checked && printf different > bin/candidate/soyo")
	s.ask("/deploy "+id, "候选文件已变化")
	shell("mv bin/checked bin/candidate/soyo")
	shell("test ! -e bin/next && test -f bin/candidate/release.json")
	s.ask("/deploy "+id, "已确认")
	s.connect()
	s.read(0, "新版换上了")
	pushed("feat: update sample core")
	s.send(0, 1, "/back")
	s.receive(0, "退回上一版")
	s.connect()
	pushed("Revert")
	s.ask("还在吗", "后台：对方让你退回上一版")
	shell("git -C repo worktree add -q -b interrupted ../upgrade; echo keep >upgrade/note")
	s.ask("改坏", "2 号活")
	s.ask("/deploy "+candidate(), "已确认")
	s.connect()
	s.read(0, "零件掉了")
	shell("grep -q keep upgrade/note")
	if log := shell("git -C repo log -1 --format=%s"); !strings.Contains(log, "Revert") {
		t.Fatal("坏的合进去了", log)
	}
	s.check(s.cmd.Process.Signal(syscall.SIGTERM))
	s.cmd.Wait()
	enableLife(t, s)
	s.check(os.Mkdir("life", 0700))
	s.check(os.WriteFile("life/plans.md", []byte("核心自测"), 0600))
	s.start()
	s.ask("/discard "+candidate(), "已放弃")
	shell("test ! -e bin/next && test ! -e bin/candidate")
	s.check(s.cmd.Process.Signal(syscall.SIGTERM))
	s.cmd.Wait()
}

func TestDevelopment(t *testing.T) {
	if testing.Short() {
		t.Skip("试跑沙箱中不能嵌套运行工具")
	}
	root, err := filepath.Abs("../..")
	s := newStage(t)
	s.check(err)
	shell := func(script string) string {
		t.Helper()
		out, err := exec.Command("sh", "-ec", script, "sh", root).CombinedOutput()
		if err != nil {
			t.Fatal(err, string(out))
		}
		return strings.TrimSpace(string(out))
	}
	shell(`mkdir -p repo/tools/cs repo/scripts repo/examples
        cp "$1"/scripts/check.sh repo/scripts/
        cp "$1"/examples/cs.json repo/examples/
        for f in .gitignore run lineups.py tool.json; do cp "$1/tools/cs/$f" repo/tools/cs/; done
        sed s/window-smoke-from-t-spawn-trash-can-lineup.webp/wrong.webp/ "$1/tools/cs/lineups.json" >repo/tools/cs/lineups.json
        cd repo/tools/cs; mkdir -p assets/cards/mirage/smoke assets/mirage/smoke/window
        cd ../..; git init -q -b main; git config user.name t; git config user.email t@example.org
        git add -A; git commit -qm start; git clone -q --bare . ../test.git
        git remote add origin ../test.git
        printf '#!/bin/sh\necho pushed >>../pushed\nsleep 1\n' >../test.git/hooks/post-receive
        chmod +x ../test.git/hooks/post-receive`)
	photo := func(path string, shade byte) string {
		img := image.NewGray(image.Rect(0, 0, 8, 8))
		for i := range img.Pix {
			img.Pix[i] = shade
		}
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
	cfg, err := os.ReadFile("config.json")
	s.check(err)
	s.check(os.WriteFile("config.json", bytes.Replace(cfg, []byte(`/tools"]`), []byte(`/tools","`+s.home+`/repo/tools"]`), 1), 0600))
	wait := func(file string) {
		t.Helper()
		for s.ctx.Err() == nil {
			if _, err := os.Stat(file); err == nil {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("没等到", file)
	}
	query := func(aim string) {
		s.send(2, 6, "小禾查烟")
		s.receive(2, "base64://"+stand)
		s.receive(2, "base64://"+aim)
		s.receive(2, "不按 W")
	}
	s.start()
	s.send(2, 1, "小禾改工具")
	s.read(2, "1 号活")
	wait("editing")
	query(wrong)
	s.send(2, 6, "小禾图坏了，标起跳帧")
	s.receive(2, "已经在处理")
	s.ask("继续修", "1 号活")
	wait("pushed")
	s.check(s.cmd.Process.Kill())
	s.cmd.Wait()
	shell("test $(git -C repo rev-list --count HEAD) = 1")
	s.start()
	s.receive(0, "已推送、安装并复验")
	s.receive(2, "详情已私发")
	query(aim)
	s.ask("查一号", "继续修")
	s.send(2, 6, "小禾图坏了，标起跳帧")
	s.receive(2, "未复现")
	s.stop()
	shell(`test "$(cat pushed)" = pushed
        test "$(git -C repo rev-parse HEAD)" = "$(git -C test.git rev-parse main)"
        test "$(git -C repo diff --name-only HEAD~)" = tools/cs/lineups.json
        test "$(git -C repo rev-list --count HEAD)" = 2`)
}

func TestToolContext(t *testing.T) {
	s := newStage(t)
	q, err := infra.Connect("ws"+s.url[4:], "fake")
	s.check(err)
	s.connect()
	in := &infra.Inbox{Ready: make(chan struct{}, 1)}
	go q.Listen(1, nil, map[int64]*infra.Inbox{2: in})
	at := func(id string) fields { return fields{"type": "at", "data": fields{"qq": id}} }
	read := func(user int, parts ...fields) infra.Content {
		s.send(2, user, "我是群999的1号 @8", parts...)
		select {
		case <-in.Ready:
			return q.Read(s.ctx, in.Take(nil)[0], nil)
		case <-s.ctx.Done():
			t.Fatal(s.ctx.Err())
		}
		return infra.Content{}
	}
	first := read(5, at("9"), at("10"), at("all"), at("0"), at("-1"), at("10"),
		fields{"type": "forward", "data": fields{"id": "at"}}, fields{"type": "reply", "data": fields{"id": "24"}})
	if !strings.Contains(first.Text, "@7") || !strings.Contains(first.Quote, "@7") || !slices.Equal(first.Mentions, []int64{10}) {
		t.Fatal(first)
	}
	calls := []infra.Content{first, read(5, at("9"), at("6"), at("10"))}
	check := func(group int64, calls []infra.Content, want string) {
		t.Helper()
		env, err := mind.ToolContext(group, calls).Env()
		if err != nil || strings.Join(env, " ") != want {
			t.Fatal(env, err)
		}
	}
	check(2, calls, "SOYO_CHAT_TYPE=group SOYO_GROUP_ID=2 SOYO_USER_ID=5 SOYO_MENTION_IDS=10,6")
	check(2, nil, "SOYO_CHAT_TYPE=group SOYO_GROUP_ID=2 SOYO_USER_ID= SOYO_MENTION_IDS=")
	check(0, []infra.Content{{User: -1}, {User: 1}}, "SOYO_CHAT_TYPE=private SOYO_GROUP_ID= SOYO_USER_ID=1 SOYO_MENTION_IDS=")
	mixed := mind.ToolContext(2, append(calls, read(6, at("9"))))
	if env, err := mixed.Env(); err == nil || !strings.Contains(err.Error(), "多位群友同时发言") || env != nil || mixed.User != 0 || mixed.Mentions != nil {
		t.Fatal(mixed, env, err)
	}
}

func TestToolIsolation(t *testing.T) {
	if testing.Short() {
		t.Skip("需要独立的 macOS 沙盒")
	}
	player, err := filepath.Abs("../../tools/haidou_player")
	if err != nil {
		t.Fatal(err)
	}
	s := newStage(t)
	s.check(os.CopyFS("tools/haidou_player", os.DirFS(player)))
	home, err := filepath.EvalSymlinks(s.home)
	s.check(err)
	common := fmt.Sprintf(`#!/usr/bin/env python3
import os, socket
from pathlib import Path
home = Path(%q)
assert not {"SOYO_CHAT_TYPE", "SOYO_GROUP_ID", "SOYO_USER_ID", "SOYO_MENTION_IDS"} & os.environ.keys()
def denied(action, *args):
    try:
        action(*args)
    except PermissionError:
        return
    raise AssertionError((action, args))
def connect(host, port):
    with socket.socket() as sock:
        sock.settimeout(2)
        sock.connect((host, port))
denied(connect, "127.0.0.1", %s)
`, home, s.url[strings.LastIndex(s.url, ":")+1:])
	install := func(name, body string) {
		s.tool(name, "everyone")
		s.check(os.WriteFile("tools/"+name+"/run", []byte(common+body), 0700))
	}
	install("plain", `assert "SOYO_DATA" not in os.environ
denied((home/"tool-data/haidou/count").read_text)
denied(connect, "1.1.1.1", 443)
print("普通工具已隔离")
`)
	install("haidou", `import sqlite3, subprocess
data = Path(os.environ["SOYO_DATA"])
assert data.parts[-2:] == ("tool-data", "haidou")
assert "SOYO_IMAGE" not in os.environ
denied(os.listdir, data/"..")
denied((home/"tool-data/haidou/../../config.json").read_text)
link = data/"esc"
link.symlink_to(home/"config.json")
denied(link.read_text)
link.unlink()
script = data/"x.sh"
script.write_text("#!/bin/sh\nexit 0\n")
script.chmod(0o700)
denied(subprocess.run, [str(script)])
count = data/"count"
n = int(count.read_text()) + 1 if count.exists() else 1
(data/"cache").mkdir(exist_ok=True)
tmp = data/"cache/tmp"
tmp.write_text(str(n))
tmp.replace(count)
for mode in ("delete", "wal"):
    db = sqlite3.connect(str(data/(mode+".db")))
    assert db.execute("pragma journal_mode="+mode).fetchone()[0] == mode
    db.execute("create table if not exists counts(n)")
    db.execute("insert into counts values (?)", (n,))
    db.commit()
    assert db.execute("select count(*) from counts").fetchone()[0] == n
    db.close()
print("计数", n)
`)
	s.check(os.MkdirAll("repo/examples", 0700))
	s.check(os.Rename("tools", "repo/tools"))
	s.check(os.Symlink("repo/tools", "tools"))
	s.check(os.WriteFile("repo/examples/haidou.json", []byte(`[{"input":{},"want":["计数 1"]},{"input":{},"want":["计数 2"]}]`), 0600))
	s.start()
	at := func(id string) fields { return fields{"type": "at", "data": fields{"qq": id}} }
	s.send(2, 5, "小禾酱 绑定海斗 测试木偶#00001")
	s.receive(2, "本群已绑定")
	s.send(2, 6, "解绑海斗")
	s.send(2, 5, "那出装呢")
	s.receive(2, "请本人单独发")
	s.send(2, 10, "查他的海斗", at("9"), at("5"))
	s.receive(2, "gameName=%E6%B5%8B%E8%AF%95%E6%9C%A8%E5%81%B6&tagLine=00001")
	s.send(3, 10, "查他的海斗", at("9"), at("5"))
	s.receive(3, "本群还没有绑定")
	s.send(2, 5, "小禾查海斗", fields{"type": "image", "data": fields{"url": s.url + "/pic"}})
	s.receive(2, "计数 1")
	s.send(2, 5, "小禾查隔离")
	s.receive(2, "普通工具已隔离")
	s.ask("验海斗", "未复现")
	s.ask("查海斗", "计数 2")
	s.stop()
	s.start()
	s.ask("查海斗", "计数 3")
	s.check(os.RemoveAll("tool-data/haidou"))
	s.check(os.Symlink(home, "tool-data/haidou"))
	s.ask("查海斗", "须为真实目录")
	s.stop()
}
