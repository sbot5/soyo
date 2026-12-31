package mind

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/sbot5/soyo/internal/infra"
	"github.com/sbot5/soyo/internal/memory"
)

// 她改自己的核心代码：Neon 只读代码出方案，本人点头，Codex 在另一份工作区里照着改，
// 检查、编译、试跑通过后，只有本人私聊确认的版本才交给 run.sh。

const planner = `你在给 soyo 的 Go 核心出修改方案，照做的是另一个程序员。你只读代码，不改。
先读 VISION.md 和 CLAUDE.md，守里面的规矩，再读要动的代码。
开头用两三句大白话，告诉不看代码的人改完有什么不一样、有什么风险。
从本人要的效果和原始例子出发，跟着实际调用找到该改的地方。写清文件、函数、最小完整改法、怎么从入口验收和大致行数。照做的人看不见聊天。
不确定的地方说明怎样用小实验判断。只有影响结果的取舍才留给本人。
在 tools/ 下加个工具就能办的，直接说不用改核心，别硬写方案。`

const builder = `照给你的方案改 soyo 的 Go 核心，代码就在当前目录，这是单独的一份工作区。
先读 VISION.md 和 CLAUDE.md。对照源码和验收目标做最小完整改动，交付前逐处检查本次编辑。方案与源码有出入时说明取舍。
只编辑源文件，不运行候选代码，不碰 Git。提交、检查与试跑由程序在你交付后处理。
最后一条消息用中文简述改了什么、哪里没把握，末行单独写一句英文提交标题，格式「feat: what changed」或「fix: what changed」。`

// release 是换版的凭据，放在程序旁的 release.json，换版前后的两个程序靠它接上话。
type release struct {
	Group        int64  // 在哪个聊天里说的，换完在那里报
	From, To     string // main 从哪个提交到哪个提交
	Binary       string // 试跑过的文件指纹
	Hold         bool   // 先别推 GitHub
	Told, Merged bool
}

func fingerprint(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(data)), nil
}

func (r release) save(dir string) error {
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	file := filepath.Join(dir, "release.json")
	if err = os.WriteFile(file+".tmp", data, 0600); err != nil {
		return err
	}
	return os.Rename(file+".tmp", file)
}

func (c *Chat) upgrade(o order) (string, error) {
	if c.Planner != "gemini-4-neon-xhigh" || c.codingModel() == "" {
		return "", errors.New("要 Neon xhigh 出方案、Codex 动手，config.json 里的 planner 或 worker 不对")
	}
	if os.Getenv("SOYO_RUN") == "" {
		return "", errors.New("你不是用 bin/run.sh 启动的，换不了版")
	}
	if o.ID == 0 && strings.TrimSpace(o.Task) == "" {
		return "", errors.New("没说要改什么")
	}
	if o.ID != 0 && (o.ID < 1 || o.ID > len(c.jobs) || !c.jobs[o.ID-1].over() || c.jobs[o.ID-1].plan == "") {
		return "", fmt.Errorf("%d 号活没有等着点头的方案。还在写就等它来报，要接着改就用 work 补话", o.ID)
	}
	// 拿到名额才把方案切成开发，否则下一次补话仍交给规划模型。
	if err := c.reserveCore(); err != nil {
		return "", err
	}
	if o.ID == 0 {
		first, _, _ := strings.Cut(o.Task, "\n")
		j := &job{core: true, first: "改自己：" + first}
		j.do = c.plan(j, o)
		return c.assign(j, o.Task), nil
	}
	j := c.jobs[o.ID-1]
	ask := j.plan + o.Task
	c.build(j, o.Hold)
	return c.assign(j, ask), nil
}

// plan 让 Neon 出方案，等本人点头。一开始就说了直接做的，接着就动手。
func (c *Chat) plan(j *job, o order) func(context.Context, []infra.Block) error {
	return func(ctx context.Context, blocks []infra.Block) error {
		if err := c.open(ctx, j, c.Planner, infra.Plan, "repo", planner); err != nil {
			return err
		}
		if err := c.speak(ctx, j, blocks); err != nil {
			return err
		}
		j.plan = j.words
		if !o.Go {
			return nil
		}
		ask := []infra.Block{{Type: "text", Text: j.plan}}
		c.build(j, o.Hold)
		return j.do(ctx, ask)
	}
}

// 出方案前就占住名额，自动开发一直持有到试跑结束。本人只问方案则在方案写完时释放。
var building sync.Mutex
var switching sync.Mutex // 退版可以等一次合并完成，不能等整轮模型开发

func (c *Chat) reserveCore() (err error) {
	if !building.TryLock() {
		return errors.New("正在准备另一处核心改动")
	}
	defer func() {
		if err != nil {
			building.Unlock()
		}
	}()
	for _, name := range []string{"candidate", "next"} {
		if _, e := os.Lstat(filepath.Join(c.Home, "bin", name)); e == nil {
			return errors.New("已有候选版在等确认或切换")
		} else if !os.IsNotExist(e) {
			return e
		}
	}
	old, e := last(c.Home)
	if e != nil && !os.IsNotExist(e) {
		return e
	}
	if e == nil && !old.Merged {
		return errors.New("上次换的新版还没站稳")
	}
	return nil
}

