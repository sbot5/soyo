package capabilities

import (
	"crypto/sha256"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
)

type Policy struct {
	Builtins []string            `json:"-"`
	Tools    []string            `json:"tools"`
	Env      map[string]string   `json:"env"`
	Grants   map[string][]string `json:"grants"`
}

var toolName = regexp.MustCompile(`^[a-z][a-z0-9_]{0,47}$`)

func (p Policy) ValidName(name string) bool {
	return toolName.MatchString(name) && !slices.Contains(p.Builtins, name)
}

func (t Tool) has(permission string) bool { return slices.Contains(t.Requires, permission) }

// 普通联网查询与模型搜索共用预算，network-job 独立计时。
func (t Tool) IsLookup() bool { return t.has("network") }

func (t Tool) CanReference() bool {
	return t.has("reference") || slices.Contains(t.Select, "reference")
}
func (t Tool) restricted() bool { return len(t.Requires)+len(t.Select)+len(t.Confirm) != 0 }

// 权限精确到配置中的变量和相对路径，清单不能指定宿主绝对路径。
var resourceName = regexp.MustCompile("^SOYO_[A-Z0-9_]+$")

func validResource(p string, optional bool) bool {
	switch p {
	case "image", "reference", "ffmpeg", "codex-login", "agy-login":
		return true
	case "network", "network-job", "storage", "identity", "uv", "browser", "media":
		return !optional
	}
	kind, resource, _ := strings.Cut(p, ":")
	key, path, _ := strings.Cut(resource, "/")
	switch key {
	case "SOYO_HOME", "SOYO_OUT", "SOYO_SEE", "SOYO_IMAGE", "SOYO_DATA", "SOYO_CHAT_TYPE", "SOYO_GROUP_ID", "SOYO_USER_ID", "SOYO_MENTION_IDS":
		return false
	}
	if !resourceName.MatchString(key) || optional && kind != "env" {
		return false
	}
	switch kind {
	case "env", "local-model":
		return key == resource
	case "read":
		return filepath.IsLocal(path) && path != "." && filepath.Clean(path) == path
	}
	return false
}

// 授权和清单可以列出互斥选项。实际进程只能取一个登录态，取引用图必须有图片权限。
func (t Tool) validateCall() error {
	if t.has("codex-login") && t.has("agy-login") {
		return errors.New("一次只能使用一份登录态")
	}
	if t.has("reference") && !t.has("image") {
		return errors.New("reference 须同时声明 image")
	}
	return nil
}

func validateResources(required, optional []string) error {
	resources := slices.Concat(required, optional)
	has := func(p string) bool { return slices.Contains(resources, p) }
	if has("reference") && !has("image") {
		return errors.New("reference 须同时声明 image")
	}
	identity := has("identity")
	for i, p := range resources {
		if !validResource(p, i >= len(required)) || slices.Contains(resources[:i], p) {
			return fmt.Errorf("未知或重复权限 %q", p)
		}
		if identity && p != "identity" && p != "storage" {
			return errors.New("identity 只能与 storage 共用")
		}
		if key, ok := strings.CutPrefix(p, "local-model:"); ok {
			for _, other := range resources {
				if other != p && !strings.HasPrefix(other, "read:"+key+"/") {
					return errors.New("本地模型只能读取自身资源")
				}
			}
		}
	}
	return nil
}

func (p Policy) authorize(t Tool) error {
	for _, permission := range t.Requires {
		if !slices.Contains(p.Grants[t.Name], permission) {
			return fmt.Errorf("工具 %s 缺少 %s 授权", t.Name, permission)
		}
	}
	return nil
}

// macOS 在 /var 和 /tmp 下创建临时目录。只展开这两个系统别名。
func physical(path string) string {
	if strings.HasPrefix(path, "/var/") || strings.HasPrefix(path, "/tmp/") {
		return "/private" + path
	}
	return path
}

func trusted(info os.FileInfo) bool {
	return int(info.Sys().(*syscall.Stat_t).Uid) == os.Geteuid() &&
		info.Mode().Perm()&0022 == 0 && (!info.IsDir() || info.Mode()&0500 == 0500)
}

func ReadTrusted(path string) ([]byte, error) {
	return readRegular(physical(path), true)
}

// 配置和热发现都对已打开的目录做归属检查。即使归属无效，也要保留同名冲突。
func toolRoot(root string, list bool) (os.FileInfo, []os.DirEntry, error) {
	if !filepath.IsAbs(root) || root == "/" || filepath.Clean(root) != root {
		return nil, nil, errors.New("工具根目录须为规范的绝对路径")
	}
	dir, err := os.OpenFile(root, os.O_RDONLY|noLinks|syscall.O_DIRECTORY, 0)
	if err != nil {
		return nil, nil, errors.New("工具根目录须为可读的真实目录")
	}
	defer dir.Close()
	info, err := dir.Stat()
	if err != nil {
		return nil, nil, errors.New("无法核对工具根目录")
	}
	var entries []os.DirEntry
	if list {
		entries, err = dir.ReadDir(-1)
		if err != nil {
			return nil, entries, errors.New("无法列出工具目录")
		}
	}
	if !trusted(info) {
		return nil, entries, errors.New("工具根目录须归当前用户所有、可读取和进入且其他人不可写")
	}
	return info, entries, nil
}

