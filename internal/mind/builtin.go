package mind

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/sbot5/soyo/internal/capabilities"
	"github.com/sbot5/soyo/internal/infra"
	"github.com/sbot5/soyo/internal/memory"
)

// 内置命令在所有会话中保留，包括当前菜单里不可见的命令。
var builtinNames = []string{"remember", "recall", "keep", "work", "jobs", "upgrade", "fault", "rooms", "share", "routine", "develop", "prepare_core"}

// 内置工具在入口解析参数。业务函数直接使用自己的类型。
func arguments[T any](do func(context.Context, T) (string, error)) func(context.Context, json.RawMessage) (string, error) {
	return func(ctx context.Context, data json.RawMessage) (string, error) {
		var a T
		if err := json.Unmarshal(data, &a); err != nil {
			return "", err
		}
		return do(ctx, a)
	}
}

// ownerTools 是替本人干活的工具，私聊和群里都有，只在他开口的那一轮能用。
func (c *Chat) ownerTools() []capabilities.Tool {
	jobs := c.bot.jobs
	tool := func(name, about, props string, do func(context.Context, json.RawMessage) (string, error)) capabilities.Tool {
		denied := "只有本人能派活和管理任务。建议有用的话，可以请对方联系维护我的人来授权"
		if name == "keep" {
			denied = ""
		}
		return capabilities.Tool{Name: name, Description: about, Audience: "owner", Denied: denied, Input: json.RawMessage(`{"type":"object","properties":{` + props + `}}`), Do: do}
	}
	return []capabilities.Tool{
		tool("keep", "把最近那张图存成你的表情，name 是表情名，同名的会换掉。", `"name":{"type":"string"}`, arguments(c.keep)),
		tool("work", "改代码、开发或修复工具先问本人，只有本人明确同意这件事才能开工。只同意开发而未授权发布时传 hold=true。提议、转述和沉默都不算同意。本人交办的实施任务必须从一开始用独立工作会话，不在聊天里执行。task 只写必要背景、要求和授权。开发工具必填 tool 和用途 task，给原例和相邻用法 examples，每例含 input 和预期文字片段 want。只给不含私人信息的必要样例。独立验收和审查通过后自动发布，先别推填 hold，只看方案填 plan。补话传原 id，保留原先限制。本人明确放行已验版本或要求续接未完成的安装，只传 id 和 hold=false，不填 task。其他任务不填 tool。报告由程序直接私发，不要复述。", developArgs+`,"id":{"type":"integer"},"hold":{"type":"boolean"},"plan":{"type":"boolean"}`, arguments(func(ctx context.Context, o capabilities.Order) (string, error) {
			var pictures []infra.Block
			if c.media.request.User == c.Owner && c.media.picture.Data != nil && o.Tool == "" {
				pictures = []infra.Block{c.media.picture}
			}
			return jobs.Work(ctx, c.Group, o, pictures)
		})),
		tool("jobs", "查看后台进度。私聊能查全部，群里只查本群。传 id 查一单的结果和未完成项，传 stop 编号叫停。", `"id":{"type":"integer"},"stop":{"type":"integer"}`, arguments(func(_ context.Context, a struct{ ID, Stop int }) (string, error) {
			return jobs.Progress(c.Group, a.ID, a.Stop)
		})),
		tool("upgrade", "本人明确同意后才改你自己的核心程序，未授权推送传 hold=true，试跑通过后给本人私聊发候选版，只有本人确认才上线。工具能解决就用 work 并填 tool。先传 task 写清想改成什么样，Neon 去读代码出方案。程序会私发方案和候选版，不要复述。他点头了再传方案的 id，Codex 才动手，他想改方案就用 work 补话。他一开始就说直接做，就带上 go 直接开发，仍需本人确认上线。他说先别推 GitHub，就带上 hold。", `"task":{"type":"string"},"id":{"type":"integer"},"go":{"type":"boolean"},"hold":{"type":"boolean"}`, arguments(func(_ context.Context, o capabilities.Upgrade) (string, error) {
			return jobs.Upgrade(c.Group, o)
		})),
	}
}

func (c *Chat) keep(_ context.Context, o struct{ Name string }) (string, error) {
	if !memory.ValidName(o.Name) {
		return "", fmt.Errorf("表情名不能空着，也不能带路径")
	}
	if c.image.Data == nil {
		return "", fmt.Errorf("还没收到图")
	}
	if old, ok := c.stickers[o.Name]; ok {
		if err := os.Remove(old); err != nil {
			return "", err
		}
	}
	path := filepath.Join(c.Home, "stickers", o.Name+"."+strings.TrimPrefix(c.image.MIME, "image/"))
	return "存好了", os.WriteFile(path, c.image.Data, 0600)
}

const developArgs = `"tool":{"type":"string"},"task":{"type":"string"},"examples":{"type":"array","items":{"type":"object","properties":{"input":{"type":"object"},"image":{"type":"boolean","description":"提供合成参考图"},"frames":{"type":"boolean","description":"核对可解码的视频帧"},"want":{"type":"array","items":{"type":"string"}},"files":{"type":"array","items":{"enum":["image","record","forward"]}}},"required":["input","want"]}}`

func (r *Runtime) fault(group int64) capabilities.Tool {
	return capabilities.Tool{Name: "fault", Audience: "everyone", Description: "核查已有工具故障。只传名称，不传群友的话。只实跑维护者登记的样例，复现后仅询问本人是否修复。", Input: json.RawMessage(`{"type":"object","properties":{"tool":{"type":"string"}},"required":["tool"],"additionalProperties":false}`),
		Do: arguments(func(ctx context.Context, a struct{ Tool string }) (string, error) {
			failed, err := r.jobs.CheckFault(ctx, group, a.Tool)
			if err != nil && group != 0 && err != capabilities.ErrActive {
				return "", errors.New("缺少可核对的公开样例或实跑未完成，没发起修复")
			}
			if err != nil {
				return "", err
			}
			if !failed {
				r.askedRepair.Delete(a.Tool)
				return "原例和相邻用法都通过了，未复现，没派工", nil
			}
			question := "工具 " + a.Tool + " 的登记样例没通过。要我修一下吗？"
			if group == 0 {
				return "已复现，没派工。请问本人：" + question, nil
			}
			if _, asked := r.askedRepair.LoadOrStore(a.Tool, true); asked {
				return "已复现，已提议过，没重复打扰本人", nil
			}
			if !r.privateInbox().Push(message{Outgoing: question}) {
				r.askedRepair.Delete(a.Tool)
				return "", errors.New("已复现，没联系到本人，没派工")
			}
			return "已复现，已向本人提议，尚未派工", nil
		})}
}
