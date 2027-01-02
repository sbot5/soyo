package capabilities

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// Darwin O_NOFOLLOW_ANY checks every component at open time, including out and see.
const noLinks = 0x20000000

func openRegular(path string) (*os.File, os.FileInfo, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|noLinks|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err == nil && (!info.Mode().IsRegular() || info.Sys().(*syscall.Stat_t).Nlink != 1) {
		err = fmt.Errorf("工具文件须是独立的普通文件：%s", path)
	}
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	return f, info, nil
}

// 配置、清单和登记样例还需核对归属。工具输出和样例原图也不接受链接。
func readRegular(path string, checkOwner bool) ([]byte, error) {
	name := filepath.Base(path)
	f, info, err := openRegular(path)
	if os.IsNotExist(err) {
		return nil, fmt.Errorf("%s：%w", name, os.ErrNotExist)
	}
	if err != nil {
		return nil, fmt.Errorf("无法安全打开 %s，须为独立的普通文件", name)
	}
	defer f.Close()
	if checkOwner && !trusted(info) {
		return nil, fmt.Errorf("%s 须归当前用户所有且其他人不可写", name)
	}
	const limit = 8 << 20
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || len(data) > limit {
		return nil, fmt.Errorf("无法读取 %s，请检查内容和大小（上限 8 MiB）", name)
	}
	return data, nil
}

// 每一级都禁止链接，不能经缓存目录或候选树里的链接创建文件。
func ensureDir(parent, rel string) (string, error) {
	for name := range strings.SplitSeq(rel, "/") {
		parent = filepath.Join(parent, name)
		if err := os.Mkdir(parent, 0700); err != nil && !os.IsExist(err) {
			return "", err
		}
		dir, err := os.OpenFile(parent, os.O_RDONLY|noLinks|syscall.O_DIRECTORY, 0)
		if err != nil {
			return "", fmt.Errorf("%s 须为真实目录：%w", name, err)
		}
		if err := dir.Close(); err != nil {
			return "", err
		}
	}
	return parent, nil
}

func (chat Context) identityEnv() []string {
	id := func(n int64) string {
		if n <= 0 {
			return ""
		}
		return strconv.FormatInt(n, 10)
	}
	var mentions []string
	for _, n := range chat.Mentions {
		mentions = append(mentions, id(n))
	}
	return []string{
		"SOYO_CHAT_TYPE=" + chat.Chat,
		"SOYO_GROUP_ID=" + id(chat.Group),
		"SOYO_USER_ID=" + id(chat.User),
		"SOYO_MENTION_IDS=" + strings.Join(mentions, ","),
	}
}

const basePolicy = `(version 1)
(deny default)
(allow process-fork)
(allow signal (target self))
(allow file-read-metadata (literal "/Library") (literal "/Library/Developer"))
(allow file-read* (literal "/") (literal "/var") (literal "/tmp") (literal "/etc")
 (subpath "/System/Library") (subpath "/usr/lib") (subpath "/usr/share")
 (subpath "/private/var/db/dyld") (subpath "/private/var/db/timezone") (subpath "/private/var/select")
 (literal "/dev/urandom") (literal "/dev/random"))
(allow file-read* file-write* (literal "/dev/null") (subpath (param "TMP")))
(allow file-read* process-exec* (subpath "/usr/bin") (subpath "/bin")
 (subpath "/Library/Developer/CommandLineTools") (subpath (param "TOOL")))
`

const networkPolicy = `
(allow file-read* (subpath "/private/etc/ssl") (literal "/private/etc/hosts"))
(allow mach-lookup (global-name "com.apple.SystemConfiguration.DNSConfiguration")
 (global-name "com.apple.SystemConfiguration.configd"))
(allow network-outbound (remote tcp) (literal "/private/var/run/mDNSResponder"))
(deny network-outbound (remote ip "localhost:*"))
`

const runtimePolicy = `(allow file-read-metadata (vnode-type DIRECTORY))
(allow sysctl-read (sysctl-name-prefix "hw.") (sysctl-name-prefix "machdep.")
 (sysctl-name-prefix "kern.os") (sysctl-name "kern.argmax") (sysctl-name "kern.hostname") (sysctl-name "kern.version"))
`

const brewLibs = runtimePolicy + `
(allow file-read* (regex #"^/opt/homebrew/opt/[^/]+$")
 (regex #"^/opt/homebrew/Cellar/[^/]+/[^/]+/lib/.*\.dylib$"))
`

