package capabilities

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
	"slices"
	"strings"
	"time"
)

type Example struct {
	Input  json.RawMessage `json:"input"`
	Want   []string        `json:"want"`
	Files  []string        `json:"files,omitempty"`
	Image  bool            `json:"image,omitempty"`
	Frames bool            `json:"frames,omitempty"`
}

// 只有可复现的结果差异才询问本人是否修复。未完成调用和缺少资源不算。
type mismatch struct {
	error
	Actual string // 只作为试跑反馈，不能成为群友触发的开发指令
}

// 登记样例可以引用安装版原图。临时样例只能指定附件类型。
func loadExamples(home, name string, supplied []Example) ([]Example, error) {
	var cases []Example
	data, err := ReadTrusted(filepath.Join(home, "repo/examples", name+".json"))
	if err == nil {
		if err := json.Unmarshal(data, &cases); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	registered := len(cases)
	cases = append(cases, supplied...)
	for i, x := range cases {
		if i >= registered && slices.ContainsFunc(x.Files, func(f string) bool { return f != "image" && f != "record" && f != "forward" }) {
			return nil, errors.New("临时样例只能指定图片、语音或合并转发")
		}
		if len(x.Input) == 0 || x.Input[0] != '{' || len(x.Want) == 0 || slices.ContainsFunc(x.Want, func(s string) bool { return strings.TrimSpace(s) == "" }) {
			return nil, errors.New("样例需要工具参数和预期文字")
		}
	}
	return cases, nil
}

// 原件只从安装版读取，按需复制给候选版，不允许覆盖候选树中的文件。
func (t Tool) originals(home string, cases []Example) (map[string][]byte, error) {
	refs := map[string][]byte{}
	installed := physical(filepath.Join(home, "repo/tools"))
	for _, x := range cases {
		for _, name := range x.Files {
			if name == "image" || name == "record" || name == "forward" || refs[name] != nil {
				continue
			}
			if !filepath.IsLocal(name) || filepath.Clean(name) != name {
				return nil, errors.New("原图路径无效")
			}
			rel := filepath.Join(t.Name, "assets", name)
			data, err := readRegular(filepath.Join(installed, rel), false)
			if err != nil {
				return nil, err
			}
			if _, err = jpeg.Decode(bytes.NewReader(data)); err != nil {
				return nil, fmt.Errorf("原图 %s 无法解码：%w", name, err)
			}
			refs[name] = data
			if t.rootDir() != installed {
				dir, err := ensureDir(t.rootDir(), filepath.Dir(rel))
				if err != nil {
					return nil, err
				}
				f, err := os.OpenFile(filepath.Join(dir, filepath.Base(name)), os.O_WRONLY|os.O_CREATE|os.O_EXCL|noLinks, 0600)
				if err != nil {
					return nil, err
				}
				_, err = f.Write(data)
				if err = errors.Join(err, f.Close()); err != nil {
					return nil, err
				}
			}
		}
	}
	return refs, nil
}

// 走聊天调用入口，只收集本批的输出，不使用聊天身份、真实附件或持久数据。
func (j *job) runExamples(ctx context.Context, t Tool) (string, error) {
	cases := j.Dev.Examples
	timeout := j.jobs.settings(j.Group).Timeout
	current := func() Policy { return j.jobs.settings(j.Group).Policy }
	refs, err := t.originals(j.jobs.home, cases)
	if err != nil {
		return "", err
	}
	dataHome, err := os.MkdirTemp("", "soyo-data-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dataHome)
	var results []string
	for i, x := range cases {
		var ref bytes.Buffer
		if x.Image {
			if !t.has("image") {
				return "", errors.New("图片样例要求工具声明 image 权限")
			}
			if err = jpeg.Encode(&ref, image.NewGray(image.Rect(0, 0, 64, 64)), nil); err != nil {
				return "", err
			}
		}
		run := Invocation{Home: j.jobs.home, Policy: current, Owner: true, trialDir: dataHome, Image: ref.Bytes(), Timeout: timeout}
		result, err := t.Run(ctx, x.Input, run)
		if err != nil {
			return "", fmt.Errorf("样例 %d 未能执行：%w", i+1, err)
		}
		if x.Frames {
			if len(result.Frames) == 0 {
				return "", errors.New("未收到视频帧，无法核对")
			}
			for _, frame := range result.Frames {
				if _, err = jpeg.Decode(bytes.NewReader(frame)); err != nil {
					return "", fmt.Errorf("视频帧无法解码：%w", err)
				}
			}
		}
		text, got := result.Text, result.Files
		if result.Forward != nil {
			got = []File{{Kind: "forward"}}
		}
		for _, part := range x.Want {
			if !strings.Contains(text, part) {
				return "", mismatch{fmt.Errorf("%s 结果缺少 %q", x.Input, part), text}
			}
		}
		if len(got) != len(x.Files) {
			return "", mismatch{error: fmt.Errorf("%s 收到 %d 个附件，应有 %d 个", x.Input, len(got), len(x.Files))}
		}
		for i, name := range x.Files {
			file := got[i]
			mime, _, _ := strings.Cut(http.DetectContentType(file.Data), "/")
			if name == file.Kind && (name == "forward" || name == "image" && mime == "image" || name == "record" && mime == "audio") {
				continue
			}
			if file.Kind != "image" || refs[name] == nil || !bytes.Equal(file.Data, refs[name]) {
				return "", mismatch{error: fmt.Errorf("%s 第 %d 个附件与 %s 不符", x.Input, i+1, name)}
			}
		}
		results = append(results, fmt.Sprintf("%s → %s（核对附件 %d 个、画面 %d 张）", x.Input, text, len(got), len(result.Frames)))
	}
	return strings.Join(results, "\n"), nil
}

func (j *job) examples(name string, supplied []Example, check bool) (Tool, []Example, error) {
	tool, err := j.jobs.settings(j.Group).checkInstalled(j.jobs.home, name)
	if err != nil {
		return tool, nil, err
	}
	if check && tool.Audience != "everyone" {
		return tool, nil, errors.New("只能复现已安装的公开工具")
	}
	cases, err := loadExamples(j.jobs.home, name, supplied)
	if err != nil {
		return tool, nil, err
	}
	// 补话沿用旧编号。按本轮开工时间比较，只有后来成功的安装才能替代暂缓要求。
	history := len(cases) == 0 && tool.Name != "" && !tool.restricted()
	if check || history {
		var installed, held time.Time
		for _, prior := range j.jobs.listJobs() {
			d := prior.Dev
			if d == nil || d.Tool != name {
				continue
			}
			prior.mu.Lock()
			if !prior.run.Over() || prior.Status == "进行中" {
				prior.mu.Unlock()
				return tool, nil, ErrActive
			}
			if (d.Hold || d.Commit != d.Installed) && prior.Started.After(held) {
				held = prior.Started
			}
			if prior.Status == "完成" && d.Installed != "" && prior.Started.After(installed) {
				installed = prior.Started
				if history {
					cases = d.Examples
				}
			}
			prior.mu.Unlock()
		}
		if check && held.After(installed) {
			return tool, nil, ErrActive
		}
	}
	if len(cases) < 2 {
		return tool, nil, errors.New("请给出原例和相邻用法，分别填 input 和 want")
	}
	return tool, cases, nil
}
