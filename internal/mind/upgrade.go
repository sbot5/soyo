package mind

import (
	"context"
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
// 程序检查、编译、试跑，scripts/run.sh 换上新版。新版站稳了才合进 main，没站稳就换回上一版。

const planner = `你在给 soyo 的 Go 核心出修改方案，照做的是另一个程序员。你只读代码，不改。
先读 VISION.md 和 CLAUDE.md，守里面的规矩，再读要动的代码。
开头用两三句大白话，告诉不看代码的人改完有什么不一样、有什么风险。
然后写方案：改哪几个文件，每处怎么改，测试加哪一条，大约增减多少行。照做的人看不见聊天，路径和函数名写全。
只做要求里的，只管最常见的那条路。正式代码超过五十行就砍，先给最省的那版，砍掉了什么、会露出什么，列在最后让对方挑。
在 tools/ 下加个工具就能办的，直接说不用改核心，别硬写方案。`

const builder = `照给你的方案改 soyo 的 Go 核心，代码就在当前目录，这是单独的一份工作区。
守 CLAUDE.md 的规矩，方案以外的不动。方案和代码对不上的地方，挑最小的改法，在结果里说一句。
改完跑 scripts/check.sh，通过后用英文提交，格式「feat: what changed」。不推送，不碰别的分支。
结果写几句大白话：改了什么，跑过什么，哪里没把握。`

// release 是换版的凭据，放在 bin/release.json，换版前后的两个程序靠它接上话。
type release struct {
	Group        int64  // 在哪个聊天里说的，换完在那里报
	From, To     string // main 从哪个提交到哪个提交
	Hold         bool   // 先别推 GitHub
	Told, Merged bool
}

func (r release) save(home string) error {
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(home, "bin/release.json"), data, 0600)
}

func (c *Chat) upgrade(o order) (string, error) {
	if c.Planner != "gemini-4-neon-xhigh" || !strings.HasPrefix(c.Worker, "gpt-") {
		return "", errors.New("要 Neon xhigh 出方案、Codex 动手，config.json 里的 planner 或 worker 不对")
	}
	if os.Getenv("SOYO_RUN") == "" {
		return "", errors.New("你不是用 bin/run.sh 启动的，换不了版")
	}
	if o.ID == 0 {
		if strings.TrimSpace(o.Task) == "" {
			return "", errors.New("没说要改什么")
		}
		first, _, _ := strings.Cut(o.Task, "\n")
		j := &job{first: "改自己：" + first}
		j.do = c.plan(j, o)
		return c.assign(j, o.Task), nil
	}
	if o.ID < 1 || o.ID > len(c.jobs) || !c.jobs[o.ID-1].over() || c.jobs[o.ID-1].plan == "" {
		return "", fmt.Errorf("%d 号活没有等着点头的方案。还在写就等它来报，要接着改就用 work 补话", o.ID)
	}
	j := c.jobs[o.ID-1]
	ask := j.plan + o.Task
	c.build(j, o.Hold)
	return c.assign(j, ask), nil
}

