package capabilities

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

// 只在更新安装仓时短暂挡住发现和调用。开发、实跑和审查都用独立目录。
var installation sync.RWMutex

func (w repository) updateMain(ctx context.Context, args ...string) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	installation.Lock()
	defer installation.Unlock()
	_, err := w.git(ctx, args...)
	return err
}

func (w repository) cleanMain(ctx context.Context) (string, error) {
	status, err := w.git(ctx, "status", "--porcelain", "--branch", "--no-ahead-behind")
	if err != nil {
		return "", err
	}
	branch, _, _ := strings.Cut(status, "...")
	if branch != "## main" || strings.Contains(status, "\n") {
		return "", errors.New("安装仓不是干净的 main，停止更新")
	}
	return w.git(ctx, "rev-parse", "HEAD")
}

func (w repository) origin(ctx context.Context) (string, string, error) {
	url, err := w.git(ctx, "remote", "get-url", "--push", "--all", "origin")
	if err != nil {
		return "", "", err
	}
	if strings.Contains(url, "\n") {
		return "", "", errors.New("发布需要唯一的 origin 推送目标")
	}
	refs, err := w.git(ctx, "ls-remote", "--exit-code", "--", url, "refs/heads/main")
	remote, _, _ := strings.Cut(refs, "\t")
	return url, remote, err
}

// 安装仓是唯一可信的 Git 入口，编辑和验收各用独立目录。
type repository struct{ home string }

func (j *job) worktree(ctx context.Context) (string, string, error) {
	prefix := "tool-"
	if j.Core {
		prefix = "upgrade-"
	}
	base, err := j.jobs.git(ctx, "rev-parse", "HEAD")
	if err != nil {
		return "", "", err
	}
	room, err := os.MkdirTemp(j.jobs.home, prefix)
	if err != nil {
		return "", "", err
	}
	args := []string{"worktree", "add"}
	if j.Core {
		args = append(args, "-b", filepath.Base(room))
	} else {
		args = append(args, "--detach")
	}
	if _, err = j.jobs.git(ctx, append(args, room, base)...); err != nil {
		return "", "", err
	}
	return room, base, nil
}

// 仅检出工具与检查脚本。宿主不执行候选工具或整套 Go 测试。
func (w repository) checkout(ctx context.Context, tree string) (string, error) {
	stage, err := os.MkdirTemp("", "soyo-check-")
	if err != nil {
		return "", err
	}
	repo := filepath.Join(w.home, "repo")
	if _, err = w.git(ctx, "clone", "-q", "--local", "--no-checkout", repo, stage); err == nil {
		_, err = output(ctx, stage, "git", "restore", "--source="+tree, "--worktree", "--staged", "--", "tools", "scripts/check.sh")
	}
	if err != nil {
		return "", errors.Join(err, os.RemoveAll(stage))
	}
	return stage, nil
}

// 只从安装仓运行 Git，编辑区的 .git 和索引均不参与。
func (w repository) index(ctx context.Context, commands ...[]string) (string, error) {
	dir, err := os.MkdirTemp("", "soyo-index-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	git := func(args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = filepath.Join(w.home, "repo")
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_INDEX_FILE="+filepath.Join(dir, "index"))
		return commandOutput(cmd)
	}
	for _, args := range commands {
		if _, err = git(args...); err != nil {
			return "", err
		}
	}
	return git("write-tree")
}

func (w repository) git(ctx context.Context, args ...string) (string, error) {
	if args[0] == "push" || args[0] == "ls-remote" {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Minute)
		defer cancel()
	}
	return output(ctx, filepath.Join(w.home, "repo"), "git", args...)
}

// output 在 dir 里跑一条命令，失败了把它最后说的几行带出来。
func output(ctx context.Context, dir, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	if name == "git" {
		// Git 的传输进程和本地钩子不能在退版后继续写仓或占用管道。
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	}
	if name == "git" && args[0] != "push" && args[0] != "ls-remote" && args[0] != "remote" {
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	}
	text, err := commandOutput(cmd)
	if err != nil && ctx.Err() != nil {
		return text, errors.Join(ctx.Err(), err)
	}
	return text, err
}

func commandOutput(cmd *exec.Cmd) (string, error) {
	cmd.WaitDelay = time.Second
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	data, err := cmd.Output()
	text := strings.TrimSuffix(string(data), "\n")
	if err != nil {
		lines := strings.Split(strings.TrimSpace(text+"\n"+stderr.String()), "\n")
		err = fmt.Errorf("%s：%v\n%s", filepath.Base(cmd.Path), err, strings.Join(lines[max(0, len(lines)-15):], "\n"))
	}
	return text, err
}
