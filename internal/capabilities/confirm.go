package capabilities

import (
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"
)

func (t Tool) validateConfirm() error {
	if t.has("identity") && t.has("storage") && len(t.Confirm) == 0 {
		return errors.New("同时使用 identity 和 storage 须声明 confirm")
	}
	used := map[string]bool{}
	for action, rule := range t.Confirm {
		arg := rule.Argument
		if action == "" || action != strings.TrimSpace(action) || len(rule.Phrases) == 0 ||
			arg != strings.TrimSpace(arg) || strings.EqualFold(arg, "source") || strings.EqualFold(arg, "action") {
			return fmt.Errorf("confirm 的动作、口令或参数无效：%q", action)
		}
		for _, phrase := range rule.Phrases {
			if phrase == "" || phrase != strings.TrimSpace(phrase) || strings.ContainsAny(phrase, "\r\n") || used[phrase] {
				return fmt.Errorf("confirm 口令无效或重复：%q", phrase)
			}
			used[phrase] = true
		}
	}
	return nil
}

func (t Tool) checkRequest(raw json.RawMessage, direct func(int64) string) error {
	if len(t.Confirm) == 0 {
		return nil
	}
	// 按工具实际读取的键核对，不能把 Action 和 action 合并。
	var args map[string]json.RawMessage
	var action string
	if jsonv2.Unmarshal(raw, &args) != nil || json.Unmarshal(args["action"], &action) != nil || action == "" || action != strings.TrimSpace(action) {
		return errors.New("请按清单填写 action")
	}
	rule, ok := t.Confirm[action]
	if !ok {
		for name := range t.Confirm {
			if strings.EqualFold(action, name) {
				return errors.New("请按清单填写 action，注意大小写")
			}
		}
		for key := range args {
			if strings.EqualFold(key, "source") || key != "action" && strings.EqualFold(key, "action") {
				return errors.New("请核对动作和消息号，只有需要本人确认的动作才能带消息号")
			}
		}
		return nil
	}
	var source int64
	var value string
	example := rule.Phrases[0]
	valid := len(args) == 2
	if arg := rule.Argument; arg != "" {
		example += " <" + arg + ">"
		valid = len(args) == 3 && json.Unmarshal(args[arg], &value) == nil && strings.TrimSpace(value) != "" && !strings.ContainsAny(value, "\r\n")
	}
	if valid && direct != nil && json.Unmarshal(args["source"], &source) == nil && source != 0 && rule.matches(direct(source), value) {
		return nil
	}
	return fmt.Errorf("请本人单独发「%s」，不要引用或转发。", example)
}

func (rule Confirmation) matches(text, value string) bool {
	if rule.Argument == "" {
		return slices.Contains(rule.Phrases, strings.TrimRight(text, "。！!"))
	}
	value = strings.ReplaceAll(value, "＃", "#")
	for _, phrase := range rule.Phrases {
		rest, ok := strings.CutPrefix(text, phrase)
		if !ok {
			continue
		}
		rest = strings.ReplaceAll(strings.TrimLeft(rest, " ：:"), "＃", "#")
		if end, ok := strings.CutPrefix(rest, value); ok && (end == "" || end == "。" || end == "！" || end == "!") {
			return true
		}
	}
	return false
}
