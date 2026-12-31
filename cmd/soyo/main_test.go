package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

type fields map[string]any

func TestMain(m *testing.M) {
	switch filepath.Base(os.Args[0]) {
	case "agy":
		model()
	case "soyo":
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

func model() {
	in, out := json.NewDecoder(os.Stdin), json.NewEncoder(os.Stdout)
	var release func()
	urls, menus := map[string]string{}, map[string]string{}
	agent := os.Args[len(os.Args)-1]
	profile := ".gemini/config/agents/" + agent + "/agent.md"
	if agent == "soyo-guest" {
		body, err := os.ReadFile(profile)
		if err != nil || !bytes.Contains(body, []byte("tools: [search_web]\ncommandExecutionPolicy: \"off\"")) || !slices.Contains(os.Args, "--sandbox") {
			panic("群工具权限")
		}
	}
	for {
		var req struct {
			ID     int
			Method string
			Params struct {
				SessionID  string
				MCPServers []struct{ URL string }
				Prompt     []struct{ Text string }
			}
		}
		if in.Decode(&req) != nil {
			return
		}
		id := req.Params.SessionID
		result := fields{}
		switch req.Method {
		case "session/new":
			id = fmt.Sprintf("%d-%d", os.Getpid(), req.ID)
			body, err := os.ReadFile(profile)
			if err != nil {
				panic(err)
			}
			list := mcp(req.Params.MCPServers[0].URL, "tools/list", nil)
			for name := range strings.SplitSeq(list, ",") {
				if !bytes.Contains(body, []byte("- "+name+"：")) {
					panic("系统提示里没写 " + name)
				}
			}
			if strings.Contains(list, "vault") == (agent == "soyo-guest") {
				panic("private 工具给错了人")
			}
			fallthrough
		case "session/resume":
			result["sessionId"] = id
			urls[id] = req.Params.MCPServers[0].URL
			menus[id] = mcp(urls[id], "tools/list", nil)
		case "session/prompt":
			if urls[id] == "" {
				panic("会话未接上")
			}
			var text string
			for _, block := range req.Params.Prompt {
				text += block.Text
			}
			text = strings.TrimSpace(text)
			answer := id + " " + text
			call := func(name string, args fields) string {
				return mcp(urls[id], "tools/call", fields{"name": name, "arguments": args})
			}
			cached := 0
			switch {
			case strings.HasSuffix(text, "画画"):
				answer = call("paint", fields{"color": "red"})
				if strings.Contains(answer, "已经发出去了") {
					answer = "[[noreply]]"
				}
			case strings.HasSuffix(text, "记一笔"):
				answer = call("remember", fields{"title": "花园", "summary": "紫色鸢尾", "note": "窗边", "public": true})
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
				cached = 60000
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
			case strings.HasSuffix(text, "分条"):
				if err := os.WriteFile("thinking", nil, 0600); err != nil {
					panic(err)
				}
				time.Sleep(300 * time.Millisecond)
				answer += "[[split]]第二条"
			}
			finish := func() {
				update := fields{"sessionUpdate": "agent_message_chunk", "content": fields{"type": "text", "text": answer}}
				out.Encode(fields{"method": "session/update", "params": fields{"sessionId": id, "update": update}})
				out.Encode(fields{"id": req.ID, "result": fields{"usage": fields{"inputTokens": 100, "cachedReadTokens": cached}}})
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

func TestChat(t *testing.T) {
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	home := t.TempDir()
	t.Chdir(home)
	ctx, cancel := context.WithTimeout(t.Context(), 35*time.Second)
	defer cancel()
	exe, err := os.Executable()
	check(err)
	for _, name := range []string{"soyo", "agy"} {
		check(os.Symlink(exe, name))
	}
	check(os.Mkdir("mind", 0700))
	for _, name := range []string{"soul", "owner", "group"} {
		check(os.WriteFile("mind/"+name+".md", []byte(name), 0600))
	}
	conns := make(chan *websocket.Conn, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		conns <- ws
	}))
	defer server.Close()
	config := fmt.Sprintf(`{"owner":1,"url":"ws%s","token":"fake","groups":[2,3],"names":["小禾"],"model":"mock","tools":["tools"],"env":{"PAINT":"red"}}`, server.URL[4:])
	check(os.WriteFile("config.json", []byte(config), 0600))
	var cmd *exec.Cmd
	var ws *websocket.Conn
	var logs bytes.Buffer
	start := func() {
		cmd = exec.CommandContext(ctx, "./soyo")
		cmd.Env = append(os.Environ(), "PATH="+home+":"+os.Getenv("PATH"), "SOYO_HOME="+home, "HOME="+home)
		cmd.Stderr = &logs
		check(cmd.Start())
		select {
		case ws = <-conns:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	stop := func() {
		check(ws.CloseNow())
		if err := cmd.Wait(); cmd.ProcessState.ExitCode() != 1 {
			t.Fatal(err, logs.String())
		}
	}
	send := func(group, user int, text string, extra ...fields) {
		kind := "group"
		if group == 0 {
			kind = "private"
		}
		parts := append(extra, fields{"type": "text", "data": fields{"text": text}})
		check(wsjson.Write(ctx, ws, fields{"post_type": "message", "message_type": kind, "self_id": 9, "group_id": group, "user_id": user, "sender": fields{"nickname": fmt.Sprint("同学", user)}, "message": parts}))
	}
	receive := func(group int, want string) string {
		t.Helper()
		var msg struct {
			Echo   int
			Action string
			Params struct {
				Group   int `json:"group_id"`
				User    int `json:"user_id"`
				Message json.RawMessage
			}
		}
		check(wsjson.Read(ctx, ws, &msg))
		if msg.Action == "get_msg" {
			check(wsjson.Write(ctx, ws, fields{"status": "ok", "echo": msg.Echo, "data": fields{"group_id": group, "user_id": 9}}))
			check(wsjson.Read(ctx, ws, &msg))
		}
		var body string
		if bytes.HasPrefix(msg.Params.Message, []byte("[")) {
			body = string(msg.Params.Message)
		} else {
			check(json.Unmarshal(msg.Params.Message, &body))
		}
		if msg.Params.Group != group || group == 0 && msg.Params.User != 1 || !strings.Contains(body, want) {
			t.Fatalf("想要群 %d 的 %q，收到 %+v", group, want, msg)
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
grep -q "$PAINT" || exit 1
printf red >"$SOYO_OUT/red.png"
echo 红色
`), 0700))
	}
	tool("paint", "owner")
	tool("vault", "private")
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
	start()
	send(4, 1, "小禾")
	send(0, 5, "不是主人")
	send(2, 5, "背景")
	send(2, 1, "暂停", fields{"type": "at", "data": fields{"qq": "9"}})
	waitFor("waiting")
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
	send(3, 1, "小禾权限")
	read(3, "deny")

	read(0, "下一轮\n同学1：权限allow")
	send(3, 1, "继续")
	read(3, "继续")
	send(3, 1, "释放")
	read(2, "同学5：背景\n同学1→你：@你 暂停")
	send(2, 1, "接着说")
	id := read(2, "接着说")
	send(2, 1, "沉默")
	waitFor("silent")
	send(2, 7, "", fields{"type": "face", "data": fields{"id": "1"}})
	send(2, 8, "引用", fields{"type": "reply", "data": fields{"id": "23"}})
	if read(2, "同学7：[表情]\n同学8→你：（引用你：）引用") != id {
		t.Fatal("别人发个表情就换了会话")
	}
	send(2, 1, "小禾看图", fields{"type": "image", "data": fields{"url": "http://127.0.0.1:1/a.png"}})
	read(2, "（有张图没取到）")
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
	send(2, 1, "小禾画画")
	if pic := receive(2, "base64://cmVk"); !strings.Contains(pic, `"type":"image"`) {
		t.Fatal(pic)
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
	send(2, 1, "小禾查以前")
	if msg := receive(2, "同学6：回溯青石"); strings.Contains(msg, "海蓝") || !strings.Contains(msg, "窗边") {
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
	stop()
}
