package capabilities

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/sbot5/soyo/internal/infra"
)

// 她改自己的核心代码：Neon 只读代码出方案，本人点头，Codex 在另一份工作区里照着改，
// 检查、编译、试跑通过后，只有本人私聊确认的版本才交给 run.sh。

const PlannerModel = "gemini-4-neon-xhigh"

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
	return saveJSON(filepath.Join(dir, "release.json"), r)
}

// 只在当前进程持有编辑现场。重启后只有已存档的方案能继续。
type coreWork struct {
	planning, auto, fromLife bool
	room, base               string
}

type Upgrade struct {
	FromLife bool `json:"-"`
	ID       int
	Task     string
	Go       bool
	Hold     *bool
}

func (s *Jobs) Upgrade(group int64, o Upgrade) (string, error) {
	if os.Getenv("SOYO_RUN") == "" {
		return "", errors.New("你不是用 bin/run.sh 启动的，换不了版")
	}
	var j *job
	if o.ID == 0 {
		if strings.TrimSpace(o.Task) == "" {
			return "", errors.New("没说要改什么")
		}
		first, _, _ := strings.Cut(o.Task, "\n")
		j = s.newJob(ticket{Group: group, Core: true, First: "改自己：" + first})
		if codingModel(j.Worker) == "" {
			return "", errors.New("核心开发需要把 worker 配成 Codex")
		}
	} else {
		var err error
		j, err = s.job(group, o.ID)
		if err != nil {
			return "", err
		}
		j.mu.Lock()
		defer j.mu.Unlock()
		if !j.Core || !j.run.Over() || j.Plan == "" {
			return "", fmt.Errorf("%d 号活没有等着点头的方案。还在写就等它来报，要接着改就用 work 补话", o.ID)
		}
	}
	// 拿到名额才把方案切成开发，否则下一次补话仍交给规划模型。
	if err := j.jobs.reserveCore(); err != nil {
		return "", err
	}
	if o.Hold != nil {
		j.Hold = *o.Hold
	}
	if o.ID == 0 {
		j.core = &coreWork{planning: true, auto: o.Go, fromLife: o.FromLife}
	} else {
		j.core.fromLife = false
		o.Task = j.Plan + o.Task
		j.approvePlan()
	}
	return j.assign(o.Task)
}

// plan 让 Neon 出方案，等本人点头。一开始就说了直接做的，接着就动手。
func (j *job) plan(ctx context.Context, task string) error {
	var spent *infra.ACP
	for {
		acp, model, err := j.jobs.agents.Route(ctx, PlannerModel, plannerProfile, "", spent)
		if err != nil {
			return err
		}
		if j.acp != acp || j.Session == "" {
			id, err := acp.Open(ctx, "", filepath.Join(j.jobs.home, "repo"), model, "", []byte(planner))
			if err != nil {
				return err
			}
			j.acp, j.Session = acp, id
			// 换号或重启后新开会话，不把原账号的会话号带过去。
			task = j.Task
			if j.Plan != "" {
				task = "上一版方案：\n" + j.Plan + "\n按历次要求修订，以最后补充为准：\n" + task
			}
		}
		err = j.speak(ctx, task)
		if _, ok := errors.AsType[infra.SwitchAGY](err); ok && !acp.Backup && j.run.words == "" {
			spent = acp
			continue
		}
		if err == nil {
			j.Plan = j.run.words
		}
		return err
	}
}

func (j *job) approvePlan() {
	j.Session, j.Plan = "", ""
	j.core.planning = false
}

// 出方案前就占住名额，自动开发一直持有到试跑结束。本人只问方案则在方案写完时释放。
func (s *Jobs) reserveCore() error {
	select {
	case s.building <- struct{}{}:
	default:
		return errors.New("正在准备另一处核心改动")
	}
	s.switching.Lock()
	defer s.switching.Unlock()
	pending, err := s.pendingCore()
	if pending || s.retiring {
		err = errors.New("已有候选版在等确认、切换或观察")
	}
	if err != nil {
		<-s.building
	}
	return err
}

func (s repository) pendingCore() (bool, error) {
	for _, name := range []string{"candidate", "next"} {
		if _, err := os.Lstat(filepath.Join(s.home, "bin", name)); err == nil {
			return true, nil
		} else if !os.IsNotExist(err) {
			return false, err
		}
	}
	r, err := s.readRelease("current")
	if os.IsNotExist(err) {
		return false, nil
	}
	return err == nil && !r.Merged, err
}

func (s *Jobs) releaseTools() {
	close(s.coreChanged)
	s.coreChanged = make(chan struct{})
}

