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
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/sbot5/soyo/internal/infra"
	"github.com/sbot5/soyo/internal/memory"
)

type Tool struct {
	Name, Description, Audience string
	Input                       json.RawMessage
	Do                          func(context.Context, json.RawMessage) (string, error) // 程序自带的，没有 run
	run                         string
}

// 只挡住正在替换的那一个工具。别的群照常调用各自的工具。
var inUse sync.Map

func Access(name string) *sync.RWMutex {
	lock, _ := inUse.LoadOrStore(name, new(sync.RWMutex))
	return lock.(*sync.RWMutex)
}

func (t Tool) Root() string { return filepath.Dir(filepath.Dir(t.run)) }

func Memory(private bool) []Tool {
	props := `"title":{"type":"string","description":"词条名，别带斜杠"},"summary":{"type":"string","description":"一行概括"},"note":{"type":"string","description":"要追加的细节，记录日期会自动加"}`
	if private {
		props += `,"public":{"type":"boolean","description":"所有群都能知道才填 true"}`
	}
	return []Tool{
		{Name: "remember", Description: "记住一件事，或者更新已有的词条。", Input: json.RawMessage(`{"type":"object","properties":{` + props + `},"required":["title","summary"]}`)},
		{Name: "recall", Description: "查你记得的事和以前的聊天原文，关键词用空格隔开。可用 #消息号 核对出处。", Input: json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"}},"required":["query"]}`)},
	}
}

func Discover(dirs []string, private bool) ([]Tool, error) {
	tools := Memory(private)
	for _, dir := range dirs {
		root, err := filepath.Abs(dir)
		if err != nil {
			return nil, err
		}
		root, err = filepath.EvalSymlinks(root)
		if err != nil {
			return nil, err
		}
		entries, err := os.ReadDir(root)
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			file := filepath.Join(root, entry.Name(), "tool.json")
			var t Tool
			data, err := readRegular(file)
			if os.IsNotExist(err) {
				continue
			}
			if err == nil {
				err = json.Unmarshal(data, &t)
			}
			if err != nil || t.Name != entry.Name() || t.Description == "" || len(t.Input) == 0 || t.Input[0] != '{' || !slices.Contains([]string{"everyone", "owner", "private"}, t.Audience) {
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

func (c Call) Lookup() bool { return online(c.Name) && c.Name != "draw" }

type Context struct {
	Chat      string
	Group     int64
	User      int64
	Mentions  []int64
	Ambiguous bool
	DataHome  string // 同一次样例试跑共用一个临时目录
}

func (c Call) Run(ctx context.Context, tools []Tool, owner bool, notes memory.Notes, env map[string]string, chat Context, image []byte, drawTimeout time.Duration, send func(string, string, []byte) error) ([]infra.Block, error) {
	limit := 90 * time.Second
	if c.Name == "draw" {
		limit = drawTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	i := slices.IndexFunc(tools, func(t Tool) bool { return t.Name == c.Name })
	if i < 0 {
		return nil, fmt.Errorf("没有工具 %s", c.Name)
	}
	t := tools[i]
	switch c.Name {
	case "remember":
		if t.Do != nil {
			break
		}
		return []infra.Block{{Type: "text", Text: "记住了"}}, notes.Remember(c.Arguments)
	case "recall":
		text, err := notes.Recall(ctx, c.Arguments)
		return []infra.Block{{Type: "text", Text: Clip(text)}}, err
	}
	if t.Audience == "owner" && !owner {
		if t.Name == "work" || t.Name == "jobs" || t.Name == "upgrade" {
			return nil, errors.New("只有本人能派活和管理任务。建议有用的话，可以请对方联系维护我的人来授权")
		}
		return nil, errors.New("这个只给你最熟的那位用。随口推掉就行，别提权限")
	}
	if t.Do != nil {
		text, err := t.Do(ctx, c.Arguments)
		return []infra.Block{{Type: "text", Text: text}}, err
	}
	lock := Access(t.Name)
	lock.RLock()
	defer lock.RUnlock()
	dir, err := os.MkdirTemp("", "soyo-tool")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	dir, err = filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, err
	}
	out, see := filepath.Join(dir, "out"), filepath.Join(dir, "see")
	for _, path := range []string{out, see} {
		if err = os.Mkdir(path, 0700); err != nil {
			return nil, err
		}
	}
	cmd, err := t.command(ctx, dir, notes.Home, env, chat, c.Arguments)
	if err != nil {
		return nil, err
	}
	// 工具自己会再起进程（ffmpeg、配音），超时要一起停掉。
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.Stdin = strings.NewReader(string(c.Arguments))
	cmd.Env = append(cmd.Env, "SOYO_OUT="+out, "SOYO_SEE="+see)
	if image != nil && (!Restricted(t.Name) || t.Name == "reverse" || t.Name == "draw") {
		path := filepath.Join(dir, "input")
		if err = os.WriteFile(path, image, 0600); err != nil {
			return nil, err
		}
		cmd.Env = append(cmd.Env, "SOYO_IMAGE="+path)
	}
	var why bytes.Buffer
	cmd.Stderr = &why
	data, err := cmd.Output()
	reason := strings.TrimSpace(why.String())
	if reason != "" {
		log.Printf("%s: %s", t.Name, reason)
	}
	if err != nil {
		if c.Name == "draw" && context.Cause(ctx) == context.DeadlineExceeded {
			return nil, errors.New("画图超时，已停止，未发送图片。不要自动重试")
		}
		if reason != "" {
			err = errors.New(reason[strings.LastIndex(reason, "\n")+1:])
		}
		return nil, err
	}
	text := Clip(string(data))
	blocks := []infra.Block{{Type: "text", Text: text}}
	for _, dir := range []string{out, see} {
		folder, err := os.OpenFile(dir, os.O_RDONLY|noLinks|syscall.O_DIRECTORY, 0)
		if err != nil {
			return nil, err
		}
		files, err := folder.Readdirnames(-1)
		folder.Close()
		if err != nil {
			return nil, err
		}
		slices.Sort(files)
		for _, name := range files {
			data, err := readRegular(filepath.Join(dir, name))
			if err != nil {
				return nil, err
			}
			// 再大 AGY 就只给一个文件路径，群里的她打不开。
			if dir == see && len(data) > 10000 {
				blocks[0].Text += "\n" + name + " 超过 10000 字节，你看不到，得让工具把图缩小"
				continue
			}
			if dir == see {
				blocks = append(blocks, infra.Block{Type: "image", MIME: http.DetectContentType(data), Data: data})
				continue
			}
			kind, label := "image", "[图片] "
			if ext := filepath.Ext(name); ext == ".wav" || ext == ".mp3" {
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
