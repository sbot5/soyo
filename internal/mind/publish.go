package mind

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/sbot5/soyo/internal/capabilities"
)

func (j *job) priority(ctx context.Context) error {
	if j.Dev.Source == "本人" {
		return ctx.Err()
	}
	s := j.from.Sessions
	s.mu.Lock()
	free := s.free
	s.mu.Unlock()
	if free == nil {
		return ctx.Err()
	}
	j.step.Store("等本人插单完成")
	select {
	case <-free:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// 核心候选、切换和观察期间不动 main。等待时释放名额，允许本人确认、放弃或叫停。
func (c *Chat) publish(ctx context.Context, j *job) error {
	for {
		if err := j.priority(ctx); err != nil {
			return err
		}
		j.step.Store("等待发布")
		select {
		case building <- struct{}{}:
		case <-ctx.Done():
			return ctx.Err()
		}
		switching.Lock()
		pending, err := c.pendingCore()
		if err != nil {
			switching.Unlock()
			<-building
			return err
		}
		if pending {
			if coreChanged == nil {
				coreChanged = make(chan struct{})
			}
			ready := coreChanged
			switching.Unlock()
			<-building
			j.step.Store("等核心候选处理完")
			select {
			case <-ready:
				continue
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		head, err := c.git(ctx, "rev-parse", "HEAD")
		if err != nil || j.Dev.Commit != "" || head == j.Dev.Base {
			defer func() { switching.Unlock(); <-building }()
			if err != nil {
				return err
			}
			return c.install(ctx, j, head)
		}
		switching.Unlock()
		<-building
		if err = c.recheck(ctx, j, head); err != nil {
			return err
		}
	}
}

func (c *Chat) recheck(parent context.Context, j *job, head string) error {
	ctx, cancel := context.WithTimeout(parent, time.Hour)
	defer cancel()
	d := j.Dev

	// 另一单先发布时，只接受不涉及本工具和验收基准的快进。
	if _, err := c.git(ctx, "merge-base", "--is-ancestor", d.Base, head); err != nil {
		return err
	}
	if _, err := c.git(ctx, "diff", "--quiet", d.Base, head, "--", "tools/"+d.Tool, "examples/"+d.Tool+".json"); err != nil {
		return errors.New("工具或样例已有新版，请重新核对")
	}
	// 只合并两棵已知的树，不动编辑现场。中断后仍可从旧凭据重算。
	dir, err := os.MkdirTemp("", "soyo-index-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	git := func(args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = filepath.Join(c.Home, "repo")
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_INDEX_FILE="+filepath.Join(dir, "index"))
		return commandOutput(cmd)
	}
	if _, err = git("read-tree", "-i", "-m", d.Base, d.Tree, head); err != nil {
		return err
	}
	tree, err := git("write-tree")
	if err != nil {
		return err
	}
	return c.inspect(ctx, j, head, tree)
}

func (c *Chat) install(parent context.Context, j *job, head string) error {
	ctx, cancel := context.WithTimeout(parent, time.Hour)
	defer cancel()
	d := j.Dev
	branch, err := c.git(ctx, "branch", "--show-current")
	if err != nil {
		return err
	}
	dirty, err := c.git(ctx, "status", "--porcelain")
	if err != nil {
		return err
	}
	if branch != "main" || dirty != "" {
		return errors.New("安装仓不是干净的 main，停止发布")
	}
	url, err := c.git(ctx, "remote", "get-url", "--push", "--all", "origin")
	if err != nil {
		return err
	}
	if strings.Contains(url, "\n") {
		return errors.New("发布需要唯一的 origin 推送目标")
	}
	refs, err := c.git(ctx, "ls-remote", "--exit-code", "--", url, "refs/heads/main")
	if err != nil {
		return err
	}
	remote, _, _ := strings.Cut(refs, "\t")
	if d.Commit == "" {
		if remote != head {
			return errors.New("安装版与远端不一致，停止发布")
		}
		if j.sealed.Swap(true) {
			return context.Canceled
		}
		j.step.Store("提交验收版本")
		title := "feat: update " + d.Tool + " tool"
		if d.Source == "自修" {
			title = "fix: repair " + d.Tool + " tool"
		}
		d.Commit, err = c.git(ctx, "commit-tree", d.Tree, "-p", d.Base, "-m", title)
		if err != nil {
			return err
		}
		if err = j.save(); err != nil {
			return err
		}
	}
	if head != d.Base && head != d.Commit || remote != d.Base && remote != d.Commit || head == d.Commit && remote != head {
		return fmt.Errorf("版本冲突，已停。安装 %.12s，远端 %.12s，验收 %.12s", head, remote, d.Commit)
	}
	if d.Pushed && remote != d.Commit {
		return errors.New("已推送的版本在远端发生变化")
	}
	if remote != d.Commit {
		j.step.Store("推送验收版本")
		if _, err = c.git(ctx, "push", "--no-follow-tags", "--", url, d.Commit+":refs/heads/main"); err != nil {
			return err
		}
	}
	if !d.Pushed {
		d.Pushed = true
		if err = j.save(); err != nil {
			return err
		}
	}
	if head != d.Commit {
		j.step.Store("更新安装版")
		lock := capabilities.Access(d.Tool)
		lock.Lock()
		installation.Lock()
		_, err = c.git(ctx, "merge", "--ff-only", "--no-overwrite-ignore", d.Commit)
		installation.Unlock()
		lock.Unlock()
		if err != nil {
			return err
		}
	}
	if d.Installed, err = c.git(ctx, "rev-parse", "HEAD"); err != nil {
		return err
	}
	if d.Installed != d.Commit {
		return errors.New("安装结果与验收版本不一致")
	}
	if err = j.save(); err != nil {
		return err
	}
	repo := filepath.Join(c.Home, "repo")
	j.step.Store("安装入口复验")
	if d.Evidence, err = c.checkExamples(ctx, repo, d); err != nil {
		return err
	}
	stat, err := c.git(ctx, "diff", "--stat", d.Base, d.Commit)
	if err != nil {
		return err
	}
	j.words = fmt.Sprintf("%s\n已推送、安装并复验 %s\ngit diff %s %s\n%s", d.report(), d.Commit, d.Base, d.Commit, stat)
	return nil
}