// build 让 j 换成动手的：第一次开一份干净的工作区，以后补话接着改，每次改完都重新验收。
func (c *Chat) build(j *job, hold bool) {
	j.session, j.plan = "", ""
	r := release{Group: c.Group, Hold: hold}
	var room string
	j.do = func(ctx context.Context, blocks []infra.Block) (err error) {
		if j.session == "" {
			if r.From, err = c.git(ctx, "rev-parse", "HEAD"); err != nil {
				return err
			}
			// 失败和未提交的现场留给原任务续做，下一次独立开发不复用目录或分支。
			if room, err = os.MkdirTemp(c.Home, "upgrade-"); err != nil {
				return err
			}
			if _, err = c.git(ctx, "worktree", "add", "-b", filepath.Base(room), room, r.From); err != nil {
				return err
			}
		}
		if err = c.open(ctx, j, c.codingModel(), infra.Core, filepath.Base(room), builder); err != nil {
			return err
		}
		if err = c.speak(ctx, j, blocks); err != nil {
			return err
		}
		title := strings.TrimSpace(j.words)
		title = strings.TrimSpace(title[strings.LastIndex(title, "\n")+1:])
		if !strings.HasPrefix(title, "feat: ") && !strings.HasPrefix(title, "fix: ") {
			return errors.New("缺少核心改动的提交标题")
		}
		if _, err = output(ctx, room, "git", "add", "-A"); err != nil {
			return err
		}
		if _, err = output(ctx, room, "git", "commit", "-m", title); err != nil {
			return err
		}
		j.step.Store("检查、编译、试跑")
		if r.To, err = output(ctx, room, "git", "rev-parse", "HEAD"); err != nil {
			return err
		}
		if dirty, err := output(ctx, room, "git", "status", "--porcelain"); err != nil || dirty != "" || r.To == r.From {
			return fmt.Errorf("改完没提交好 %s %v", dirty, err)
		}
		summary, err := output(ctx, room, "git", "diff", "--stat", r.From, r.To)
		if err != nil {
			return err
		}
		bin := filepath.Join(c.Home, "bin")
		version, err := os.MkdirTemp(bin, "version-")
		if err != nil {
			return err
		}
		program := filepath.Join(version, "soyo")
		if err = c.try(ctx, room, program); err != nil {
			return errors.Join(err, os.RemoveAll(version))
		}
		if r.Binary, err = fingerprint(program); err != nil {
			return err
		}
		if err = r.save(version); err != nil {
			return err
		}
		if err = os.Symlink(filepath.Base(version), filepath.Join(bin, "candidate")); err != nil {
			return err
		}
		push := "站稳后合并并推送。"
		if r.Hold {
			push = "站稳后只在本机合并。"
		}
		j.candidate = fmt.Sprintf("核心候选版 %.12s 已通过检查、编译和试跑，尚未上线。\n%s\n%s\n%s\n上线 /deploy %.12s\n放弃 /discard %.12s", r.To, strings.TrimSpace(j.words), summary, push, r.To, r.To)
		return nil
	}
}

// decide 的入口只接本人在 QQ 私聊直接发的文字。候选文件跨重启保留，run.sh 看不见它。
func (c *Chat) decide(ctx context.Context, id string, deploy bool) (string, error) {
	if !building.TryLock() {
		return "还在检查候选版", nil
	}
	defer building.Unlock()
	switching.Lock()
	defer switching.Unlock()
	bin := filepath.Join(c.Home, "bin")
	candidate := filepath.Join(bin, "candidate")
	data, err := os.ReadFile(filepath.Join(candidate, "release.json"))
	if os.IsNotExist(err) {
		return "没有待确认的候选版", nil
	}
	if err != nil {
		return "", err
	}
	var r release
	if err = json.Unmarshal(data, &r); err != nil {
		return "", err
	}
	if len(id) != 12 || !strings.HasPrefix(r.To, id) {
		return fmt.Sprintf("版本号不符，当前候选版 %.12s", r.To), nil
	}
	if !deploy {
		return "已放弃候选版 " + id, os.Remove(candidate)
	}
	head, err := c.git(ctx, "rev-parse", "HEAD")
	if err != nil {
		return "", err
	}
	if head != r.From {
		return "当前代码已变化，请放弃旧候选版后重新试跑", nil
	}
	hash, err := fingerprint(filepath.Join(candidate, "soyo"))
	if err != nil {
		return "", err
	}
	if hash != r.Binary {
		return "候选文件已变化，不能上线。请放弃后重新试跑", nil
	}
	if err = os.Rename(candidate, filepath.Join(bin, "next")); err != nil {
		return "", err
	}
	go c.leave()
	return "已确认 " + id + "，等手上的活结束后切换", nil
}

