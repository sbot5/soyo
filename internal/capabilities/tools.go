package capabilities

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/sbot5/soyo/internal/infra"
	"github.com/sbot5/soyo/internal/memory"
)

type Tool struct {
	Name, Description, Audience string
	Input                       json.RawMessage
	run                         string
}

func Memory(private bool) []Tool {
	props := `"title":{"type":"string","description":"词条名，别带斜杠"},"summary":{"type":"string","description":"一行概括"},"note":{"type":"string","description":"要追加的细节，记录日期会自动加"}`
	if private {
		props += `,"public":{"type":"boolean","description":"所有群都能知道才填 true"}`
	}
	return []Tool{
		{Name: "remember", Description: "记住一件事，或者更新已有的词条。", Input: json.RawMessage(`{"type":"object","properties":{` + props + `},"required":["title","summary"]}`)},
		{Name: "recall", Description: "查你记得的事和以前的聊天原文，关键词用空格隔开。", Input: json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"}},"required":["query"]}`)},
	}
}

func Discover(dirs []string, private bool) ([]Tool, error) {
	tools := Memory(private)
	if private {
		tools = append(tools,
			Tool{Name: "keep", Description: "把对方最近发的那张图存成你的表情，同名的会换掉。", Input: json.RawMessage(`{"type":"object","properties":{"name":{"type":"string"}},"required":["name"]}`)},
			Tool{Name: "work", Description: "花一分钟以上的活交给后台。那边看不见聊天，要求、背景、路径都要写全。传 id 给已有的活补要求或追问。", Input: json.RawMessage(`{"type":"object","properties":{"task":{"type":"string"},"id":{"type":"integer"}},"required":["task"]}`)},
			Tool{Name: "jobs", Description: "查看后台进度，传 stop 编号叫停那个活。", Input: json.RawMessage(`{"type":"object","properties":{"stop":{"type":"integer"}}}`)})
	}
	for _, dir := range dirs {
		files, err := filepath.Glob(filepath.Join(dir, "*", "tool.json"))
		if err != nil {
			return nil, err
		}
		for _, file := range files {
			var t Tool
			data, err := os.ReadFile(file)
			if err == nil {
				err = json.Unmarshal(data, &t)
			}
			if err != nil || t.Name == "" || t.Description == "" || len(t.Input) == 0 || t.Input[0] != '{' || !slices.Contains([]string{"everyone", "owner", "private"}, t.Audience) {
				log.Printf("跳过无效工具 %s: %v", file, err)
				continue
			}
			if private || t.Audience != "private" {
				t.run = filepath.Join(filepath.Dir(file), "run")
				tools = append(tools, t)
			}
		}
	}
	return tools, nil
}

func Clip(text string) string {
	r := []rune(strings.TrimSpace(text))
	return string(r[:min(4000, len(r))])
}

func (c Call) Run(ctx context.Context, tools []Tool, owner bool, notes memory.Notes, env map[string]string, send func(string, string, []byte) error) ([]infra.Block, error) {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	switch c.Name {
	case "remember":
		return []infra.Block{{Type: "text", Text: "记住了"}}, notes.Remember(c.Arguments)
	case "recall":
		text, err := notes.Recall(ctx, c.Arguments)
		return []infra.Block{{Type: "text", Text: Clip(text)}}, err
	}
	i := slices.IndexFunc(tools, func(t Tool) bool { return t.Name == c.Name })
	if i < 0 {
		return nil, fmt.Errorf("没有工具 %s", c.Name)
	}
	t := tools[i]
	if t.Audience == "owner" && !owner {
		return nil, errors.New("这个只给你最熟的那位用。随口推掉就行，别提权限")
	}
	out, err := os.MkdirTemp("", "soyo-out")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(out)
	see, err := os.MkdirTemp("", "soyo-see")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(see)
	cmd := exec.CommandContext(ctx, t.run)
	// 工具自己会再起进程（ffmpeg、配音），超时要一起停掉。
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.Stdin = strings.NewReader(string(c.Arguments))
	cmd.Env = os.Environ()
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	cmd.Env = append(cmd.Env, "SOYO_OUT="+out, "SOYO_SEE="+see)
	var why bytes.Buffer
	cmd.Stderr = &why
	data, err := cmd.Output()
	reason := strings.TrimSpace(why.String())
	if reason != "" {
		log.Printf("%s: %s", t.Name, reason)
	}
	if err != nil {
		if reason != "" {
			err = errors.New(reason[strings.LastIndex(reason, "\n")+1:])
		}
		return nil, err
	}
	text := Clip(string(data))
	blocks := []infra.Block{{Type: "text", Text: text}}
	for _, dir := range []string{out, see} {
		files, err := os.ReadDir(dir)
		if err != nil {
			return nil, err
		}
		for _, f := range files {
			data, err := os.ReadFile(filepath.Join(dir, f.Name()))
			if err != nil {
				return nil, err
			}
			// 再大 AGY 就只给一个文件路径，群里的她打不开。
			if dir == see && len(data) > 10000 {
				blocks[0].Text += "\n" + f.Name() + " 超过 10000 字节，你看不到，得让工具把图缩小"
				continue
			}
			if dir == see {
				blocks = append(blocks, infra.Block{Type: "image", MIME: http.DetectContentType(data), Data: data})
				continue
			}
			kind, label := "image", "[图片] "
			if ext := filepath.Ext(f.Name()); ext == ".wav" || ext == ".mp3" {
				kind, label = "record", "[语音] "
			}
			line, _, _ := strings.Cut(text, "\n")
			blocks[0].Text = text + "\n已经发出去了，没别的要说就只回 [[noreply]]"
			if err := send(label+line, kind, data); err != nil {
				log.Print(err)
				blocks[0].Text = text + "\n不确定发没发出去，别再发一次"
			}
		}
	}
	return blocks, nil
}
