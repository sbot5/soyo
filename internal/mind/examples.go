package mind

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/sbot5/soyo/internal/capabilities"
	"github.com/sbot5/soyo/internal/memory"
)

// 只在合入工具时短暂挡住发现和调用。开发、实跑和审查都用独立目录。
var installation sync.RWMutex
var toolName = regexp.MustCompile(`^[a-z][a-z0-9_]{0,47}$`)

type example struct {
	Input json.RawMessage `json:"input"`
	Want  []string        `json:"want"`
	Files []string        `json:"files,omitempty"` // 相对本机 assets 的原件，按发出顺序逐张核对
}

func (c *Chat) examples(name, source string, supplied []example) ([]example, error) {
	if !toolName.MatchString(name) || slices.Contains(strings.Fields("remember recall work jobs keep upgrade fault"), name) {
		return nil, errors.New("工具名无效或与内置功能重名")
	}
	root, err := filepath.EvalSymlinks(filepath.Join(c.Home, "repo/tools"))
	if err != nil {
		return nil, err
	}
	if !slices.Contains(c.Tools, root) {
		return nil, errors.New("安装仓的 tools 没有接入聊天")
	}
	data, err := os.ReadFile(filepath.Join(c.Home, "repo/examples", name+".json"))
	var cases []example
	if err == nil {
		if err = json.Unmarshal(data, &cases); err != nil {
			return nil, err
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	// 补话沿用旧编号。按本轮开工时间比较，只有后来成功的安装才能替代暂缓要求。
	history := len(cases) == 0 && len(supplied) == 0 && !capabilities.Restricted(name)
	if source != "本人" || history {
		var installed, held time.Time
		for _, j := range c.jobs() {
			d := j.Dev
			if d == nil || d.Tool != name {
				continue
			}
			j.mu.Lock()
			if !j.over() || j.Status == "进行中" {
				j.mu.Unlock()
				return nil, errActive
			}
			if (d.Hold || d.Plan || d.Commit != d.Installed) && j.Started.After(held) {
				held = j.Started
			}
			if j.Status == "完成" && d.Installed != "" && j.Started.After(installed) {
				installed = j.Started
				if history {
					cases = d.Examples
				}
			}
			j.mu.Unlock()
		}
		if source != "本人" && held.After(installed) {
			return nil, errActive
		}
	}
	for _, x := range supplied {
		for _, f := range x.Files {
			if f != "image" && f != "record" {
				return nil, errors.New("临时样例只能指定图片或语音类型")
			}
		}
	}
	cases = append(cases, supplied...)
	if len(cases) < 2 {
		return nil, errors.New("请给出原例和相邻用法，分别填 input 和 want")
	}
	for _, x := range cases {
		if len(x.Input) == 0 || x.Input[0] != '{' || len(x.Want) == 0 || slices.ContainsFunc(x.Want, func(s string) bool { return strings.TrimSpace(s) == "" }) {
			return nil, errors.New("样例需要工具参数和预期文字")
		}
		for _, f := range x.Files {
			if !filepath.IsLocal(f) || filepath.Clean(f) != f {
				return nil, errors.New("样例只能用本工具的本地图例")
			}
		}
	}
	return cases, nil
}

// 只把可比对的实跑差异交给自修。缺数据、网络错误和沙箱失败不能认作工具缺陷。
type mismatch struct{ error }

// 只从安装版取图。程序把本次用的几张放进验收目录，开发会话拿不到本地素材。
func (c *Chat) originals(dir string, d *development) (map[string][]byte, error) {
	refs := map[string][]byte{}
	repo := filepath.Join(c.Home, "repo")
	for _, x := range d.Examples {
		for _, name := range x.Files {
			if name == "image" || name == "record" {
				continue
			}
			rel := filepath.Join("tools", d.Tool, "assets")
			root, err := os.OpenRoot(filepath.Join(repo, "tools", d.Tool))
			if err != nil {
				return nil, err
			}
			data, err := root.ReadFile(filepath.Join("assets", name))
			root.Close()
			if err != nil {
				return nil, err
			}
			if _, err = jpeg.Decode(bytes.NewReader(data)); err != nil {
				return nil, fmt.Errorf("原图 %s 无法解码：%w", name, err)
			}
			refs[name] = data
			if dir != repo {
				path := filepath.Join(dir, rel, name)
				if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
					return nil, err
				}
				if err = os.WriteFile(path, data, 0600); err != nil {
					return nil, err
				}
			}
		}
	}
	return refs, nil
}

// 从聊天相同的入口收集文字和附件，不会真的发给 QQ。
func (c *Chat) checkExamples(ctx context.Context, dir string, d *development) (string, error) {
	refs, err := c.originals(dir, d)
	if err != nil {
		return "", err
	}
	dirs := []string{filepath.Join(dir, "tools")}
	if dir == filepath.Join(c.Home, "repo") {
		dirs = c.Tools
	}
	installation.RLock()
	tools, err := capabilities.Discover(dirs, true)
	installation.RUnlock()
	if err != nil {
		return "", err
	}
	if d.Source != "本人" {
		root, err := filepath.EvalSymlinks(filepath.Join(dir, "tools"))
		if err != nil {
			return "", err
		}
		i := slices.IndexFunc(tools, func(t capabilities.Tool) bool { return t.Name == d.Tool })
		if i < 0 || tools[i].Audience != "everyone" || tools[i].Root() != root {
			return "", errors.New("没有可自主复现的公开工具")
		}
	}
	dataHome, err := os.MkdirTemp("", "soyo-data-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dataHome)
	chat := capabilities.Context{DataHome: dataHome}
	var results []string
	for _, x := range d.Examples {
		var req struct {
			Action string
			Edit   bool
		}
		switch d.Tool {
		case "draw", "bili", "douyin":
			if err = json.Unmarshal(x.Input, &req); err != nil {
				return "", err
			}
		}
		var ref bytes.Buffer
		if d.Tool == "reverse" || d.Tool == "draw" && req.Edit {
			if err = jpeg.Encode(&ref, image.NewGray(image.Rect(0, 0, 64, 64)), nil); err != nil {
				return "", err
			}
		}
		type attachment struct {
			kind string
			data []byte
		}
		var got []attachment
		call := capabilities.Call{Name: d.Tool, Arguments: x.Input}
		blocks, err := call.Run(ctx, tools, d.Source == "本人", memory.Notes{Home: c.Home}, c.Env, chat, ref.Bytes(), c.drawTimeout(), func(_, kind string, data []byte) error {
			got = append(got, attachment{kind, data})
			return nil
		})
		if err != nil {
			return "", fmt.Errorf("%s 执行失败：%w", x.Input, err)
		}
		if (d.Tool == "bili" || d.Tool == "douyin") && req.Action == "video" {
			if len(blocks) < 2 {
				return "", errors.New("未收到视频帧")
			}
			for _, frame := range blocks[1:] {
				if _, err = jpeg.Decode(bytes.NewReader(frame.Data)); err != nil {
					return "", fmt.Errorf("视频帧无法解码：%w", err)
				}
			}
		}
		text, _, _ := strings.Cut(blocks[0].Text, "\n已经发出去了")
		for _, part := range x.Want {
			if !strings.Contains(text, part) {
				return "", mismatch{fmt.Errorf("%s 结果缺少 %q", x.Input, part)}
			}
		}
		if len(got) != len(x.Files) {
			return "", mismatch{fmt.Errorf("%s 收到 %d 个附件，应有 %d 个", x.Input, len(got), len(x.Files))}
		}
		for i, name := range x.Files {
			file := got[i]
			mime, _, _ := strings.Cut(http.DetectContentType(file.data), "/")
			if name == "image" && file.kind == "image" && mime == "image" || name == "record" && file.kind == "record" && mime == "audio" {
				continue
			}
			if file.kind != "image" || refs[name] == nil || !bytes.Equal(file.data, refs[name]) {
				return "", mismatch{fmt.Errorf("%s 第 %d 个附件与 %s 不符", x.Input, i+1, name)}
			}
		}
		results = append(results, fmt.Sprintf("%s → %s（核对附件 %d 个、画面 %d 张）", x.Input, text, len(got), len(blocks)-1))
	}
	return strings.Join(results, "\n"), nil
}
