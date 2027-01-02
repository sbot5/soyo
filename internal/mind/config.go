package mind

import (
	"bytes"
	"cmp"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/sbot5/soyo/internal/capabilities"
)

// 连接、群和模型随进程启动，运行时只替换工具策略和回复设置。
type startup struct {
	Owner   int64             `json:"owner"`
	URL     string            `json:"url"`
	Token   string            `json:"token"`
	Models  map[string]string `json:"models"`
	Model   string            `json:"model"`
	Heavy   string            `json:"heavy"`
	Worker  string            `json:"worker"`
	Planner string            `json:"planner"`
	Life    string            `json:"life"`
	Groups  []int64           `json:"groups"`
	Bots    []int64           `json:"bots"`
	Names   []string          `json:"names"`
}

type Config struct {
	startup
	capabilities.Policy `json:",embed"`

	replies   map[int64]pace
	overrides map[int64]pace
	source    configFiles
	changed   chan struct{}
	fault     error
}

type settings = map[string]jsontext.Value

// 读配置时只收集回复设置。修改时保留其余字段的原始 JSON 值。
type replyFields struct {
	Overrides map[string]settings `json:"groupOverrides,omitempty"`
	Global    settings            `json:",embed"`
}

var errOwner = errors.New("此数据目录已绑定原主人，换主人请使用独立的 SOYO_HOME")

type configFiles struct {
	main, grants []byte
}

type grantFile struct {
	Grants map[string][]string `json:"grants"`
}

func readConfigFiles(home string) (configFiles, error) {
	var f configFiles
	var err error
	f.main, err = capabilities.ReadTrusted(filepath.Join(home, "config.json"))
	if err == nil {
		f.grants, err = capabilities.ReadTrusted(filepath.Join(home, "grants.json"))
		if errors.Is(err, os.ErrNotExist) {
			err = nil // 没有授权文件就没有任何授权。
		}
	}
	return f, err
}

func (f configFiles) same(other configFiles) bool {
	// 空文件是错误，缺文件是撤销全部授权。
	return (f.grants == nil) == (other.grants == nil) && bytes.Equal(f.main, other.main) && bytes.Equal(f.grants, other.grants)
}

func ReadConfig(home string, talk bool) (*Config, error) {
	files, err := readConfigFiles(home)
	if err != nil {
		return nil, err
	}
	return files.parse(talk)
}

func (f configFiles) parse(talk bool) (*Config, error) {
	cfg := &Config{source: f}
	cfg.Builtins = builtinNames
	cfg.Grants = map[string][]string{}
	// 余下的顶层键只能是回复设置，和群覆盖共用同一份白名单。
	file := struct {
		*Config
		replyFields
	}{Config: cfg, replyFields: replyFields{Overrides: map[string]settings{}}}
	if err := json.Unmarshal(f.main, &file); err != nil || file.Config == nil {
		return nil, errors.New("请核对 config.json 的 JSON 格式、重复字段和字段类型")
	}
	if _, legacy := file.Global["grants"]; legacy {
		return nil, errors.New("请将 config.json 中的 grants 移到独立的 grants.json，不可同时保留")
	}
	if f.grants != nil {
		var g grantFile
		if err := json.Unmarshal(f.grants, &g, json.RejectUnknownMembers(true)); err != nil || g.Grants == nil {
			return nil, errors.New("grants.json 须只含按工具名授权的 grants 对象，请核对格式和重复字段")
		}
		cfg.Grants = g.Grants
	}
	if err := cfg.Policy.Validate(); err != nil {
		return nil, err
	}
	return cfg, cfg.validate(talk, file.replyFields)
}

func (cfg *Config) validate(talk bool, replies replyFields) error {
	if cfg.Owner <= 0 || cfg.Model == "" || cfg.Models[cfg.Model] == "" || len(cfg.Names) == 0 || slices.ContainsFunc(cfg.Names, func(n string) bool { return strings.TrimSpace(n) == "" }) {
		return errors.New("请核对 owner、models、model 和 names")
	}
	for name, model := range cfg.Models {
		if strings.TrimSpace(name) == "" || strings.TrimSpace(model) == "" {
			return errors.New("模型名和型号不能为空")
		}
	}
	for i, id := range cfg.Groups {
		if id <= 0 || slices.Contains(cfg.Groups[:i], id) {
			return errors.New("群号须为正数且不能重复")
		}
	}
	if cfg.Life != "" && (!strings.HasPrefix(cfg.Life, "gpt-") || !strings.HasSuffix(cfg.Life, "[max]")) {
		return errors.New("自主生活需要 Codex Max，请核对 life")
	}
	if !talk && (cfg.URL == "" || cfg.Token == "") {
		return errors.New("缺少 QQ 连接地址或令牌")
	}
	cfg.Heavy = cmp.Or(cfg.Heavy, cfg.Models[cfg.Model])
	cfg.Worker = cmp.Or(cfg.Worker, cfg.Heavy)
	if cfg.Planner != "" && cfg.Planner != capabilities.PlannerModel {
		return errors.New("核心规划需要 Neon xhigh，请核对 planner")
	}
	if replies.Overrides == nil {
		return errors.New("groupOverrides 须为按群号设置的对象")
	}
	cfg.replies = map[int64]pace{0: {}}
	for _, setting := range replySpecs {
		cfg.replies[0][setting.key] = setting.initial
	}
	if err := cfg.replies[0].read(replies.Global); err != nil {
		return err
	}
	cfg.overrides = map[int64]pace{}
	for key, values := range replies.Overrides {
		id, err := strconv.ParseInt(key, 10, 64)
		if err != nil || strconv.FormatInt(id, 10) != key || !slices.Contains(cfg.Groups, id) || values == nil {
			return errors.New("请核对 groupOverrides 的群号和内容")
		}
		over := pace{}
		if err := over.read(values); err != nil {
			return err
		}
		if len(over) > 0 {
			cfg.overrides[id] = over
			cfg.replies[id] = maps.Clone(cfg.replies[0])
			maps.Copy(cfg.replies[id], over)
		}
	}
	return nil
}