func (p Policy) Validate() error {
	for name, permissions := range p.Grants {
		if !p.ValidName(name) || permissions == nil {
			return errors.New("grants 的工具名或权限列表无效")
		}
		if err := validateResources(permissions, nil); err != nil {
			return fmt.Errorf("grants：%w", err)
		}
	}
	var roots []os.FileInfo
	for i, root := range p.Tools {
		p.Tools[i] = physical(strings.TrimRight(root, "/"))
		info, _, err := toolRoot(p.Tools[i], false)
		if err != nil {
			return fmt.Errorf("tools 第 %d 项：%w", i+1, err)
		}
		if slices.ContainsFunc(roots, func(r os.FileInfo) bool { return os.SameFile(r, info) }) {
			return errors.New("tools 的根目录重复")
		}
		roots = append(roots, info)
	}
	return nil
}

func (p Policy) Discover(private bool) ([]Tool, error) {
	installation.RLock()
	defer installation.RUnlock()
	tools, err := p.scan("")
	return slices.DeleteFunc(tools, func(t Tool) bool {
		return !private && t.Audience == "private" || p.authorize(t) != nil
	}), err
}

func (p Policy) find(name string) (Tool, error) {
	tools, err := p.scan(name)
	if len(tools) == 0 {
		return Tool{}, err
	}
	t := tools[0]
	if denied := p.authorize(t); denied != nil {
		return Tool{}, denied
	}
	return t, err
}

func (p Policy) installed(home, name string) (Tool, error) {
	installation.RLock()
	defer installation.RUnlock()
	if !p.ValidName(name) {
		return Tool{}, errors.New("工具名无效或与内置功能重名")
	}
	root := physical(filepath.Join(home, "repo/tools"))
	if !slices.Contains(p.Tools, root) {
		return Tool{}, errors.New("安装仓须以真实的 repo/tools 目录接入聊天")
	}
	t, err := p.find(name)
	if err != nil {
		return Tool{}, err
	}
	if t.Name == "" {
		// 未安装工具也不能接管普通目录里的现有文件。
		entries, err := readNames(filepath.Join(root, name), 1)
		if !os.IsNotExist(err) && (err != nil || len(entries) != 0) {
			return t, errors.New("安装仓中已有同名文件或非空目录")
		}
	} else if t.rootDir() != root {
		return Tool{}, errors.New("另一工具目录已有同名工具")
	}
	return t, nil
}