// Calm 是连着闲多久才算手上没活。
var Calm = 5 * time.Second

// leave 等手上没活了就退出，剩下的交给 run.sh。
func (c *Chat) leave() {
	for quiet := time.Now(); time.Since(quiet) < Calm; time.Sleep(Calm / 10) {
		if c.Agents.Busy.Load() > 0 {
			quiet = time.Now()
		}
	}
	os.Exit(0)
}

// back 退回上一版。本人发 /back 就走这里，不经过模型，也不等手上的活。
func (c *Chat) back() string {
	switching.Lock()
	defer switching.Unlock()
	bin := filepath.Join(c.Home, "bin")
	if _, err := os.Lstat(filepath.Join(bin, "next")); !os.IsNotExist(err) {
		return "（正在切换，暂时不能退版）"
	}
	previous := filepath.Join(bin, "last")
	if _, err := os.Readlink(previous); err != nil {
		return "（没有能退的上一版）"
	}
	r, err := last(c.Home)
	if err == nil {
		err = os.Rename(previous, filepath.Join(bin, "current"))
	}
	if err != nil {
		return "（没有能退的上一版）"
	}
	// 这句不经过模型，记一笔她才知道自己退了
	err = c.record(memory.Line{User: -1, Name: "后台", Text: "对方让你退回上一版，上次改核心的那处已经撤掉了"})
	if r.Merged {
		_, e := c.git(context.Background(), "revert", "--no-edit", r.From+".."+r.To)
		if e == nil && !r.Hold {
			_, e = c.git(context.Background(), "push")
		}
		err = errors.Join(err, e)
	}
	time.AfterFunc(time.Second, func() { os.Exit(0) })
	if err != nil {
		return "（退回上一版，几秒后回来。代码没撤干净：" + err.Error() + "）"
	}
	return "（退回上一版，几秒后回来）"
}

func last(home string) (r release, err error) {
	data, err := os.ReadFile(filepath.Join(home, "bin/current/release.json"))
	if err != nil {
		return r, err
	}
	return r, json.Unmarshal(data, &r)
}

// Stable 是新版要连着跑多久才算站稳，和 run.sh 里的一样。
var Stable = 10 * time.Minute

// settle 换版以后收尾：站稳了就合进 main、推 GitHub；被 run.sh 换回来了，就说清楚为什么。
func (c *Chat) settle() error {
	if c.Group == 0 {
		whyFile := filepath.Join(c.Home, "bin/why")
		if why, e := os.ReadFile(whyFile); e == nil {
			c.in.Text(-1, "后台", "新版没站稳，已经换回上一版。改动保留在独立分支。原因："+string(why))
			if err := os.Remove(whyFile); err != nil {
				return err
			}
		} else if !os.IsNotExist(e) {
			return e
		}
		// run.sh 看到它才算新版起来了
		if err := os.WriteFile(filepath.Join(c.Home, "bin/ready"), nil, 0600); err != nil {
			return err
		}
	}
	r, err := last(c.Home)
	if os.IsNotExist(err) || err == nil && (r.Merged || r.Group != c.Group) {
		return nil
	}
	if err != nil {
		return err
	}
	if !r.Told {
		c.in.Text(-1, "后台", "新版换上了，现在跑的就是它")
		r.Told = true
		if err = r.save(filepath.Join(c.Home, "bin/current")); err != nil {
			return err
		}
	}
	time.AfterFunc(Stable, func() {
		switching.Lock()
		defer switching.Unlock()
		active, err := last(c.Home)
		if os.IsNotExist(err) || err == nil && active.To != r.To {
			return
		} // 已退版
		if err == nil {
			_, err = c.git(context.Background(), "merge", "--ff-only", r.To)
		}
		if err == nil {
			r.Merged = true
			err = r.save(filepath.Join(c.Home, "bin/current"))
		}
		if err == nil && !r.Hold {
			_, err = c.git(context.Background(), "push")
		}
		if err != nil {
			log.Print(err)
			c.in.Text(-1, "后台", "新版站稳了，但代码没合进 main 或者没推上去："+err.Error())
		}
	})
	return nil
}

func (c *Chat) git(ctx context.Context, args ...string) (string, error) {
	return output(ctx, filepath.Join(c.Home, "repo"), "git", args...)
}

// output 在 dir 里跑一条命令，失败了把它最后说的几行带出来。
func output(ctx context.Context, dir, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	if name == "git" && args[0] != "push" {
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	}
	return commandOutput(cmd)
}

func commandOutput(cmd *exec.Cmd) (string, error) {
	cmd.WaitDelay = time.Second
	data, err := cmd.CombinedOutput()
	text := strings.TrimSpace(string(data))
	if err != nil {
		lines := strings.Split(text, "\n")
		err = fmt.Errorf("%s：%v\n%s", filepath.Base(cmd.Path), err, strings.Join(lines[max(0, len(lines)-15):], "\n"))
	}
	return text, err
}