// 规划和实施用不同的会话。补话复用本次工作树，每次改完重新试跑。
func (j *job) changeCore(ctx context.Context, task string) error {
	if j.core.planning {
		if err := j.plan(ctx, task); err != nil || !j.core.auto {
			return err
		}
		task = j.Plan
		j.approvePlan()
	}
	var err error
	d := j.core
	if d.room == "" {
		d.room, d.base, err = j.worktree(ctx)
		if err != nil {
			return err
		}
	}
	room := d.room
	r := release{From: d.base, Hold: j.Hold}
	if err = j.perform(ctx, coreProfile, filepath.Base(room), builder, task); err != nil {
		return err
	}
	title := strings.TrimSpace(j.run.words)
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
	j.run.step.Store("检查、编译、试跑")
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
	bin := filepath.Join(j.jobs.home, "bin")
	version, err := os.MkdirTemp(bin, "version-")
	if err != nil {
		return err
	}
	program := filepath.Join(version, "soyo")
	if err = tryCore(ctx, room, program); err != nil {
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
	j.candidate = []string{
		fmt.Sprintf("核心候选版 %.12s 已通过检查、编译和试跑，尚未上线。%s", r.To, push),
		strings.TrimSpace(j.run.words), summary,
		fmt.Sprintf("/deploy %.12s", r.To), fmt.Sprintf("/discard %.12s", r.To),
	}
	return nil
}

// Decide 的入口只接本人在 QQ 私聊直接发的文字。候选文件跨重启保留，run.sh 看不见它。
func (s *Jobs) Decide(ctx context.Context, id string, deploy bool) (string, error) {
	select {
	case s.building <- struct{}{}:
	default:
		return "还在检查候选版", nil
	}
	defer func() { <-s.building }()
	s.switching.Lock()
	defer s.switching.Unlock()
	if s.retiring {
		return "正在退版", nil
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	bin := filepath.Join(s.home, "bin")
	candidate := filepath.Join(bin, "candidate")
	r, err := s.readRelease("candidate")
	if os.IsNotExist(err) {
		return "没有待确认的候选版", nil
	}
	if err != nil {
		return "", err
	}
	if len(id) != 12 || !strings.HasPrefix(r.To, id) {
		return fmt.Sprintf("版本号不符，当前候选版 %.12s", r.To), nil
	}
	if !deploy {
		if err = os.Remove(candidate); err != nil {
			return "", err
		}
		s.releaseTools()
		return "已放弃候选版 " + id, nil
	}
	head, err := s.git(ctx, "rev-parse", "HEAD")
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
	go leave(s.agents)
	return "已确认 " + id + "，等手上的活结束后切换", nil
}

// Calm 是连着闲多久才算手上没活。
var Calm = 5 * time.Second

// leave 等手上没活了就退出，剩下的交给 run.sh。
func leave(agents *infra.Agents) {
	for quiet := time.Now(); time.Since(quiet) < Calm; time.Sleep(Calm / 10) {
		if agents.Busy.Load() > 0 {
			quiet = time.Now()
		}
	}
	os.Exit(0)
}

// Rollback 先切回程序。退版不等任务结束，旧程序按在途工具单的原凭据续装。
func (s *Jobs) Rollback(record func() error) string {
	s.switching.Lock()
	bin := filepath.Join(s.home, "bin")
	if _, err := os.Lstat(filepath.Join(bin, "next")); s.retiring || !os.IsNotExist(err) {
		s.switching.Unlock()
		return "（正在切换，暂时不能退版）"
	}
	r, err := s.readRelease("current")
	if err := s.restorePrevious(bin); err != nil {
		s.switching.Unlock()
		log.Printf("退版未切换：%v", err)
		return "（没有能退的上一版）"
	}
	s.retiring = true
	if s.cancelPublish != nil {
		s.cancelPublish()
	}
	s.switching.Unlock()
	recordErr := record()
	if err == nil && r.Merged {
		err = s.revert(r)
	}
	err = errors.Join(recordErr, err)
	time.AfterFunc(time.Second, func() { os.Exit(0) })
	if err != nil {
		log.Printf("退版收尾失败或结果未确认（%s..%s）：%v", r.From, r.To, err)
		return "（退回上一版，几秒后回来。收尾失败或结果未确认，详情见本机日志。）"
	}
	return "（退回上一版，几秒后回来）"
}

func (s repository) restorePrevious(bin string) error {
	last := filepath.Join(bin, "last")
	target, err := os.Readlink(last)
	if err != nil {
		return err
	}
	current, err := os.Readlink(filepath.Join(bin, "current"))
	if err != nil {
		return err
	}
	if target == current || !filepath.IsLocal(target) || target != filepath.Base(target) {
		return errors.New("上一版链接无效")
	}
	program := filepath.Join(last, "soyo")
	info, err := os.Stat(program)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Mode()&0111 == 0 {
		return errors.New("上一版不可执行")
	}
	if target != "." {
		r, err := s.readRelease("last")
		if err != nil {
			return err
		}
		hash, err := fingerprint(program)
		if err != nil {
			return err
		}
		if hash != r.Binary {
			return errors.New("上一版文件已变化")
		}
	}
	return os.Rename(last, filepath.Join(bin, "current"))
}

// 收到中断的核心推送可很快交还仓库。工具续装需要保留原基准，不能并发 revert。
func (s *Jobs) revert(r release) error {
	select {
	case s.building <- struct{}{}:
		defer func() { <-s.building }()
	case <-time.After(200 * time.Millisecond):
		return errors.New("安装仓占用中，未撤销代码，请核对本地和远端")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	head, err := s.cleanMain(ctx)
	if err != nil {
		return err
	}
	// 同一工作树经补话或放弃候选后可能累积多个提交，只撤掉本次上线的区间。
	if _, err = s.git(ctx, "merge-base", "--is-ancestor", r.From, r.To); err != nil {
		return err
	}
	if _, err = s.git(ctx, "merge-base", "--is-ancestor", r.To, head); err != nil {
		return err
	}
	if err = s.updateMain(ctx, "revert", "--no-edit", r.From+".."+r.To); err != nil || r.Hold {
		return err
	}
	url, remote, err := s.origin(ctx)
	if err != nil {
		return err
	}
	if remote != head {
		return errors.New("远端与退版前的安装版不一致，未推送撤销提交")
	}
	_, err = s.git(ctx, "push", "--no-follow-tags", "--", url, "HEAD:refs/heads/main")
	return err
}

func (s repository) readRelease(name string) (r release, err error) {
	data, err := os.ReadFile(filepath.Join(s.home, "bin", name, "release.json"))
	if err != nil {
		return r, err
	}
	err = json.Unmarshal(data, &r)
	return r, err
}

// Stable 是新版要连着跑多久才算站稳，和 run.sh 里的一样。
var Stable = 10 * time.Minute

// Settle 换版以后收尾：站稳了就合进 main、推 GitHub；被 run.sh 换回来了，就说清楚为什么。
func (s *Jobs) Settle(notify func(string)) error {
	whyFile := filepath.Join(s.home, "bin/why")
	if why, e := os.ReadFile(whyFile); e == nil {
		notify("新版没站稳，已经换回上一版。改动保留在独立分支。原因：" + string(why))
		if err := os.Remove(whyFile); err != nil {
			return err
		}
	} else if !os.IsNotExist(e) {
		return e
	}
	// run.sh 看到它才算新版起来了
	if err := os.WriteFile(filepath.Join(s.home, "bin/ready"), nil, 0600); err != nil {
		return err
	}
	s.switching.Lock()
	defer s.switching.Unlock()
	if s.retiring {
		return nil
	}
	r, err := s.readRelease("current")
	if os.IsNotExist(err) || err == nil && r.Merged {
		return nil
	}
	if err != nil {
		return err
	}
	if !r.Told {
		r.Told = true
		if err = r.save(filepath.Join(s.home, "bin/current")); err != nil {
			return err
		}
		notify("新版换上了，现在跑的就是它")
	}
	time.AfterFunc(Stable, func() {
		if err := s.settleCore(r); err != nil {
			log.Print(err)
			notify("新版站稳了，但代码没合进 main 或者没推上去：" + err.Error())
		}
	})
	return nil
}

func (s *Jobs) settleCore(r release) error {
	s.building <- struct{}{}
	defer func() { <-s.building }()
	s.switching.Lock()
	defer s.switching.Unlock()
	defer s.releaseTools()
	active, err := s.readRelease("current")
	if s.retiring || os.IsNotExist(err) || err == nil && active != r {
		return nil
	}
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	head, err := s.cleanMain(ctx)
	if err != nil {
		return err
	}
	if head != r.From && head != r.To {
		return errors.New("安装版已变更，停止合并")
	}
	if err = s.updateMain(ctx, "merge", "--ff-only", "--no-overwrite-ignore", r.To); err != nil {
		return err
	}
	r.Merged = true
	if err = r.save(filepath.Join(s.home, "bin/current")); err != nil || r.Hold {
		return err
	}
	// 推送只占安装仓，不挡退版。
	push, stop := context.WithCancel(context.Background())
	defer stop()
	s.cancelPublish = stop
	s.switching.Unlock()
	_, err = s.git(push, "push", "--no-follow-tags", "origin", r.To+":refs/heads/main")
	s.switching.Lock()
	s.cancelPublish = nil
	if s.retiring {
		return nil
	}
	return err
}
