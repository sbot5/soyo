package mind

import (
	"context"
	"errors"
	"log"
	"strings"
	"time"

	"github.com/sbot5/soyo/internal/capabilities"
	"github.com/sbot5/soyo/internal/infra"
	"github.com/sbot5/soyo/internal/memory"
)

var AnswerTime = 25 * time.Second

const finishSearch = "停止查询，不再调用工具。用已有线索直接回答刚才的问题，没查实就直说，不重复已经发过的内容。"

func (c *Chat) controls(ctx context.Context) {
	for {
		m, ok := c.in.takeControl(ctx)
		if !ok {
			break
		}
		if e := c.accept(ctx, m); e != nil {
			log.Print(e)
		}
	}
}

// 工具和结果解读耗时较长时，聊天主循环仍能响应 /model 和 /back。
func (c *Chat) withControls(ctx context.Context, run func()) {
	done := make(chan struct{})
	go func() { defer close(done); run() }()
	for {
		select {
		case <-done:
			return
		case <-c.in.control:
			c.controls(ctx)
		}
	}
}

// 原生搜索与 MCP 查询共用四次、九十秒的预算。收尾只允许一次。
func (c *Chat) prompt(ctx context.Context, blocks []infra.Block, owner bool) (heard bool, tokens int, err error) {
	const maxQueries = 4
	group := c.Group != 0 && len(c.calls) != 0
	until := time.Now().Add(90 * time.Second)
	deadline, _ := ctx.Deadline()
	var searches chan struct{}
	start := func(input []infra.Block) *capabilities.Run {
		if group {
			searches = make(chan struct{}, maxQueries+1)
		}
		return capabilities.Prompt(c.acp, c.state.ID, c.Group, input, time.Until(deadline), searches)
	}
	r := start(blocks)
	var stop <-chan time.Time
	used, closing, acted, detached := 0, false, false, false
	reply := func(call capabilities.Call, result capabilities.Result) {
		call.Reply <- result
		if !result.Detached {
			return
		}
		// 由原进程回报结果。给模型正常收尾的机会，丢弃它随后生成的答复。
		c.acted = true
		detached, heard, stop = true, true, time.After(AnswerTime)
		if !c.spoke {
			ack := "收到啦，做好就发你。"
			if call.Tool(c.MCP.Load().Tools).IsLookup() {
				ack = "我看看，等我一下。"
			}
			err = errors.Join(err, c.send(ctx, memory.Line{Text: ack, Reply: c.target}))
		}
	}
	for {
		select {
		case <-ctx.Done():
			<-r.Cancel()
			c.acted = c.acted || acted || r.Acted()
			return heard, 0, ctx.Err()
		case <-c.in.control:
			c.controls(ctx)
			continue
		case text, ok := <-r.Speech():
			if !ok {
				c.acted = c.acted || acted || r.Acted()
				tokens, runErr := r.Outcome()
				if change, ok := errors.AsType[infra.SwitchAGY](runErr); ok && acted {
					return heard, tokens, errors.Join(change.Unwrap(), err)
				}
				return heard, tokens, errors.Join(runErr, err)
			}
			if !detached {
				heard = true
				err = errors.Join(err, c.say(ctx, text))
			}
			continue
		case <-searches:
			if detached {
				break
			}
			acted = true
			used++
			if !closing && used <= maxQueries && time.Now().Before(until) {
				if used == maxQueries {
					stop = time.After(AnswerTime)
				} else {
					stop = time.After(time.Until(until))
				}
				continue
			}
		case call := <-c.MCP.Calls:
			if detached {
				call.Reply <- capabilities.Result{Text: "已经接下，只回 [[noreply]]。"}
				break
			}
			acted = true
			if !closing && (!group || !call.Tool(c.MCP.Load().Tools).IsLookup()) {
				if used < maxQueries {
					stop = nil
				}
				reply(call, c.serve(ctx, call, owner))
				continue
			}
			// 同时到达的原生搜索也要计入。
			for range len(searches) {
				<-searches
				used++
			}
			used++
			var result capabilities.Result
			if !closing && used <= maxQueries && time.Now().Before(until) {
				lookup, cancel := context.WithDeadline(ctx, until)
				result = c.serve(lookup, call, owner)
				if result.Detached {
					cancel()
					reply(call, result)
					continue
				}
				if lookup.Err() != nil {
					result = capabilities.Result{}
				}
				cancel()
			}
			if closing || used >= maxQueries || !time.Now().Before(until) {
				result.Text = strings.TrimSpace(result.Text + "\n" + finishSearch)
				if used == maxQueries || stop == nil {
					stop = time.After(AnswerTime)
				}
			} else {
				stop = time.After(time.Until(until))
			}
			call.Reply <- result
			if !closing && used <= maxQueries+1 {
				continue
			}
		case <-stop:
		}

		// 先取消这一轮再复用会话。截止时可能已有完整答复在排队。
		select {
		case <-r.Cancel():
		case <-ctx.Done():
			return heard, 0, ctx.Err()
		}
		if detached || c.forget() || c.state.ID == "" || ctx.Err() != nil || err != nil {
			return heard, 0, errors.Join(err, ctx.Err())
		}
		for text := range r.Speech() {
			heard = true
			err = errors.Join(err, c.say(ctx, text))
		}
		tokens, runErr := r.Outcome()
		if !errors.Is(runErr, context.Canceled) || err != nil {
			return heard, tokens, errors.Join(runErr, err)
		}
		if closing {
			if !c.spoke {
				err = c.say(ctx, "这次没查到能确认的结果，先不猜了。")
			}
			return true, 0, err
		}
		if c.acp.NeedsResume(c.state.ID) {
			id := c.state.ID
			if e := c.prepare(ctx, nil); e != nil {
				return heard, 0, e
			}
			if c.state.ID != id {
				return heard, 0, errors.New("查询会话已失效")
			}
		}
		c.closing = true
		closing, stop = true, time.After(AnswerTime)
		r = start([]infra.Block{{Type: "text", Text: finishSearch}})
	}
}

