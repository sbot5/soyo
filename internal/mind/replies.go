package mind

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync/atomic"
	"time"
)

// 只有主人私聊主会话能换整份配置，其他聊天只读。关闭旧通知会让正在等待的群重算插话时间。
type pace map[string]int

const maxDrawWait = time.Hour

var replyDefaults = pace{"chime": 0, "chimeMessages": 15, "quietSeconds": 45, "followupSeconds": 60, "drawTimeoutSeconds": 300}

type replies struct {
	source, fixed []byte
	global        pace
	groups        map[int64]pace
	changed       chan struct{}
}

func (r *replies) value(id int64, key string) int {
	if n, ok := r.groups[id][key]; ok {
		return n
	}
	return r.global[key]
}

func (c *Chat) drawTimeout() time.Duration {
	return time.Duration(c.replies.Load().value(c.Group, "drawTimeoutSeconds")) * time.Second
}

func (r *replies) show(id int64) string {
	return fmt.Sprintf("chime=%d 分钟，chimeMessages=%d 条，quietSeconds=%d 秒，followupSeconds=%d 秒，drawTimeoutSeconds=%d 秒", r.value(id, "chime"), r.value(id, "chimeMessages"), r.value(id, "quietSeconds"), r.value(id, "followupSeconds"), r.value(id, "drawTimeoutSeconds"))
}

type rawFields = map[string]json.RawMessage

func replyNumber(key, text string) (int, error) {
	if _, ok := replyDefaults[key]; !ok {
		return 0, errors.New("只可设置 chime、chimeMessages、quietSeconds、followupSeconds 和 drawTimeoutSeconds")
	}
	min, max := 0, math.MaxInt64/int(time.Second)
	if key == "chime" {
		max = math.MaxInt64 / int(time.Minute)
	}
	if key == "chimeMessages" || key == "quietSeconds" {
		min = 1
	}
	if key == "drawTimeoutSeconds" {
		min, max = 1, int(maxDrawWait/time.Second)
	}
	n, err := strconv.Atoi(text)
	if err != nil || n < min || n > max {
		return 0, fmt.Errorf("%s 须为 %d 到 %d 的整数", key, min, max)
	}
	return n, nil
}

func readReplies(data []byte, groups []int64) (*replies, error) {
	var file rawFields
	if json.Unmarshal(data, &file) != nil || file == nil {
		return nil, errors.New("config.json 格式错误")
	}
	r := &replies{source: data, global: maps.Clone(replyDefaults), groups: map[int64]pace{}, changed: make(chan struct{})}
	for k := range replyDefaults {
		if v, ok := file[k]; ok {
			n, err := replyNumber(k, string(v))
			if err != nil {
				return nil, err
			}
			r.global[k] = n
			delete(file, k)
		}
	}
	if v, ok := file["groupOverrides"]; ok {
		var overrides map[string]rawFields
		if json.Unmarshal(v, &overrides) != nil || overrides == nil {
			return nil, errors.New("groupOverrides 须为按群号设置的对象")
		}
		for group, settings := range overrides {
			id, err := strconv.ParseInt(group, 10, 64)
			if err != nil || strconv.FormatInt(id, 10) != group || !slices.Contains(groups, id) || settings == nil {
				return nil, errors.New("请核对 groupOverrides 的群号和内容")
			}
			r.groups[id] = pace{}
			for k, v := range settings {
				n, err := replyNumber(k, string(v))
				if err != nil {
					return nil, err
				}
				r.groups[id][k] = n
			}
		}
		delete(file, "groupOverrides")
	}
	fixed, err := json.Marshal(file)
	r.fixed = fixed
	return r, err
}

func (c *Config) InitReplies(data []byte) error {
	r, err := readReplies(data, c.Groups)
	if err != nil {
		return err
	}
	c.replies = new(atomic.Pointer[replies])
	c.replies.Store(r)
	return nil
}

func (r *replies) edit(id int64, key, value string) ([]byte, error) {
	p := r.global
	if id != 0 {
		if r.groups[id] == nil {
			r.groups[id] = pace{}
		}
		p = r.groups[id]
	}
	if id != 0 && value == "default" {
		if _, ok := p[key]; !ok {
			return nil, errors.New("没有这项群覆盖")
		}
		delete(p, key)
		if len(p) == 0 {
			delete(r.groups, id)
		}
	} else {
		n, err := replyNumber(key, value)
		if err != nil {
			return nil, err
		}
		p[key] = n
	}
	var file rawFields
	if err := json.Unmarshal(r.fixed, &file); err != nil {
		return nil, err
	}
	for k, n := range r.global {
		file[k] = json.RawMessage(strconv.Itoa(n))
	}
	if len(r.groups) > 0 {
		b, err := json.Marshal(r.groups)
		if err != nil {
			return nil, err
		}
		file["groupOverrides"] = b
	}
	return json.MarshalIndent(file, "", "  ")
}

func (c *Chat) configure(cmd []string) (string, error) {
	const usage = "私聊用 /config 查看，/config chime 180 修改全局，/config 2 chime 0 修改第 2 群，/config 2 chime default 取消覆盖。手改文件后发 /reload。"
	old := c.replies.Load()
	id := int64(0)
	where := "全局"
	reload := cmd[0] == "/reload"
	if reload && len(cmd) != 1 {
		return usage, nil
	}
	if !reload {
		if len(cmd) == 2 || len(cmd) == 4 {
			i, err := strconv.Atoi(cmd[1])
			if err != nil || i < 1 || i > len(c.Groups) {
				return "请用 /config 查看群序号", nil
			}
			id = c.Groups[i-1]
			where = fmt.Sprintf("第 %d 群", i)
			cmd = cmd[1:]
		}
		if len(cmd) == 1 {
			text := where + "　" + old.show(id)
			if id == 0 {
				for i, g := range c.Groups {
					text += fmt.Sprintf("\n第 %d 群（%d）　%s", i+1, g, old.show(g))
				}
				text += "\n" + usage
			}
			return text, nil
		}
		if len(cmd) != 3 {
			return usage, nil
		}
	}
	path := filepath.Join(c.Home, "config.json")
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	if !reload && !bytes.Equal(data, old.source) {
		return "配置文件有改动，请先发 /reload", nil
	}
	next, err := readReplies(data, c.Groups)
	if err != nil {
		return "未生效，" + err.Error(), nil
	}
	if !bytes.Equal(old.fixed, next.fixed) {
		return "未生效，回复和绘图设置以外的配置有改动，需要重启", nil
	}
	answer := "已重载"
	if !reload {
		b, err := next.edit(id, cmd[1], cmd[2])
		if err != nil {
			return "未生效，" + err.Error(), nil
		}
		next.source = append(b, '\n')
		tmp, err := os.CreateTemp(c.Home, ".config-*")
		if err != nil {
			return "", err
		}
		defer os.Remove(tmp.Name())
		_, err = tmp.Write(next.source)
		if err = errors.Join(err, tmp.Close()); err != nil {
			return "", err
		}
		if err = os.Rename(tmp.Name(), path); err != nil {
			return "", err
		}
		answer = "已保存"
	}
	c.replies.Store(next)
	close(old.changed)
	return answer + "，" + where + "　" + next.show(id), nil
}
