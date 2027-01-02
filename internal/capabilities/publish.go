package capabilities

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"
)

// 核心候选、切换和观察期间不动 main。等待时释放名额，允许本人确认、放弃或叫停。
func (j *job) publish(ctx context.Context) error {
	for {
		if err := j.priority(ctx); err != nil {
			return err
		}
		j.run.step.Store("等待发布")
		select {
		case j.jobs.building <- struct{}{}:
		case <-ctx.Done():
			return ctx.Err()
		}
		j.jobs.switching.Lock()
		if j.jobs.retiring {
			j.jobs.switching.Unlock()
			<-j.jobs.building
			return wait(ctx, nil)
		}
		pending, err := j.jobs.pendingCore()
		ready := j.jobs.coreChanged
		publishCtx, cancel := context.WithTimeout(ctx, time.Hour)
		j.jobs.cancelPublish = cancel
		j.jobs.switching.Unlock()
		var head string
		if err == nil && !pending {
			head, err = j.jobs.cleanMain(publishCtx)
		}
		install := err == nil && !pending && (j.Dev.Commit != "" || head == j.Dev.Base)
		if install {
			err = j.install(publishCtx, head)
		}
		cancel()
		j.jobs.switching.Lock()
		j.jobs.cancelPublish = nil
		retiring := j.jobs.retiring
		j.jobs.switching.Unlock()
		// 紧急退版保留进行中凭据，新进程按原提交核对远端并续装。
		if retiring {
			defer func() { <-j.jobs.building }()
			return wait(ctx, nil)
		}
		<-j.jobs.building
		if install || err != nil {
			return err
		}
		if pending {
			j.run.step.Store("等核心候选处理完")
			j.jobs.agents.Busy.Add(-1)
			err = wait(ctx, ready)
			j.jobs.agents.Busy.Add(1)
			if err != nil {
				return err
			}
			continue
		}
		if err = j.recheck(ctx, head); err != nil {
			return err
		}
	}
}

func (j *job) recheck(parent context.Context, head string) error {
	ctx, cancel := context.WithTimeout(parent, time.Hour)
	defer cancel()
	d := j.Dev

	// 另一单先发布时，只接受不涉及本工具和验收基准的快进。
	if _, err := j.jobs.git(ctx, "merge-base", "--is-ancestor", d.Base, head); err != nil {
		return err
	}
	if _, err := j.jobs.git(ctx, "diff", "--quiet", d.Base, head, "--", "tools/"+d.Tool, "examples/"+d.Tool+".json"); err != nil {
		return errors.New("工具或样例已有新版，请重新核对")
	}
	// 只合并两棵已知的树，不动编辑现场。中断后仍可从旧凭据重算。
	tree, err := j.jobs.index(ctx, []string{"read-tree", "-i", "-m", d.Base, d.Tree, head})
	if err != nil {
		return err
	}
	return j.inspect(ctx, head, tree)
}

func (j *job) install(ctx context.Context, head string) error {
	d := j.Dev
	var err error
	// 放行暂缓版本和重启续装都只看终审树，不能从可变的开发目录恢复。
	if d.Commit != "" {
		version, err := j.jobs.git(ctx, "show", "-s", "--format=%T %P", d.Commit)
		if err != nil {
			return err
		}
		if version != d.Tree+" "+d.Base {
			return errors.New("提交与验收树或基准不符")
		}
	}
	var stage string
	if head != d.Commit {
		stage, err = j.jobs.checkout(ctx, d.Tree)
		if err != nil {
			return err
		}
		defer os.RemoveAll(stage)
	}
	url, remote, err := j.jobs.origin(ctx)
	if err != nil {
		return err
	}
	if d.Commit == "" {
		if remote != head {
			return errors.New("安装版与远端不一致，停止发布")
		}
		if _, err = j.candidateTool(stage); err != nil {
			return err
		}
		if j.sealed.Swap(true) {
			return context.Canceled
		}
		j.run.step.Store("提交验收版本")
		title := "feat: update " + d.Tool + " tool"
		if d.Source == SelfRepair {
			title = "fix: repair " + d.Tool + " tool"
		}
		d.Commit, err = j.jobs.git(ctx, "commit-tree", d.Tree, "-p", d.Base, "-m", title)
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
		if _, err = j.candidateTool(stage); err != nil {
			return err
		}
		j.run.step.Store("推送验收版本")
		if _, err = j.jobs.git(ctx, "push", "--no-follow-tags", "--", url, d.Commit+":refs/heads/main"); err != nil {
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
		j.run.step.Store("更新安装版")
		lock := access(d.Tool)
		lock.Lock()
		err = j.applyTool(ctx, stage, url)
		lock.Unlock()
		if err != nil {
			return err
		}
	}
	if d.Installed, err = j.jobs.cleanMain(ctx); err != nil {
		return err
	}
	if d.Installed != d.Commit {
		return errors.New("安装结果与验收版本不一致")
	}
	if err = j.save(); err != nil {
		return err
	}
	j.run.step.Store("安装入口复验")
	t, err := j.jobs.settings(j.Group).checkInstalled(j.jobs.home, d.Tool, ownerRequest)
	if err != nil {
		return err
	}
	if t.Name == "" || d.Source != ownerRequest && t.Audience != "everyone" || d.Source == Interest && t.restricted() {
		return errors.New("安装版不符合验收要求")
	}
	if d.Evidence, err = j.runExamples(ctx, t); err != nil {
		return err
	}
	j.run.words, err = j.jobs.git(ctx, "diff", "--stat", d.Base, d.Commit)
	return err
}

// 等待旧调用期间远端或本机都可能变化，拿到同名写锁后重新核对。
func (j *job) applyTool(ctx context.Context, stage, url string) error {
	d := j.Dev
	target, remote, err := j.jobs.origin(ctx)
	if err != nil {
		return err
	}
	if target != url || remote != d.Commit {
		return errors.New("远端已变化，停止安装")
	}
	head, err := j.jobs.cleanMain(ctx)
	if err != nil {
		return err
	}
	if head != d.Base {
		return errors.New("安装版已变化，停止安装")
	}
	if _, err = j.candidateTool(stage); err != nil {
		return err
	}
	j.jobs.switching.Lock()
	defer j.jobs.switching.Unlock()
	if j.jobs.retiring {
		return context.Canceled
	}
	return j.jobs.updateMain(ctx, "merge", "--ff-only", "--no-overwrite-ignore", d.Commit)
}