// 只在本轮直接请求里核对原文，绝不把消息内容交给工具进程。
func (c *Chat) direct(source int64) string {
	if c.Room.View().Hidden[source] || source == 0 {
		return ""
	}
	for _, m := range c.calls {
		if m.ID != source || m.User <= 0 || m.Indirect || m.Quote != "" || m.QuotedID != 0 {
			continue
		}
		text := strings.TrimSpace(m.Written)
		var prefix string
		for _, name := range c.Names {
			if len(name) > len(prefix) && strings.HasPrefix(text, name) {
				prefix = name
			}
		}
		if prefix != "" {
			return strings.TrimLeft(text[len(prefix):], " ,，、:：\n\t")
		}
		return text
	}
	return ""
}

func (c *Chat) serve(ctx context.Context, call capabilities.Call, owner bool) capabilities.Result {
	start := time.Now()
	p := c.media
	tools := c.MCP.Load().Tools
	if ctx.Err() != nil || call.Context.Err() != nil || c.forget() || c.state.ID == "" {
		return capabilities.Result{Text: "消息已撤回，停止处理。"}
	}
	if p.chat.User > 0 {
		direct := map[int64]string{}
		for _, m := range c.calls {
			direct[m.ID] = c.direct(m.ID)
		}
		p.chat.Direct = func(id int64) string { return direct[id] }
	}
	tool := call.Tool(tools)
	if tool.Name == "" {
		return capabilities.Result{Text: "没有工具 " + call.Name}
	}
	run := capabilities.Invocation{Home: c.Home, Policy: c.bot.policy, Owner: owner, Chat: p.chat, Image: p.input, Timeout: c.config().pace(c.Group).toolTimeout()}
	run.Reference = func(ctx context.Context, latest bool) ([]byte, error) {
		return c.referenceImage(ctx, p, call.Arguments, latest)
	}
	var result capabilities.Result
	var err error
	if tool.Do != nil {
		result, err = tool.Run(ctx, call.Arguments, run)
	} else {
		dest := capabilities.ToolResult{Question: capabilities.Clip(p.request.Text), User: p.chat.User, Reference: tool.CanReference() && p.chat.User == p.request.User}
		if c.Group != 0 && len(c.calls) > 0 {
			dest.Target = c.target
		}
		for _, m := range c.calls {
			dest.Sources = append(dest.Sources, m.ID, m.QuotedID)
		}
		for _, l := range []memory.Line{p.original, p.result} {
			if tool.CanReference() && l.ID != 0 {
				dest.Sources = append(dest.Sources, l.ID)
			}
		}
		c.withControls(ctx, func() { result, err = c.bot.jobs.Invoke(ctx, call, tool, run, dest) })
	}
	log.Printf("聊天 %d 用了 %s，%.1f 秒，错误 %v", c.Group, call.Name, time.Since(start).Seconds(), err)
	if err != nil {
		result = capabilities.Result{Text: err.Error()}
	}
	if c.Group != 0 && tool.Do != nil {
		switch tool.Name {
		case "work", "jobs", "upgrade", "fault":
			result.Text = jobID.ReplaceAllString(result.Text, "这件事")
		}
	}
	if len(result.Files) > 0 {
		var recipient int64
		if tool.CanReference() {
			recipient = p.request.User
		}
		result.Text += "\n" + c.sendFiles(ctx, result, recipient, 0)
	}
	return result
}

// 生活和夜间整理只处理工具请求，普通输出留在各自的会话里。
func quiet(ctx context.Context, acp *infra.ACP, id, text string) <-chan error {
	done := make(chan error, 1)
	go func() {
		_, err := acp.Prompt(ctx, id, []infra.Block{{Type: "text", Text: text}}, func(string, bool) {}, func(string) {})
		done <- err
	}()
	return done
}