func (p Policy) scan(only string) ([]Tool, error) {
	var tools []Tool
	var problems []error
	count := map[string]int{}
	incomplete := false
	for i, root := range p.Tools {
		info, entries, rootErr := toolRoot(root, true)
		if rootErr != nil {
			incomplete = true
			problems = append(problems, fmt.Errorf("tools 第 %d 项：%w", i+1, rootErr))
		}
		if only == "" {
			slices.SortFunc(entries, func(a, b os.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
		}
		for _, entry := range entries {
			name := entry.Name()
			if only != "" && name != only || !entry.IsDir() && entry.Type()&os.ModeSymlink == 0 {
				continue
			}
			if rootErr == nil {
				t := Tool{root: info, run: filepath.Join(root, name, "run")}
				switch err := t.load(entry, p); {
				case errors.Is(err, os.ErrNotExist):
					continue
				case err != nil:
					problems = append(problems, fmt.Errorf("%s：%w", name, err))
				default:
					tools = append(tools, t)
				}
			}
			count[name]++
			if count[name] == 2 && p.ValidName(name) {
				problems = append(problems, fmt.Errorf("工具重名：%s", name))
			}
		}
	}
	tools = slices.DeleteFunc(tools, func(t Tool) bool {
		return count[t.Name] > 1 || incomplete && t.restricted()
	})
	return tools, errors.Join(problems...)
}

func (t *Tool) load(entry os.DirEntry, p Policy) error {
	info, err := entry.Info()
	if err != nil || !info.IsDir() || !trusted(info) {
		return errors.New("工具须为当前用户所有且其他人不可写的真实目录")
	}
	data, err := ReadTrusted(filepath.Join(filepath.Dir(t.run), "tool.json"))
	if errors.Is(err, os.ErrNotExist) {
		// 没有清单也没有入口的普通目录不占用工具名。
		if _, e := os.Lstat(t.run); os.IsNotExist(e) {
			return os.ErrNotExist
		}
		return errors.New("缺少 tool.json")
	}
	if err != nil {
		return err
	}
	name := entry.Name()
	if !p.ValidName(name) {
		return errors.New("工具名无效或与内置功能重名")
	}
	t.manifest = sha256.Sum256(data)
	if err := json.Unmarshal(data, t, json.RejectUnknownMembers(true)); err != nil {
		return fmt.Errorf("工具清单无效：%w", err)
	}
	if t.Name != name || strings.TrimSpace(t.Description) == "" || len(t.Input) == 0 || t.Input[0] != '{' || !slices.Contains([]string{"everyone", "owner", "private"}, t.Audience) {
		return errors.New("工具名称、描述、参数或受众无效")
	}
	if t.Timeout < 0 || t.Timeout > 3600 {
		return errors.New("timeout 超出一小时上限")
	}
	if err := validateResources(t.Requires, t.Select); err != nil {
		return err
	}
	if err := t.validateCall(); err != nil {
		return err
	}
	if err := t.validateConfirm(); err != nil {
		return err
	}
	f, info, err := openRegular(t.run)
	if err != nil {
		return errors.New("缺少 run 或入口不是独立的普通文件")
	}
	defer f.Close()
	if !trusted(info) || info.Mode()&0100 == 0 {
		return errors.New("run 须归当前用户所有、可执行且其他人不可写")
	}
	return nil
}

// 所有接入聊天的根一起核对，未获授权和占名的工具不能当作空位。
func (cfg ToolSettings) checkInstalled(home, name, source string) (Tool, error) {
	if cfg.Fault != nil {
		return Tool{}, cfg.Fault
	}
	t, err := cfg.installed(home, name)
	if err != nil {
		return t, err
	}
	if _, reserved := cfg.Grants[name]; source == Interest && (reserved || t.Name != "") {
		return t, errors.New("兴趣入口不能占用预留名称或改写已有工具")
	}
	if source == SelfRepair && t.Audience != "everyone" {
		return t, errors.New("没有可自主复现的公开工具")
	}
	return t, nil
}

func (j *job) candidateTool(stage string) (Tool, error) {
	d := j.Dev
	cfg := j.jobs.settings(j.Group)
	old, err := cfg.checkInstalled(j.jobs.home, d.Tool, d.Source)
	if err != nil {
		return old, err
	}
	t, err := cfg.candidate(stage, d.Tool, old)
	if err != nil {
		return t, err
	}
	if d.Source != ownerRequest && (t.Audience != "everyone" || old.Name == "" && t.restricted()) {
		return t, errors.New("自主新建限未占名的公开离线工具，修复限已有公开工具")
	}
	return t, nil
}

func (p Policy) candidate(stage, name string, old Tool) (Tool, error) {
	p.Tools = []string{physical(filepath.Join(stage, "tools"))}
	t, err := p.find(name)
	if err != nil {
		return Tool{}, err
	}
	if t.Name == "" {
		return Tool{}, errors.New("没有找到候选工具清单")
	}
	t.candidate = true
	return t, t.checkUpdate(old)
}

// 菜单不能代表当前授权。试跑还要核对安装版，防止开发期间权限发生变化。
func (t Tool) recheck(p Policy, home string, trial bool) error {
	var fresh Tool
	var err error
	if t.candidate {
		if !trial {
			return errors.New("候选工具只能试跑")
		}
		old, err := p.installed(home, t.Name)
		if err != nil {
			return err
		}
		if old.Name != "" && os.SameFile(old.root, t.root) {
			return errors.New("试跑与已接入的工具目录冲突")
		}
		fresh, err = p.candidate(filepath.Dir(t.rootDir()), t.Name, old)
		if err != nil {
			return err
		}
	} else {
		fresh, err = p.find(t.Name)
		if err != nil && (trial || fresh.Name == "") {
			return err
		}
	}
	if fresh.run != t.run || !os.SameFile(fresh.root, t.root) || fresh.manifest != t.manifest {
		return errors.New("工具目录或清单已变更，请在下一轮重新调用")
	}
	if len(t.Select) > 0 {
		return p.authorize(t)
	}
	return nil
}

// 已有工具的受众、权限和口令以安装版为上限。
func (t Tool) checkUpdate(old Tool) error {
	if old.Name == "" {
		return nil
	}
	if t.Audience != old.Audience {
		return errors.New("改变工具受众须单独授权")
	}
	for _, p := range t.Requires {
		if !old.has(p) {
			return errors.New("不能扩大已有工具权限：" + p)
		}
	}
	for _, p := range t.Select {
		if !slices.Contains(old.Select, p) && !old.has(p) {
			return errors.New("不能扩大可选权限：" + p)
		}
	}
	for action, rule := range old.Confirm {
		next, ok := t.Confirm[action]
		if !ok || next.Argument != rule.Argument || slices.ContainsFunc(next.Phrases, func(s string) bool { return !slices.Contains(rule.Phrases, s) }) {
			return errors.New("不能移除或削弱 confirm：" + action)
		}
	}
	return nil
}
