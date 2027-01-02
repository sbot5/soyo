package mind

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"math"
	"strconv"
	"time"
)

type pace map[string]int

const maxToolWait = time.Hour

const maxSeconds = math.MaxInt64 / int(time.Second)

var replySettings = map[string]struct{ initial, min, max int }{
	"chime":              {0, 0, math.MaxInt64 / int(time.Minute)},
	"chimeMessages":      {15, 1, maxSeconds},
	"quietSeconds":       {45, 1, maxSeconds},
	"followupSeconds":    {60, 0, maxSeconds},
	"toolTimeoutSeconds": {300, 1, int(maxToolWait / time.Second)},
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
	setting, ok := replySettings[key]
	if !ok {
		return 0, errors.New("未知设置，请检查拼写。回复参数只可设置 chime、chimeMessages、quietSeconds、followupSeconds 和 toolTimeoutSeconds")
	}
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

func (r *Runtime) configure(cmd []string) string {
	const usage = "私聊用 /config 查看，/config chime 180 修改全局，/config 2 chime 0 修改第 2 群，/config 2 chime default 取消覆盖。工具和授权按需重读，群、模型、QQ 连接和生活设置重启后生效。"
	r.mu.Lock()
	defer r.mu.Unlock()
	cfg := r.reload()
	switch {
	case grantCommand(cmd):
		return r.toolGrants(cfg, cmd)
	case cmd[0] == "/reload":
		if len(cmd) != 1 {
			return usage
		}
		if cfg.fault != nil {
			return cfg.fault.Error()
		}
		return "已重读工具授权和回复设置，全局　" + cfg.pace(0).String()
	}
	id := int64(0)
	where := "全局"
	if len(cmd) == 2 || len(cmd) == 4 {
		i, err := strconv.Atoi(cmd[1])
		if err != nil || i < 1 || i > len(cfg.Groups) {
			return "请用 /config 查看群序号"
		}
		id = cfg.Groups[i-1]
		where = fmt.Sprintf("第 %d 群", i)
		cmd = cmd[1:]
	}
	if len(cmd) == 1 {
		text := where + "　" + cfg.pace(id).String()
		if id == 0 {
			for i, g := range cfg.Groups {
				text += fmt.Sprintf("\n第 %d 群（%d）　%s", i+1, g, cfg.pace(g))
			}
			text += "\n" + usage
		}
		return text
	}
	if len(cmd) != 3 {
		return usage
	}
	if cfg.fault != nil {
		return cfg.fault.Error()
	}
	next, err := r.edit(id, cmd[1], cmd[2])
	if err != nil {
		return "未生效，" + err.Error()
	}
	return "已保存，" + where + "　" + next.pace(id).String()
}
