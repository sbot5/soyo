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

func model() {
	in, out := json.NewDecoder(os.Stdin), json.NewEncoder(os.Stdout)
	var release func()
	known := map[string]bool{}
	if slices.Contains(os.Args, "soyo-guest") {
		body, err := os.ReadFile(".gemini/config/agents/soyo-guest/agent.md")
		if err != nil || !bytes.Contains(body, []byte("tools: [search_web]\ncommandExecutionPolicy: \"off\"")) || !slices.Contains(os.Args, "--sandbox") {
			panic("群工具权限")
		}
	}
	for {
		var req struct {
			ID     int
			Method string
			Params struct {
				SessionID string
				Prompt    []struct{ Text string }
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
			fallthrough
		case "session/resume":
			result["sessionId"] = id
			known[id] = true
		case "session/prompt":
			if !known[id] {
				panic("会话未接上")
			}
			var text string
			for _, block := range req.Params.Prompt {
				text += block.Text
			}
			text = strings.TrimSpace(text)
			answer := id + " " + text
			cached := 0
			switch {
			case strings.HasSuffix(text, "释放"):
				release()
				answer = "[[noreply]]"
			case strings.HasSuffix(text, "沉默"):
				answer = "[[noreply]]"
			case strings.HasSuffix(text, "聊了很久"):
				cached = 60000
			case strings.HasSuffix(text, "权限"):
				opts := []fields{{"kind": "allow_once", "optionId": "allow"}, {"kind": "reject_once", "optionId": "deny"}}
				out.Encode(fields{"method": "session/request_permission", "id": "perm", "params": fields{"sessionId": id, "options": opts}})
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
	config := fmt.Sprintf(`{"owner":1,"url":"ws%s","token":"fake","groups":[2,3],"names":["小禾"],"model":"mock"}`, server.URL[4:])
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
	read := func(group int, want string) string {
		t.Helper()
		var msg struct {
			Echo   int
			Action string
			Params struct {
				Group   int `json:"group_id"`
				User    int `json:"user_id"`
				Message string
			}
		}
		check(wsjson.Read(ctx, ws, &msg))
		if msg.Action == "get_msg" {
			check(wsjson.Write(ctx, ws, fields{"status": "ok", "echo": msg.Echo, "data": fields{"group_id": group, "user_id": 9}}))
			check(wsjson.Read(ctx, ws, &msg))
		}
		if msg.Params.Group != group || group == 0 && msg.Params.User != 1 || !strings.Contains(msg.Params.Message, want) {
			t.Fatalf("想要群 %d 的 %q，收到 %+v", group, want, msg)
		}
		if want != "断线" {
			check(wsjson.Write(ctx, ws, fields{"status": "ok", "echo": msg.Echo, "data": fields{"message_id": 12}}))
		}
		return strings.Fields(msg.Params.Message)[0]
	}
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
	stop()
}
