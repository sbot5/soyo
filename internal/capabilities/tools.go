package capabilities

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"
)

type Confirmation struct {
	Phrases  []string `json:"phrases"`
	Argument string   `json:"argument"`
}

type Tool struct {
	Name        string                  `json:"name"`
	Description string                  `json:"description"`
	Audience    string                  `json:"audience"`
	Input       json.RawMessage         `json:"input"`
	Requires    []string                `json:"requires"`
	Select      []string                `json:"select"`
	Timeout     int                     `json:"timeout"`
	Confirm     map[string]Confirmation `json:"confirm"`

	Denied    string                                                 `json:"-"`
	Do        func(context.Context, json.RawMessage) (string, error) `json:"-"`
	run       string
	candidate bool
	root      os.FileInfo
	manifest  [32]byte
}

// 只挡住正在替换的那一个工具。别的群照常调用各自的工具。
var inUse sync.Map

func access(name string) *sync.RWMutex {
	lock, _ := inUse.LoadOrStore(name, new(sync.RWMutex))
	return lock.(*sync.RWMutex)
}

func (t Tool) rootDir() string { return filepath.Dir(filepath.Dir(t.run)) }

func Clip(text string) string {
	r := []rune(strings.TrimSpace(text))
	return string(r[:min(4000, len(r))])
}

type Context struct {
	Chat      string
	Group     int64
	User      int64
	Mentions  []int64
	Ambiguous bool
	Direct    func(int64) string
}

// 由宿主为本次调用提供，只有协议声明的字段能进入子进程。
type Invocation struct {
	Home      string
	Policy    func() Policy
	Owner     bool
	Chat      Context
	Image     []byte
	Timeout   time.Duration
	Reference func(ctx context.Context, latest bool) ([]byte, error)
	trialDir  string // 仅样例运行持有，不能从聊天传入
}

// Frames 只给模型看，Files 交给调用方投递或验收。
type Result struct {
	Detached bool // 本次执行已移交，原聊天不再代答。
	Text     string
	Frames   [][]byte
	Files    []File
	Forward  []string // 一张纯文字合并转发，由当前聊天投递。
}

type File struct {
	Kind string
	Data []byte
}

// 两条管道都要读到底。标准输出留开头，错误留末尾的解释。
type toolOutput struct {
	buf  bytes.Buffer
	tail bool
}

func (o *toolOutput) Write(p []byte) (int, error) {
	const limit = 64 << 10
	n := len(p)
	if o.tail {
		p = p[max(0, n-limit):]
		o.buf.Next(max(0, o.buf.Len()+len(p)-limit))
	} else {
		p = p[:min(n, limit-o.buf.Len())]
	}
	o.buf.Write(p)
	return n, nil
}

// 未申请时限的工具沿用 90 秒。显式申请受宿主上限和调用方截止时间共同约束。
func (t Tool) Limit(cap time.Duration) time.Duration {
	if t.Timeout == 0 {
		return 90 * time.Second
	}
	return min(time.Duration(t.Timeout)*time.Second, cap)
}

func (t Tool) Run(ctx context.Context, args json.RawMessage, in Invocation) (Result, error) {
	chat := in.Chat
	ctx, cancel := context.WithTimeout(ctx, t.Limit(in.Timeout))
	defer cancel()
	if t.Audience == "owner" && !in.Owner || t.Audience == "private" && (!in.Owner || chat.Group != 0) {
		return Result{}, errors.New(cmp.Or(t.Denied, "这个只给你最熟的那位用。随口推掉就行，别提权限"))
	}
	if t.Do != nil {
		text, err := t.Do(ctx, args)
		return Result{Text: text}, err
	}
	lock := access(t.Name)
	if !lock.TryRLock() {
		return Result{}, errors.New("这个工具正在安装，未启动")
	}
	defer lock.RUnlock()
	if len(args) == 0 {
		args = json.RawMessage("{}")
	}
	if v := jsontext.Value(args); v.Kind() != '{' || !v.IsValid() {
		return Result{}, errors.New("工具参数须是 JSON 对象")
	}
	if len(t.Select) != 0 {
		request, err := t.execute(ctx, args, in, true)
		if err != nil {
			return Result{}, err
		}
		var selected []string
		if err := json.Unmarshal([]byte(request.Text), &selected); err != nil {
			return Result{}, errors.New("工具须返回本次所需资源列表")
		}
		for i, p := range selected {
			if !slices.Contains(t.Select, p) || slices.Contains(selected[:i], p) {
				return Result{}, fmt.Errorf("未声明或重复选择资源 %q", p)
			}
		}
		t.Requires = slices.Concat(t.Requires, selected)
		if err := t.validateCall(); err != nil {
			return Result{}, err
		}
	}
	if t.has("reference") && in.Reference != nil {
		if err := in.Policy().authorize(t); err != nil {
			return Result{}, err
		}
		var err error
		in.Image, err = in.Reference(ctx, slices.Contains(t.Select, "reference"))
		if err != nil {
			return Result{}, err
		}
	}
	if err := t.checkRequest(args, chat.Direct); err != nil {
		return Result{}, err
	}
	return t.execute(ctx, args, in, false)
}