// plan 让 Neon 出方案，等本人点头。一开始就说了直接做的，接着就动手。
func (c *Chat) plan(j *job, o order) func(context.Context, []infra.Block) error {
	return func(ctx context.Context, blocks []infra.Block) error {
		if j.session == "" {
			if _, err := c.git(ctx, "pull", "--ff-only"); err != nil {
				return err
			}
		}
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

// 工作区只有一份，一次只改一处。
var building sync.Mutex

// build 让 j 换成动手的：第一次开一份干净的工作区，以后补话接着改，每次改完都重新验收。
func (c *Chat) build(j *job, hold bool) {
	j.session, j.plan = "", ""
	r := release{Group: c.Group, Hold: hold}
	room := filepath.Join(c.Home, "upgrade")
	j.do = func(ctx context.Context, blocks []infra.Block) (err error) {
		if !building.TryLock() {
			return errors.New("正在改另一处，等那处换上了再来")
		}
		defer building.Unlock()
		if j.session == "" {
			if old, e := last(c.Home); e == nil && !old.Merged {
				return errors.New("上次换的新版还没站稳，过十分钟再来")
			}
			if _, err = c.git(ctx, "pull", "--ff-only"); err != nil {
				return err
			}
			if r.From, err = c.git(ctx, "rev-parse", "HEAD"); err != nil {
				return err
			}
			if _, e := os.Stat(room); e == nil {
				if _, err = c.git(ctx, "worktree", "remove", "--force", room); err != nil {
					return err
				}
			}
			if _, err = c.git(ctx, "worktree", "add", "--force", "-B", "upgrade", room, "main"); err != nil {
				return err
			}
		}
		model, _, _ := strings.Cut(c.Worker, "[")
		if err = c.open(ctx, j, model+"[high]", infra.Work, "upgrade", builder); err != nil {
			return err
		}
		if err = c.speak(ctx, j, blocks); err != nil {
			return err
		}
		j.step.Store("检查、编译、试跑")
		if r.To, err = output(ctx, room, "git", "rev-parse", "HEAD"); err != nil {
			return err
		}
		if dirty, err := output(ctx, room, "git", "status", "--porcelain"); err != nil || dirty != "" || r.To == r.From {
			return fmt.Errorf("改完没提交好 %s %v", dirty, err)
		}
		if err = c.try(ctx, room); err != nil {
			return err
		}
		if err = r.save(c.Home); err != nil {
			return err
		}
		j.said <- j.words + "检查和试跑都过了，手上没活的时候自动换上新版，中间断几秒"
		go c.leave()
		return nil
	}
}

// try 过一遍仓库的检查，编译到 bin/next，再让新程序在一间空屋子里真说一句话。
func (c *Chat) try(ctx context.Context, room string) error {
	next := filepath.Join(c.Home, "bin/next.new")
	if _, err := output(ctx, room, "scripts/check.sh"); err != nil {
		return err
	}
	if _, err := output(ctx, room, "go", "build", "-o", next, "./cmd/soyo"); err != nil {
		return err
	}
	home, err := os.MkdirTemp("", "soyo-try")
	if err != nil {
		return err
	}
	defer os.RemoveAll(home)
	for _, name := range []string{"config.json", "mind", "acp", "codex"} {
		if err = os.Symlink(filepath.Join(c.Home, name), filepath.Join(home, name)); err != nil {
			return err
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, next, "talk")
	cmd.Env, cmd.Stdin = append(os.Environ(), "SOYO_HOME="+home), strings.NewReader("在吗\n")
	said, err := cmd.Output()
	if err != nil || len(strings.TrimSpace(string(said))) == 0 || strings.Contains(string(said), lost) {
		return fmt.Errorf("新版试跑没说出话：%s %v", said, err)
	}
	return os.Rename(next, filepath.Join(c.Home, "bin/next"))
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
	bin := filepath.Join(c.Home, "bin")
	r, err := last(c.Home)
	if err == nil {
		err = os.Rename(filepath.Join(bin, "last"), filepath.Join(bin, "next"))
	}
	if err != nil {
		return "（没有能退的上一版）"
	}
	// 这句不经过模型，记一笔她才知道自己退了
	err = errors.Join(os.Remove(filepath.Join(bin, "release.json")), c.record(memory.Line{User: -1, Name: "后台", Text: "对方让你退回上一版，上次改核心的那处已经撤掉了"}))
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
	data, err := os.ReadFile(filepath.Join(home, "bin/release.json"))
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
	file := filepath.Join(c.Home, "bin/why")
	if why, err := os.ReadFile(file); err == nil {
		c.in.Text(-1, "后台", "新版没站稳，已经换回上一版。代码还在 upgrade 分支，没进 main。原因："+string(why))
		return errors.Join(os.Remove(file), os.Remove(filepath.Join(c.Home, "bin/release.json")))
	}
	if !r.Told {
		c.in.Text(-1, "后台", "新版换上了，现在跑的就是它")
		r.Told = true
		if err = r.save(c.Home); err != nil {
			return err
		}
	}
	time.AfterFunc(Stable, func() {
		_, err := c.git(context.Background(), "merge", "--no-edit", r.To)
		if err == nil {
			r.Merged = true
			err = r.save(c.Home)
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
	cmd.Dir, cmd.WaitDelay = dir, time.Second
	data, err := cmd.CombinedOutput()
	text := strings.TrimSpace(string(data))
	if err != nil {
		lines := strings.Split(text, "\n")
		err = fmt.Errorf("%s %s：%v\n%s", name, strings.Join(args, " "), err, strings.Join(lines[max(0, len(lines)-15):], "\n"))
	}
	return text, err
}
