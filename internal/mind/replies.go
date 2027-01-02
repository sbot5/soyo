package mind

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
)

type pace map[string]int

const maxToolWait = time.Hour

const maxSeconds = math.MaxInt64 / int(time.Second)

type replySpec struct {
	key, unit         string
	initial, min, max int
	zeroOff           bool
}

var replySpecs = []replySpec{
	{"chime", "分钟", 0, 0, math.MaxInt64 / int(time.Minute), true},
	{"chimeMessages", "条", 15, 1, maxSeconds, false},
	{"quietSeconds", "秒", 45, 1, maxSeconds, false},
	{"followupSeconds", "秒", 60, 0, maxSeconds, true},
	{"toolTimeoutSeconds", "秒", 300, 1, int(maxToolWait / time.Second), false},
}

func (p pace) read(values settings) error {
	for key, raw := range values {
		n, err := replyNumber(key, string(raw))
		if err != nil {
			return err
		}
		p[key] = n
	}
	return nil
}

func (cfg *Config) pace(id int64) pace {
	if p := cfg.replies[id]; p != nil {
		return p
	}
	return cfg.replies[0]
}

func (p pace) toolTimeout() time.Duration {
	return time.Duration(p["toolTimeoutSeconds"]) * time.Second
}

func (p pace) String() string {
	return fmt.Sprintf("chime=%d 分钟，chimeMessages=%d 条，quietSeconds=%d 秒，followupSeconds=%d 秒，toolTimeoutSeconds=%d 秒", p["chime"], p["chimeMessages"], p["quietSeconds"], p["followupSeconds"], p["toolTimeoutSeconds"])
}

func replyNumber(key, text string) (int, error) {
	i := slices.IndexFunc(replySpecs, func(s replySpec) bool { return s.key == key })
	if i < 0 {
		return 0, errors.New("未知设置，请检查拼写。回复参数只可设置 chime、chimeMessages、quietSeconds、followupSeconds 和 toolTimeoutSeconds")
	}
	setting := replySpecs[i]
	n, err := strconv.Atoi(text)
	if err != nil || n < setting.min || n > setting.max {
		return 0, fmt.Errorf("%s 须为 %d 到 %d 的整数", key, setting.min, setting.max)
	}
	return n, nil
}

// 仅更新本人的这一个设置。保留原文件中其他字段，包括连接凭据。
func (r *Runtime) edit(id int64, key, value string) (*Config, error) {
	file := replyFields{Overrides: map[string]settings{}}
	if err := json.Unmarshal(r.current.Load().source.main, &file); err != nil {
		return nil, err
	}
	group := strconv.FormatInt(id, 10)
	target := file.Global
	if id != 0 {
		target = file.Overrides[group]
		if target == nil {
			target = settings{}
			file.Overrides[group] = target
		}
	}
	if id != 0 && value == "default" {
		if _, ok := target[key]; !ok {
			return nil, errors.New("没有这项群覆盖")
		}
		delete(target, key)
		if len(target) == 0 {
			delete(file.Overrides, group)
		}
	} else {
		n, err := replyNumber(key, value)
		if err != nil {
			return nil, err
		}
		target[key] = []byte(strconv.Itoa(n))
	}
	return r.saveConfig("config.json", file)
}

const configHelp = `配置说明

参数含义：
- chime：主动插话最小间隔（分钟，0 为关闭，默认 0）
- chimeMessages：主动插话前至少积累的群消息数（条，默认 15）
- quietSeconds：主动插话前群聊需安静的时长（秒，默认 45）
- followupSeconds：回复后同一人免叫名续聊窗口（秒，0 为关闭，默认 60）
- toolTimeoutSeconds：显式超时工具的时长上限（1~3600 秒，默认 300；未声明超时的工具沿用 90 秒）

修改用法：
- /config：查看完整配置
- /config <群序号>：查看单群配置
- /config <参数> <值>：修改全局配置（如 /config chime 180）
- /config <群序号> <参数> <值>：修改指定群覆盖（如 /config 2 chime 0）
- /config <群序号> <参数> default：取消指定群覆盖，恢复继承全局
- /reload：重新检查并重载配置文件

生效说明：
- 回复参数修改后立即生效；工具与授权按需重读
- 群列表、模型、QQ 连接和生活设置须重启后生效`

func formatPace(title string, p, over pace) string {
	var b strings.Builder
	b.WriteString(title)
	for _, s := range replySpecs {
		v := p[s.key]
		fmt.Fprintf(&b, "\n%s：%d %s", s.key, v, s.unit)
		if s.zeroOff && v == 0 {
			b.WriteString("（关闭）")
		}
		if _, ok := over[s.key]; ok {
			b.WriteString(" [覆盖]")
		}
	}
	return b.String()
}

func (cfg *Config) configNodes() []string {
	nodes := make([]string, 0, 2+len(cfg.Groups))
	nodes = append(nodes, configHelp, formatPace("全局配置", cfg.pace(0), nil))
	for i, g := range cfg.Groups {
		over := cfg.overrides[g]
		status := "沿用全局"
		if len(over) > 0 {
			status = fmt.Sprintf("含 %d 项覆盖", len(over))
		}
		title := fmt.Sprintf("第 %d 群（%d）（%s）", i+1, g, status)
		nodes = append(nodes, formatPace(title, cfg.pace(g), over))
	}
	return nodes
}

func (r *Runtime) configure(cmd []string) (string, []string) {
	const usage = "私聊用 /config 查看，/config chime 180 修改全局，/config 2 chime 0 修改第 2 群，/config 2 chime default 取消覆盖。工具和授权按需重读，群、模型、QQ 连接和生活设置重启后生效。"
	r.mu.Lock()
	defer r.mu.Unlock()
	cfg := r.reload()
	switch {
	case grantCommand(cmd):
		return r.toolGrants(cfg, cmd), nil
	case cmd[0] == "/reload":
		if len(cmd) != 1 {
			return usage, nil
		}
		if cfg.fault != nil {
			return cfg.fault.Error(), nil
		}
		return "已重读工具授权和回复设置，全局　" + cfg.pace(0).String(), nil
	case len(cmd) == 1:
		return "", cfg.configNodes()
	}
	id := int64(0)
	where := "全局"
	if len(cmd) == 2 || len(cmd) == 4 {
		i, err := strconv.Atoi(cmd[1])
		if err != nil || i < 1 || i > len(cfg.Groups) {
			return "请用 /config 查看群序号", nil
		}
		id = cfg.Groups[i-1]
		where = fmt.Sprintf("第 %d 群", i)
		cmd = cmd[1:]
	}
	if len(cmd) == 1 {
		return where + "　" + cfg.pace(id).String(), nil
	}
	if len(cmd) != 3 {
		return usage, nil
	}
	if cfg.fault != nil {
		return cfg.fault.Error(), nil
	}
	next, err := r.edit(id, cmd[1], cmd[2])
	if err != nil {
		return "未生效，" + err.Error(), nil
	}
	return "已保存，" + where + "　" + next.pace(id).String(), nil
}
