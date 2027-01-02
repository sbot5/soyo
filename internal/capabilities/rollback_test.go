package capabilities

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sbot5/soyo/internal/infra"
)

// 新旧两个入口由真实启动器轮换，复用临时安装仓、配置和任务档。旧入口须能接下一条请求。
func TestRollbackLauncher(t *testing.T) {
	if testing.Short() {
		t.Skip("试跑沙箱不能再次启动工具沙箱")
	}
	for _, mode := range []string{"push", "use", "verify", "timeout", "settle", "drift"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			home := physical(t.TempDir())
			exe, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
			defer cancel()
			env := []string{"PATH=" + os.Getenv("PATH"), "SOYO_HOME=" + home, "HOME=" + home, "TMPDIR=" + home, "GORACE=atexit_sleep_ms=0", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "TEST_BACK=" + mode, "TEST_PROGRAM=" + exe}
			setup := exec.CommandContext(ctx, "sh", "-ec", `
mkdir -p bin/new repo/tools/probe repo/scripts jobs
ln -s new bin/current
ln -s . bin/last
if test "$TEST_BACK" = verify; then ln -s new bin/candidate; fi
printf '#!/bin/sh\nexec "$TEST_PROGRAM" -test.run=^TestRollbackCurrent$\n' >bin/new/soyo
printf '#!/bin/sh\nexec "$TEST_PROGRAM" -test.run=^TestRollbackPrevious$\n' >bin/soyo
chmod +x bin/new/soyo bin/soyo
cd repo
git init -q -b main
git config user.name t
git config user.email t@example.org
echo ready >.gitignore
echo '{"name":"probe","audience":"everyone","description":"probe","input":{}}' >tools/probe/tool.json
touch scripts/check.sh
printf '#!/bin/sh\ntest -e "${0%%/*}/ready" || exec sleep 20\necho pong\n' >tools/probe/run
chmod +x tools/probe/run
git add -A
git commit -qm base
echo changed >core
git add core
git commit -qm upgrade
git clone -q --bare . ../origin.git
git remote add origin ../origin.git
if test "$TEST_BACK" = settle; then git -C ../origin.git update-ref refs/heads/main HEAD~; fi
printf '#!/bin/sh\necho pushed >>../pushes\ncase "$TEST_BACK" in push|timeout) exec sleep 20;; settle) test "$(wc -l <../pushes)" -gt 1 || exec sleep 20;; esac\n' >../origin.git/hooks/post-receive
chmod +x ../origin.git/hooks/post-receive
`)
			setup.Dir, setup.Env = home, env
			if out, err := setup.CombinedOutput(); err != nil {
				t.Fatal(err, string(out))
			}
			launcher, err := filepath.Abs("../../scripts/run.sh")
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.CommandContext(ctx, launcher)
			cmd.Dir, cmd.Env, cmd.Stdin, cmd.WaitDelay = home, env, strings.NewReader("ping\n"), time.Second
			out, err := cmd.CombinedOutput()
			if mode == "drift" {
				if err != nil || !strings.Contains(string(out), "停止安装") {
					t.Fatal(err, string(out))
				}
				return
			}
			if err != nil || !strings.Contains(string(out), "previous: pong") || !strings.Contains(string(out), "退回上一版") || strings.Contains(string(out), "DATA RACE") {
				t.Fatal(err, string(out))
			}
			wantDiagnostic := mode != "settle"
			if strings.Contains(string(out), "本机日志") != wantDiagnostic {
				t.Fatal(string(out))
			}
			if mode == "timeout" && !strings.Contains(string(out), "deadline exceeded") {
				t.Fatal(string(out))
			}
			want := "pushed\n"
			if mode == "settle" {
				want += want
			}
			pushes, err := os.ReadFile(home + "/pushes")
			if err != nil || string(pushes) != want {
				t.Fatal("重复或缺失推送", err, string(pushes))
			}
		})
	}
}

func rollbackStage(t *testing.T) (string, string) {
	exe, err := os.Executable()
	if err != nil || os.Getenv("TEST_PROGRAM") != exe {
		t.SkipNow()
	}
	return os.Getenv("TEST_BACK"), os.Getenv("SOYO_HOME")
}