func (c *Chat) config() *Config { return c.bot.current.Load() }

func (r *Runtime) policy() capabilities.Policy { return r.refresh().Policy }

func (r *Runtime) refresh() *Config {
	old := r.current.Load()
	if data, err := readConfigFiles(r.home); err == nil && old.fault == nil && old.source.same(data) {
		return old
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.reload()
}

// 持锁后重读，避免用旧文件覆盖同时发生的 /config。
func (r *Runtime) reload() *Config {
	old := r.current.Load()
	data, err := readConfigFiles(r.home)
	var next *Config
	if err == nil {
		next, err = data.parse(r.talk)
		if err == nil && next.Owner != old.Owner {
			err = errOwner
		}
	}
	if err != nil {
		err = fmt.Errorf("配置未生效：%w", err)
		if old.fault != nil && data.same(old.source) && old.fault.Error() == err.Error() {
			return old
		}
		// 回复设置写错不影响原授权。授权无法证明未变时，立即暂停资源访问。
		bad := *old
		bad.source, bad.fault = data, err
		notice := "。保留上次聊天设置。"
		if next == nil || next.Owner != old.Owner || !reflect.DeepEqual(next.Policy, old.Policy) {
			bad.Grants, bad.Env = nil, nil
			notice += "资源权限已暂停。"
		}
		r.privateInbox().Push(message{Outgoing: bad.fault.Error() + notice})
		next = &bad
	} else if old.fault != nil {
		r.privateInbox().Push(message{Outgoing: "配置已恢复。"})
	}
	r.publish(next)
	return next
}

func (r *Runtime) publish(next *Config) {
	old := r.current.Load()
	next.startup = old.startup
	next.changed = make(chan struct{})
	r.current.Store(next)
	close(old.changed)
}

// 与重读共用 r.mu。只替换本次指定的文件，两份配置均未变化才能写入。
func (r *Runtime) saveConfig(name string, value any) (*Config, error) {
	data, err := json.Marshal(value, json.Deterministic(true), jsontext.WithIndent("  "))
	if err != nil {
		return nil, err
	}
	data = append(data, '\n')
	old := r.current.Load().source
	files := old
	if name == "config.json" {
		files.main = data
	} else {
		files.grants = data
	}
	next, err := files.parse(r.talk)
	if err != nil {
		return nil, err
	}
	tmp, err := os.CreateTemp(r.home, ".config-*")
	if err != nil {
		return nil, err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(data)
	if err = errors.Join(err, tmp.Close()); err != nil {
		return nil, err
	}
	if latest, err := readConfigFiles(r.home); err != nil || !latest.same(old) {
		return nil, errors.New("配置文件刚有改动，未覆盖，请重新确认设置")
	}
	if err = os.Rename(tmp.Name(), filepath.Join(r.home, name)); err != nil {
		return nil, err
	}
	r.publish(next)
	return next, nil
}

// 只匹配一整句明确授权，提问和转述按普通聊天处理。
var networkOrder = regexp.MustCompile(`^(允许|撤销)[ \t]*([a-z][a-z0-9_]{0,47})[ \t]*联网(?:权限)?[。!！]?$`)

func commandFields(text string) []string {
	if match := networkOrder.FindStringSubmatch(text); match != nil {
		action := "/grant"
		if match[1] == "撤销" {
			action = "/revoke"
		}
		return []string{action, match[2], "network"}
	}
	return strings.Fields(text)
}

func grantCommand(cmd []string) bool {
	return len(cmd) > 0 && (cmd[0] == "/grant" || cmd[0] == "/revoke" || cmd[0] == "/grants")
}

func (r *Runtime) toolGrants(cfg *Config, cmd []string) string {
	const usage = "本人私聊发「允许 reader 联网」或「撤销 reader 联网」。其他权限用 /grant reader storage、/revoke reader storage，查看用 /grants reader。"
	if cfg.fault != nil {
		return cfg.fault.Error()
	}
	if len(cmd) < 2 || !cfg.ValidName(cmd[1]) {
		return usage
	}
	name := cmd[1]
	current := cfg.Grants[name]
	show := func(values []string) string {
		return name + " 当前授权：" + cmp.Or(strings.Join(values, "、"), "无")
	}
	if cmd[0] == "/grants" && len(cmd) == 2 {
		return show(current)
	}
	if len(cmd) < 3 || cmd[0] == "/grants" {
		return usage
	}
	// 旧快照可能仍被后台任务读取。
	next := slices.Clone(current)
	for _, perm := range cmd[2:] {
		i := slices.Index(next, perm)
		if cmd[0] == "/grant" && i < 0 {
			next = append(next, perm)
		} else if cmd[0] == "/revoke" && i >= 0 {
			next = slices.Delete(next, i, i+1)
		}
	}
	if slices.Equal(current, next) {
		return "无需修改，" + show(current)
	}
	grants := maps.Clone(cfg.Grants)
	if len(next) == 0 {
		delete(grants, name)
	} else {
		grants[name] = next
	}
	if _, err := r.saveConfig("grants.json", grantFile{Grants: grants}); err != nil {
		return "未生效，" + err.Error()
	}
	return "已保存，" + show(next)
}
