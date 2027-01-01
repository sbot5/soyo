package capabilities

import (
	"cmp"
	"context"
	"encoding/json"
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

func openRegular(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|noLinks|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err == nil && (!info.Mode().IsRegular() || info.Sys().(*syscall.Stat_t).Nlink != 1) {
		err = fmt.Errorf("工具文件须是独立的普通文件：%s", path)
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

func readRegular(path string) ([]byte, error) {
	f, err := openRegular(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	const limit = 8 << 20
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if len(data) > limit {
		return nil, fmt.Errorf("工具文件超过 8 MiB：%s", filepath.Base(path))
	}
	return data, err
}

func online(name string) bool {
	switch name {
	case "bili", "douyin", "draw", "github", "haidou", "meme", "reverse", "wanmei", "web", "x", "xiaoheihe":
		return true
	}
	return false
}

func persistent(name string) bool { return name == "haidou" || name == "haidou_player" }

func chatContext(name string) bool { return name == "haidou_player" }

// Restricted identifies directories that require a separate permission review.
func Restricted(name string) bool {
	return online(name) || persistent(name) || chatContext(name) || name == "voice"
}

func ensureDir(parent, name string) (string, error) {
	path := filepath.Join(parent, name)
	if err := os.Mkdir(path, 0700); err != nil && !os.IsExist(err) {
		return "", err
	}
	dir, err := os.OpenFile(path, os.O_RDONLY|noLinks|syscall.O_DIRECTORY, 0)
	if err != nil {
		return "", fmt.Errorf("%s 须为真实目录：%w", name, err)
	}
	return path, dir.Close()
}

func toolDataDir(home, name string) (string, error) {
	if !filepath.IsLocal(name) || name == "." || filepath.Base(name) != name || strings.ContainsAny(name, "/\\") {
		return "", errors.New("工具名无效")
	}
	root, err := filepath.Abs(home)
	if err != nil {
		return "", err
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return "", err
	}
	parent, err := ensureDir(root, "tool-data")
	if err != nil {
		return "", err
	}
	return ensureDir(parent, name)
}

func (chat Context) Env() ([]string, error) {
	if chat.Ambiguous {
		return nil, errors.New("本轮有多位群友同时发言，无法唯一确认操作者身份，请分别单独提问")
	}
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
	}, nil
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

func (t Tool) command(ctx context.Context, tmp, home string, env map[string]string, chat Context, input json.RawMessage) (*exec.Cmd, error) {
	dir := filepath.Dir(t.run)
	name := filepath.Base(dir)
	entry, err := openRegular(t.run)
	if err != nil {
		return nil, err
	}
	entry.Close()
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
	if online(name) {
		policy += networkPolicy
	}
	if chatContext(name) {
		values, err := chat.Env()
		if err != nil {
			return nil, err
		}
		vars = append(vars, values...)
	}
	if persistent(name) {
		data, err := toolDataDir(cmp.Or(chat.DataHome, home), name)
		if err != nil {
			return nil, err
		}
		args = append(args, "-D", "DATA="+data)
		vars = append(vars, "SOYO_DATA="+data)
		policy += `(allow file-read* file-write* (subpath (param "DATA")))
`
	}
	switch name {
	case "cs", "voice":
		key := "SOYO_CS"
		if name == "voice" {
			key = "SOYO_TTS"
		}
		if root := env[key]; root != "" {
			if strings.HasPrefix(root, "~/") {
				root = filepath.Join(user, root[2:])
			}
			root, err = filepath.EvalSymlinks(root)
			if err != nil {
				return nil, err
			}
			if !filepath.IsAbs(root) {
				return nil, fmt.Errorf("%s 应为绝对路径", key)
			}
			args = append(args, "-D", "ROOT="+root)
			vars = append(vars, key+"="+root)
			if name == "cs" {
				policy += `(allow file-read* (subpath (string-append (param "ROOT") "/raw")))`
			} else {
				policy += brewLibs + `
(allow file-read* (subpath (string-append (param "ROOT") "/model"))
 (literal (string-append (param "ROOT") "/data/chat.wav")) (literal (string-append (param "ROOT") "/data/chat.txt")))
(allow file-read* process-exec* (subpath (string-append (param "ROOT") "/.venv"))
 (subpath (string-append (param "USER") "/.local/share/uv/python")))
(allow iokit-open (iokit-user-client-class "AGXDeviceUserClient") (iokit-user-client-class "IOSurfaceRootUserClient"))
(allow mach-lookup (global-name "com.apple.MTLCompilerService"))`
			}
		}
	case "wanmei":
		for _, key := range []string{"SOYO_WANMEI_TOKEN", "SOYO_WANMEI_STEAMID"} {
			if v := env[key]; v != "" {
				vars = append(vars, key+"="+v)
			}
		}
	case "bili", "douyin":
		path += ":/opt/homebrew/bin"
		args = append(args, "-D", "TOOLS="+filepath.Dir(dir))
		policy += brewLibs + `
(allow file-read* (literal "/opt/homebrew/etc/ca-certificates/cert.pem")
 (regex #"^/opt/homebrew/etc/openssl@[^/]+/cert\.pem$"))
(allow file-read* (literal (param "TOOLS")) (literal (string-append (param "TOOLS") "/frames.py")))
` + ffmpeg
	case "reverse", "web", "xiaoheihe":
		path += ":/opt/homebrew/bin"
		// Keep downloaded code out of the user's uv cache and other tools.
		cache := filepath.Join(user, "Library/Caches/soyo/uv", name)
		if err = os.MkdirAll(filepath.Dir(cache), 0700); err != nil {
			return nil, err
		}
		args = append(args, "-D", "CACHE="+cache)
		vars = append(vars, "UV_CACHE_DIR="+cache, "UV_PYTHON_INSTALL_DIR="+user+"/.local/share/uv/python")
		policy += runtimePolicy + `
(allow file-read* file-write* process-exec* (subpath (param "CACHE")))
(allow file-read* process-exec* (literal "/opt/homebrew/bin/uv") (regex #"^/opt/homebrew/Cellar/uv/[^/]+/bin/uv$")
 (subpath (string-append (param "USER") "/.local/share/uv/python")) (subpath (param "TMP")))`
		if name != "reverse" {
			vars = append(vars, "PLAYWRIGHT_BROWSERS_PATH="+user+"/Library/Caches/ms-playwright")
			policy += `
(allow mach-register mach-lookup (global-name-prefix "org.chromium.Chromium.MachPortRendezvousServer."))
(allow file-read* process-exec* (subpath (string-append (param "USER") "/Library/Caches/ms-playwright")))`
		}
	case "draw":
		var draw struct {
			Model string
			Edit  bool
		}
		if err = json.Unmarshal(input, &draw); err != nil {
			return nil, err
		}
		path += ":/opt/homebrew/bin"
		policy += brewLibs
		if draw.Edit {
			policy += ffmpeg + `
(allow file-read* process-exec* (literal "/opt/homebrew/bin/ffprobe") (regex #"^/opt/homebrew/Cellar/ffmpeg/[^/]+/bin/ffprobe$"))`
		}
		if draw.Model == "nanobanana" {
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
		} else {
			// Give the CLI a fresh CODEX_HOME so it cannot open the chat sessions.
			acp, err := filepath.EvalSymlinks(filepath.Join(home, "acp"))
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
	}
	cmd := exec.CommandContext(ctx, "/usr/bin/sandbox-exec", append(args, "-p", policy, t.run)...)
	cmd.Dir, cmd.Env = tmp, append(vars, "HOME="+tmp, "PATH="+path)
	return cmd, nil
}
