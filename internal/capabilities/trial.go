package capabilities

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// 候选版的检查脚本、编译和试跑都在同一个临时目录内。测试用的假 QQ 只走回环地址。
const trialPolicy = `(version 1)
(deny default)
(allow process-fork process-exec* sysctl-read)
(allow signal (target self))
(allow file-read* (subpath "/System") (subpath "/usr") (subpath "/Library/Developer")
 (subpath "/Applications/Xcode.app") (subpath "/opt/homebrew") (subpath "/bin") (subpath "/sbin")
 (subpath "/private/etc") (subpath "/dev") (subpath (param "MODS")) (subpath (param "GOROOT")))
(allow file-read-metadata)
(allow file-read* (literal "/") (subpath "/private/var/select") (subpath "/private/var/db/dyld")
 (subpath "/private/var/db/timezone") (subpath "/Library/Preferences"))
(allow file-write* (literal "/dev/null"))
(allow file-read* file-write* (subpath (param "STAGE")))
(allow network-bind network-inbound (local ip "localhost:*"))`

// 不借用正式登录。让候选程序真的完成一次 ACP 会话，回答固定的试跑消息。
const trialAgent = `#!/usr/bin/python3 -I
import json,sys
for line in sys.stdin:
    req=json.loads(line)
    if "id" not in req:
        continue
    result={}
    def update(kind, **fields):
        msg = {"sessionUpdate":kind, **fields}
        print(json.dumps({"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"trial","update":msg}}),flush=True)
    if req["method"]=="initialize":
        assert req["params"]["protocolVersion"]==2
        result={"protocolVersion":2,"info":{"name":"trial","version":"1"},"capabilities":{"session":{}}}
    if req["method"]=="session/new":
        result={"sessionId":"trial","configOptions":[{"category":"model","configId":"model"}]}
    if req["method"]=="session/prompt":
        update("state_update",state="running",background=[])
        update("user_message",messageId="usr",content=req["params"]["prompt"])
        print(json.dumps({"jsonrpc":"2.0","id":req["id"],"result":{"messageId":"usr"}}),flush=True)
        update("agent_message",messageId="reply",content=[{"type":"text","text":"试跑正常"}])
        update("state_update",state="idle",stopReason="end_turn",background=[])
        continue
    print(json.dumps({"jsonrpc":"2.0","id":req["id"],"result":result}),flush=True)
`

func tryCore(ctx context.Context, room, program string) error {
	dir, err := os.MkdirTemp("", "soyo-try-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return err
	}
	for _, sub := range []string{"tmp", "home/mind", "home/acp/node_modules/.bin"} {
		if err = os.MkdirAll(filepath.Join(root, sub), 0700); err != nil {
			return err
		}
	}
	for name, content := range map[string]string{
		"config.json":  `{"owner":1,"names":["trial"],"model":"local","models":{"local":"gpt-trial"}}`,
		"mind/soul.md": "只做本地试跑", "mind/owner.md": "试跑对话",
		"acp/node_modules/.bin/codex-acp": trialAgent,
	} {
		if err = os.WriteFile(filepath.Join(root, "home", name), []byte(content), 0700); err != nil {
			return err
		}
	}
	// CI 安装的 Go 不在系统路径里。只带入当前工具链和模块缓存。
	paths, err := output(ctx, root, "go", "env", "GOROOT", "GOMODCACHE")
	if err != nil {
		return err
	}
	sdk, mods, _ := strings.Cut(paths, "\n")
	sdk, err = filepath.EvalSymlinks(sdk)
	if err != nil {
		return err
	}
	mods, err = filepath.EvalSymlinks(mods)
	if err != nil {
		return err
	}
	env := []string{"HOME=" + root + "/home", "SOYO_HOME=" + root + "/home", "TMPDIR=" + root + "/tmp",
		"GOROOT=" + sdk, "PATH=" + sdk + "/bin:/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin",
		"GOMODCACHE=" + mods, "GOCACHE=" + root + "/cache", "GOTOOLCHAIN=local", "GOPROXY=off", "GOSUMDB=off",
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GOFLAGS=-short"}
	// 独立的 git 元数据，不能从 worktree 的 .git 文件回到安装仓。
	src := filepath.Join(root, "src")
	clone := exec.CommandContext(ctx, "git", "clone", "--quiet", "--no-local", "--depth=1", room, src)
	clone.Env = env
	if _, err = commandOutput(clone); err != nil {
		return err
	}
	policy := trialPolicy + `(allow network-outbound (remote ip "localhost:*"))`
	sandbox := func(ctx context.Context, args ...string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, "/usr/bin/sandbox-exec", append([]string{"-D", "STAGE=" + root, "-D", "MODS=" + mods, "-D", "GOROOT=" + sdk, "-D", "BIN=" + program, "-p", policy}, args...)...)
		cmd.Env, cmd.Dir = env, src
		return cmd
	}
	if _, err = commandOutput(sandbox(ctx, "/bin/zsh", "-fe", "-c", "scripts/check.sh && go build -o ../candidate ./cmd/soyo")); err != nil {
		return err
	}
	// 只给候选程序自己这一个文件的读权限，试跑不能改写待确认的程序。
	box, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer box.Close()
	data, err := box.ReadFile("candidate")
	if err != nil {
		return err
	}
	if err = os.WriteFile(program, data, 0700); err != nil {
		return err
	}
	program, err = filepath.EvalSymlinks(program)
	if err != nil {
		return err
	}
	policy = trialPolicy + `(allow file-read* (literal (param "BIN")))`
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	cmd := sandbox(ctx, program, "talk")
	cmd.Stdin = strings.NewReader("在吗\n")
	said, err := commandOutput(cmd)
	if err != nil {
		return err
	}
	if !strings.Contains(said, "试跑正常") {
		return fmt.Errorf("新版试跑没收到约定的回复")
	}
	return nil
}