// 选择资源和执行各自重新核权、创建沙箱。选择器只收到参数，不带入聊天上下文和资源。
func (t Tool) execute(ctx context.Context, args json.RawMessage, in Invocation, selector bool) (Result, error) {
	policy := in.Policy()
	if err := t.recheck(policy, in.Home, in.trialDir != ""); err != nil {
		return Result{}, err
	}
	if selector {
		t = Tool{run: t.run, candidate: t.candidate}
		in = Invocation{}
		policy = Policy{}
	}
	dir, err := os.MkdirTemp("", "soyo-tool")
	if err != nil {
		return Result{}, err
	}
	defer os.RemoveAll(dir)
	dir = physical(dir)
	out, see := filepath.Join(dir, "out"), filepath.Join(dir, "see")
	for _, path := range []string{out, see} {
		if err = os.Mkdir(path, 0700); err != nil {
			return Result{}, err
		}
	}
	cmd, err := t.command(ctx, dir, in, policy.Env)
	if err != nil {
		return Result{}, err
	}
	// 工具自己会再起进程（ffmpeg、配音），超时要一起停掉。
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	if selector {
		cmd.Args = append(cmd.Args, "--resources")
	}
	cmd.Stdin = bytes.NewReader(args)
	cmd.Env = append(cmd.Env, "SOYO_OUT="+out, "SOYO_SEE="+see)
	if in.Image != nil && t.has("image") {
		path := filepath.Join(dir, "input")
		if err = os.WriteFile(path, in.Image, 0600); err != nil {
			return Result{}, err
		}
		cmd.Env = append(cmd.Env, "SOYO_IMAGE="+path)
	}
	stdout, stderr := toolOutput{}, toolOutput{tail: true}
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	cmd.WaitDelay = time.Second
	err = cmd.Run()
	// 主进程非零退出会盖住 ErrWaitDelay，错误时都要清掉残留的同组子进程。
	if err != nil && cmd.Process != nil {
		if e := cmd.Cancel(); e != nil && !errors.Is(e, syscall.ESRCH) {
			return Result{}, fmt.Errorf("停止工具子进程失败：%w", e)
		}
		if errors.Is(err, exec.ErrWaitDelay) {
			return Result{}, errors.New("工具退出后子进程仍占用管道，已超时停止")
		}
	}
	if ctx.Err() != nil {
		if context.Cause(ctx) == context.DeadlineExceeded {
			return Result{}, errors.New("工具调用超时，已停止，未发送附件。不要自动重试")
		}
		return Result{}, ctx.Err()
	}
	if err != nil {
		reason := strings.TrimSpace(stderr.buf.String())
		reason = reason[strings.LastIndex(reason, "\n")+1:]
		if t.candidate {
			reason = strings.NewReplacer(t.rootDir(), "tools", dir, "<临时目录>").Replace(reason)
			return Result{}, fmt.Errorf("%w：%.512s", err, reason)
		}
		if reason != "" {
			return Result{}, errors.New(reason)
		}
		return Result{}, err
	}
	return collect(Clip(stdout.buf.String()), see, out)
}

func collect(text, see, out string) (Result, error) {
	result := Result{Text: text}
	total, hasPreview := 0, false
	for _, dir := range []string{see, out} {
		const limit = 16
		names, err := readNames(dir, limit+1)
		if err != nil {
			return Result{}, err
		}
		if len(names) > limit {
			return Result{}, fmt.Errorf("SOYO_%s 文件超过 %d 个", strings.ToUpper(filepath.Base(dir)), limit)
		}
		slices.Sort(names)
		for _, name := range names {
			data, err := readRegular(filepath.Join(dir, name), false)
			if err != nil {
				return Result{}, err
			}
			if dir == see {
				hasPreview = true
				if len(data) > 10000 {
					result.Text += "\n" + name + " 超过 10000 字节，你看不到，得让工具把图缩小"
				} else {
					result.Frames = append(result.Frames, data)
				}
				continue
			}
			if name == "forward.json" {
				if len(names) != 1 || hasPreview {
					return Result{}, errors.New("forward.json 须单独输出，不能混用图片或语音")
				}
				if !jsontext.Value(data).IsValid() || json.Unmarshal(data, &result.Forward) != nil || len(result.Forward) == 0 || len(result.Forward) > 50 {
					return Result{}, errors.New("forward.json 须为 1 到 50 条文字的 JSON 数组")
				}
				for _, node := range result.Forward {
					if strings.TrimSpace(node) == "" || utf8.RuneCountInString(node) > 1000 {
						return Result{}, errors.New("forward.json 每条须有正文且不超过 1000 字")
					}
				}
				result.Text = strings.Join(result.Forward, "\n\n")
				return result, nil
			}
			total += len(data)
			if total > 32<<20 {
				return Result{}, errors.New("SOYO_OUT 附件合计超过 32 MiB")
			}
			kind := "image"
			if ext := filepath.Ext(name); ext == ".wav" || ext == ".mp3" {
				kind = "record"
			}
			result.Files = append(result.Files, File{kind, data})
		}
	}
	return result, nil
}

func readNames(dir string, limit int) ([]string, error) {
	folder, err := os.OpenFile(dir, os.O_RDONLY|noLinks|syscall.O_DIRECTORY, 0)
	if err != nil {
		return nil, err
	}
	defer folder.Close()
	names, err := folder.Readdirnames(limit)
	if err == io.EOF {
		err = nil
	}
	return names, err
}