func TestRollbackCurrent(t *testing.T) {
	mode, home := rollbackStage(t)
	check := func(err error) {
		if err != nil {
			t.Fatal(err)
		}
	}
	policy := Policy{Tools: []string{home + "/repo/tools"}}
	check(saveJSON(home+"/config.json", policy))
	s := NewJobs(&infra.Agents{Home: home}, "", func(int64) ToolSettings { return ToolSettings{Policy: policy} }, func(r *Report) {
		if mode != "drift" {
			panic(r.Status)
		}
	})
	git := func(args ...string) string { v, err := s.git(t.Context(), args...); check(err); return v }
	r := release{From: git("rev-parse", "HEAD~"), To: git("rev-parse", "HEAD"), Merged: mode != "settle"}
	check(r.save(home + "/bin/new"))
	waitFor := func(ready func() bool) {
		deadline := time.Now().Add(5 * time.Second)
		for !ready() {
			if time.Now().After(deadline) {
				t.Fatal("未到阻塞点")
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	pushed := func() bool { _, err := os.Stat(home + "/pushes"); return err == nil }
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	switch mode {
	case "settle":
		go func() {
			if err := s.settleCore(r); err != nil {
				panic(err)
			}
		}()
		waitFor(pushed)
	case "timeout":
	default:
		inUse := func() bool {
			lock := access("probe")
			if !lock.TryLock() {
				return true
			}
			lock.Unlock()
			return false
		}
		if mode == "use" || mode == "drift" {
			old, err := policy.installed(home, "probe")
			check(err)
			go old.Run(ctx, nil, Invocation{Home: home, Policy: func() Policy { return policy }})
			waitFor(inUse)
		}
		// 用独立索引生成验收树，不修改运行版。
		stage := t.TempDir()
		check(os.MkdirAll(stage+"/tools/probe", 0700))
		check(os.WriteFile(stage+"/tools/probe/note", []byte("tested"), 0600))
		tree, err := s.index(ctx, []string{"read-tree", r.To}, []string{"--work-tree=" + stage, "add", "tools/probe/note"})
		check(err)
		d := &development{Source: ownerRequest, Tool: "probe", Base: r.To, Tree: tree, Examples: []Example{{Input: json.RawMessage("{}"), Want: []string{"pong"}}}}
		j := s.newJob(ticket{Dev: d})
		_, err = j.assign("发布")
		check(err)
		switch mode {
		case "push":
			waitFor(pushed)
		case "use", "drift":
			waitFor(func() bool { return j.progress() == "更新安装版" })
			if mode == "drift" {
				git("-C", "../origin.git", "update-ref", "refs/heads/main", r.To)
				stop()
				_, err := j.run.Outcome()
				if err == nil || git("rev-parse", "HEAD") != r.To {
					t.Fatal("等待期间远端变化却继续安装")
				}
				fmt.Println(err)
				return
			}
		case "verify":
			waitFor(func() bool { return j.progress() == "等核心候选处理完" && s.agents.Busy.Load() == 0 })
			_, err = s.Decide(ctx, r.To[:12], false)
			check(err)
			waitFor(func() bool { return j.progress() == "安装入口复验" && inUse() && s.agents.Busy.Load() == 1 })
		}
	}
	msg := s.Rollback(func() error {
		target, err := os.Readlink(home + "/bin/current")
		if target != "." {
			t.Fatal("未先切换程序")
		}
		return err
	})
	stop()
	fmt.Println(msg)
	if strings.Contains(msg, "git") || strings.Contains(msg, r.To) {
		t.Fatal(msg)
	}
	time.Sleep(6 * time.Second)
	t.Fatal("未退出")
}

func TestRollbackPrevious(t *testing.T) {
	mode, home := rollbackStage(t)
	data, err := ReadTrusted(home + "/config.json")
	var policy Policy
	if err != nil || json.Unmarshal(data, &policy) != nil || policy.Validate() != nil {
		t.Fatal("共享配置失效", err)
	}
	if err = os.WriteFile(home+"/repo/tools/probe/ready", nil, 0600); err != nil {
		t.Fatal(err)
	}
	reports := make(chan *Report, 1)
	s := NewJobs(&infra.Agents{Home: home}, "", func(int64) ToolSettings { return ToolSettings{Policy: policy} }, func(r *Report) { reports <- r })
	if mode != "timeout" && mode != "settle" {
		data, err := os.ReadFile(home + "/jobs/1.json")
		var saved ticket
		if err != nil || json.Unmarshal(data, &saved) != nil || saved.Status != "进行中" || saved.Dev == nil || saved.Dev.Commit == "" || saved.Dev.Pushed != (mode != "push") || (saved.Dev.Installed == saved.Dev.Commit) != (mode == "verify") {
			t.Fatal("中断后发布凭据不符", err, saved.Dev)
		}
		if err = s.Restore(nil, false); err != nil {
			t.Fatal(err)
		}
		select {
		case r := <-reports:
			if r.InstalledTool != "probe" {
				t.Fatal(r)
			}
		case <-time.After(4 * time.Second):
			t.Fatal("没有续装")
		}
		local, err := s.cleanMain(t.Context())
		_, remote, e := s.origin(t.Context())
		if err != nil || e != nil || local != remote || local != saved.Dev.Commit {
			t.Fatal("版本不一致", local, remote, err, e)
		}
	} else if _, err = s.git(t.Context(), "diff", "--quiet", "HEAD", "HEAD~2"); err != nil {
		t.Fatal("未撤销上线改动", err)
	}
	var request string
	if _, err = fmt.Scanln(&request); err != nil || request != "ping" {
		t.Fatal(request, err)
	}
	probe, err := policy.installed(home, "probe")
	if err != nil {
		t.Fatal(err)
	}
	reply, err := probe.Run(t.Context(), nil, Invocation{Home: home, Policy: func() Policy { return policy }})
	if err != nil {
		t.Fatal(err)
	}
	fmt.Println("previous:", reply.Text)
}

// 卡在存档后的通知上，查询只能看到收尾中，停止者不能覆盖已经写好的结果。
func TestJobSettlement(t *testing.T) {
	home := t.TempDir()
	busy := &infra.Agents{Home: home}
	reported, release := make(chan struct{}), make(chan struct{})
	s := NewJobs(busy, "", nil, func(r *Report) { close(reported); <-release })
	if err := s.Restore(nil, false); err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	tool := Tool{Name: "hold", Do: func(ctx context.Context, _ json.RawMessage) (string, error) {
		select {
		case <-started:
			return "保存成功", nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}}
	previous := toolWait
	toolWait = time.Millisecond
	defer func() { toolWait = previous }()
	if _, err := s.Invoke(t.Context(), Call{Context: t.Context()}, tool, Invocation{}, ToolResult{}); err != nil {
		t.Fatal(err)
	}
	close(started)
	select {
	case <-reported:
	case <-time.After(time.Second):
		t.Fatal("未收到结单")
	}
	j, _ := s.job(0, 1)
	data, err := os.ReadFile(home + "/jobs/1.json")
	if err != nil || j.run.Over() || busy.Busy.Load() == 0 || !strings.Contains(string(data), "保存成功") {
		t.Error("回报时存档或忙碌状态不对", err, string(data))
	}
	view, err := s.Progress(0, 1, 0)
	if err != nil || !strings.Contains(view, "正在保存结果") {
		t.Error(view, err)
	}
	stopped := make(chan string, 1)
	go func() { v, _ := s.Progress(0, 0, 1); stopped <- v }()
	close(release)
	select {
	case v := <-stopped:
		if v != "1 号活完成" {
			t.Fatal(v)
		}
	case <-time.After(time.Second):
		t.Fatal("结单与停止互锁")
	}
	if !j.run.Over() || busy.Busy.Load() != 0 || j.Result != "保存成功" {
		t.Fatal(j.Status, j.Result)
	}
}

func TestManifestSummary(t *testing.T) {
	check := func(next, old Tool, want ...string) {
		t.Helper()
		got := manifestSummary(next, old)
		if strings.ContainsAny(got, "\r\n") {
			t.Errorf("清单校验跨行：%q", got)
		}
		for _, part := range want {
			if !strings.Contains(got, part) {
				t.Errorf("缺少 %q，收到 %q", part, got)
			}
		}
	}
	next := Tool{Name: "sample", Audience: "everyone"}
	check(next, Tool{}, "工具 sample；audience=everyone；requires=[]；select=[]；timeout=默认90s；confirm={}；",
		"新增工具（无安装版），已通过外层清单校验与 requires 授权核对")
	next.Select = []string{"image", "reference"}
	check(next, Tool{}, `select=["image","reference"]`, "select 权限按次核权")

	next.Requires = []string{"network", "media"}
	next.Confirm = map[string]Confirmation{"save\n外层程序标注": {Argument: "id", Phrases: []string{"保存", "存下"}}}
	old := next
	old.Requires = []string{"media", "network"}
	old.Select = []string{"reference", "image"}
	old.Confirm = map[string]Confirmation{"save\n外层程序标注": {Argument: "id", Phrases: []string{"存下", "保存"}}}
	check(next, old, `requires=["network","media"]`, `confirm={"save\n外层程序标注":{"phrases":["保存","存下"],"argument":"id"}}`,
		"已通过外层 checkUpdate 与 requires 授权核对", "audience、requires、select、confirm、timeout 均与安装版一致")
	next.Timeout = 30
	check(next, old, "timeout=30s", "confirm 均与安装版一致（旧版 timeout=默认90s）")
	next.Requires = []string{"network"}
	check(next, old, `requires=["network"]`, "requires/select 未扩大", `旧版 requires=["media","network"]，timeout=默认90s`)
	next.Select = nil
	next.Confirm = map[string]Confirmation{"save\n外层程序标注": {Argument: "id", Phrases: []string{"保存"}}}
	check(next, old, "既有 confirm 未移除或削弱", `select=["reference","image"]`, `"phrases":["存下","保存"]`)
}
