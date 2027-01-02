package mind

import (
	"bytes"
	"cmp"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"reflect"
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

	replies map[int64]pace
	source  []byte
	changed chan struct{}
	fault   error
}

type settings = map[string]jsontext.Value

// 读配置时只收集回复设置。修改时保留其余字段的原始 JSON 值。
type replyFields struct {
	Overrides map[string]settings `json:"groupOverrides,omitempty"`
	Global    settings            `json:",embed"`
}

var errOwner = errors.New("此数据目录已绑定原主人，换主人请使用独立的 SOYO_HOME")

func configFile(home string) ([]byte, error) {
	return capabilities.ReadTrusted(filepath.Join(home, "config.json"))
}

func ReadConfig(home string, talk bool) (*Config, error) {
	data, err := configFile(home)
	if err != nil {
		return nil, err
	}
	return parseConfig(data, talk)
}

func parseConfig(data []byte, talk bool) (*Config, error) {
	cfg := &Config{source: data}
	cfg.Grants = map[string][]string{}
	cfg.Builtins = builtinNames
	// 余下的顶层键只能是回复设置，和群覆盖共用同一份白名单。
	file := struct {
		*Config
		replyFields
	}{Config: cfg, replyFields: replyFields{Overrides: map[string]settings{}}}
	if err := json.Unmarshal(data, &file); err != nil || file.Config == nil {
		return nil, errors.New("请核对 JSON 格式、重复字段和字段类型")
	}
	if cfg.Grants == nil {
		return nil, errors.New("grants 须为按工具名授权的对象")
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
	for k, setting := range replySettings {
		cfg.replies[0][k] = setting.initial
	}
	if err := cfg.replies[0].read(replies.Global); err != nil {
		return err
	}
	for key, values := range replies.Overrides {
		id, err := strconv.ParseInt(key, 10, 64)
		if err != nil || strconv.FormatInt(id, 10) != key || !slices.Contains(cfg.Groups, id) || values == nil {
			return errors.New("请核对 groupOverrides 的群号和内容")
		}
		cfg.replies[id] = maps.Clone(cfg.replies[0])
		if err = cfg.replies[id].read(values); err != nil {
			return err
		}
	}
	return nil
}

func (c *Chat) config() *Config { return c.bot.current.Load() }

func (r *Runtime) policy() capabilities.Policy { return r.refresh().Policy }

func (r *Runtime) refresh() *Config {
	old := r.current.Load()
	if data, err := configFile(r.home); err == nil && bytes.Equal(old.source, data) {
		return old
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.reload()
}

// 持锁后重读，避免用旧文件覆盖同时发生的 /config。
func (r *Runtime) reload() *Config {
	old := r.current.Load()
	data, err := configFile(r.home)
	var next *Config
	if err == nil {
		next, err = parseConfig(data, r.talk)
		if err == nil && next.Owner != old.Owner {
			err = errOwner
		}
	}
	if err != nil {
		if old.fault != nil && bytes.Equal(data, old.source) {
			return old
		}
		// 回复设置写错不影响原授权。授权无法证明未变时，立即暂停资源访问。
		bad := *old
		bad.source, bad.fault = data, fmt.Errorf("config.json 未生效：%w", err)
		notice := "。保留上次聊天设置。"
		if next == nil || next.Owner != old.Owner || !reflect.DeepEqual(next.Policy, old.Policy) {
			bad.Grants, bad.Env = nil, nil
			notice += "资源权限已暂停。"
		}
		r.privateInbox().Push(message{Outgoing: bad.fault.Error() + notice})
		next = &bad
	} else if old.fault != nil {
		r.privateInbox().Push(message{Outgoing: "config.json 配置已恢复。"})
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