const ffmpeg = `(allow file-read* process-exec* (literal "/opt/homebrew/bin/ffmpeg") (regex #"^/opt/homebrew/Cellar/ffmpeg/[^/]+/bin/ffmpeg$"))`

func (t Tool) command(ctx context.Context, tmp string, in Invocation, env map[string]string) (*exec.Cmd, error) {
	installed := in.trialDir == ""
	dir := filepath.Dir(t.run)
	user, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	user, err = filepath.EvalSymlinks(user)
	if err != nil {
		return nil, err
	}
	policy := basePolicy
	args := []string{"-D", "TOOL=" + dir, "-D", "TMP=" + tmp, "-D", "USER=" + user}
	path := "/Library/Developer/CommandLineTools/usr/bin:/usr/bin:/bin"
	vars := []string{"LANG=en_US.UTF-8", "TMPDIR=" + tmp, "PYTHONDONTWRITEBYTECODE=1"}
	if t.has("network") || t.has("network-job") {
		policy += networkPolicy
	}
	if t.has("identity") {
		if in.Chat.Ambiguous {
			return nil, errors.New("本轮有多位群友同时发言，无法唯一确认操作者身份，请分别单独提问")
		}
		vars = append(vars, in.Chat.identityEnv()...)
	}
	if t.has("storage") {
		home, err := filepath.Abs(cmp.Or(in.trialDir, in.Home))
		if err != nil {
			return nil, err
		}
		data, err := ensureDir(physical(home), "tool-data/"+t.Name)
		if err != nil {
			return nil, err
		}
		args = append(args, "-D", "DATA="+data)
		vars = append(vars, "SOYO_DATA="+data)
		policy += `(allow file-read* file-write* (subpath (param "DATA")))
`
	}
	for i, permission := range t.Requires {
		kind, resource, _ := strings.Cut(permission, ":")
		key, rel, _ := strings.Cut(resource, "/")
		value := env[key]
		if value == "" {
			continue
		}
		switch kind {
		case "env":
			if installed {
				vars = append(vars, key+"="+value)
			}
		case "read", "local-model":
			if strings.HasPrefix(value, "~/") {
				value = filepath.Join(user, value[2:])
			}
			root, err := filepath.EvalSymlinks(value)
			if err != nil || !filepath.IsAbs(root) {
				return nil, fmt.Errorf("请核对 %s 指定的绝对路径", key)
			}
			vars = append(vars, key+"="+root)
			if kind == "read" {
				param := "READ" + strconv.Itoa(i)
				args = append(args, "-D", param+"="+filepath.Join(root, rel))
				policy += fmt.Sprintf(`(allow file-read* (subpath (param "%s")))`, param)
			} else {
				args = append(args, "-D", "MODEL="+root)
				policy += brewLibs + `
(allow file-read* process-exec* (subpath (string-append (param "MODEL") "/.venv"))
 (subpath (string-append (param "USER") "/.local/share/uv/python")))
(allow iokit-open (iokit-user-client-class "AGXDeviceUserClient") (iokit-user-client-class "IOSurfaceRootUserClient"))
(allow mach-lookup (global-name "com.apple.MTLCompilerService"))`
			}
		}
	}
	video := t.has("media") || t.has("ffmpeg")
	if video {
		policy += brewLibs + ffmpeg
	}
	if video || t.has("uv") || t.has("codex-login") {
		path += ":/opt/homebrew/bin"
	}
	if t.has("media") {
		args = append(args, "-D", "TOOLS="+filepath.Dir(dir))
		policy += `
(allow file-read* (literal "/opt/homebrew/etc/ca-certificates/cert.pem")
 (regex #"^/opt/homebrew/etc/openssl@[^/]+/cert\.pem$"))
(allow file-read* (literal (param "TOOLS")) (literal (string-append (param "TOOLS") "/frames.py")))
`
	}
	if t.has("uv") {
		// Keep downloaded code out of the user's uv cache and other tools.
		cache, err := ensureDir(physical(cmp.Or(in.trialDir, user)), "Library/Caches/soyo/uv/"+t.Name)
		if err != nil {
			return nil, err
		}
		args = append(args, "-D", "CACHE="+cache)
		vars = append(vars, "UV_CACHE_DIR="+cache, "UV_PYTHON_INSTALL_DIR="+user+"/.local/share/uv/python")
		policy += runtimePolicy + `
(allow file-read* file-write* process-exec* (subpath (param "CACHE")))
(allow file-read* process-exec* (literal "/opt/homebrew/bin/uv") (regex #"^/opt/homebrew/Cellar/uv/[^/]+/bin/uv$")
 (subpath (string-append (param "USER") "/.local/share/uv/python")) (subpath (param "TMP")))`
	}
	if t.has("browser") {
		vars = append(vars, "PLAYWRIGHT_BROWSERS_PATH="+user+"/Library/Caches/ms-playwright")
		policy += `
(allow mach-register mach-lookup (global-name-prefix "org.chromium.Chromium.MachPortRendezvousServer."))
(allow file-read* process-exec* (subpath (string-append (param "USER") "/Library/Caches/ms-playwright")))`
	}
	if t.has("ffmpeg") {
		policy += `
(allow file-read* process-exec* (literal "/opt/homebrew/bin/ffprobe") (regex #"^/opt/homebrew/Cellar/ffmpeg/[^/]+/bin/ffprobe$"))`
	}
	// 试跑不接触正式登录，实跑仅映射本次选中的登录态。
	switch {
	case installed && t.has("agy-login"):
		policy += brewLibs
		agy, err := filepath.EvalSymlinks(filepath.Join(user, ".local/bin/agy"))
		if err != nil {
			return nil, err
		}
		args = append(args, "-D", "AGY="+agy)
		path += ":" + user + "/.local/bin"
		// 只复用登录状态目录。项目配置和绘图档案随本次调用一起清理。
		if err = os.Mkdir(filepath.Join(tmp, ".gemini"), 0700); err != nil {
			return nil, err
		}
		state := ".gemini/antigravity-cli"
		if err = os.Symlink(filepath.Join(user, state), filepath.Join(tmp, state)); err != nil {
			return nil, err
		}
		if ssh, ok := os.LookupEnv("SSH_CONNECTION"); ok {
			vars = append(vars, "SSH_CONNECTION="+ssh)
		}
		// AGY 在本机监听临时端口，用系统服务验证证书。仍禁止连到本机服务。
		policy += `
(with-filter (process-path (param "AGY"))
 (allow network-bind network-inbound (local tcp "localhost:*"))
 (allow mach-lookup (global-name "com.apple.trustd.agent")))
(allow file-read* process-exec* (literal (param "AGY")) (literal (string-append (param "USER") "/.local/bin/agy")))
(allow file-read* file-write* (subpath (string-append (param "USER") "/.gemini/antigravity-cli")))`
	case installed && t.has("codex-login"):
		policy += brewLibs
		// Give the CLI a fresh CODEX_HOME so it cannot open the chat sessions.
		acp, err := filepath.EvalSymlinks(filepath.Join(in.Home, "acp"))
		if err != nil {
			return nil, err
		}
		if err = os.Symlink(acp, tmp+"/acp"); err != nil {
			return nil, err
		}
		if err = os.Mkdir(tmp+"/codex", 0700); err != nil {
			return nil, err
		}
		for _, file := range []string{"auth.json", "auth.lock"} {
			if err = os.Symlink(filepath.Join(user, ".codex", file), tmp+"/codex/"+file); err != nil {
				return nil, err
			}
		}

		vars = append(vars, "SOYO_HOME="+tmp)
		args = append(args, "-D", "ACP="+filepath.Join(acp, "node_modules"))
		// Codex 同步 macOS 托管偏好时需要查询当前用户。
		policy += `
(allow mach-lookup (global-name "com.apple.system.opendirectoryd.libinfo"))
(allow file-read* process-exec* (subpath (param "ACP")) (literal "/opt/homebrew/bin/node")
 (regex #"^/opt/homebrew/Cellar/node/[^/]+/bin/node$"))
(allow file-read* (regex #"^/opt/homebrew/etc/openssl@[^/]+/openssl.cnf$")
 (literal (string-append (param "USER") "/.codex/auth.json")))
(allow file-read* file-write* (literal (string-append (param "USER") "/.codex/auth.lock")))`
	}
	cmd := exec.CommandContext(ctx, "/usr/bin/sandbox-exec", append(args, "-p", policy, t.run)...)
	cmd.Dir, cmd.Env = tmp, append(vars, "HOME="+tmp, "PATH="+path)
	return cmd, nil
}
