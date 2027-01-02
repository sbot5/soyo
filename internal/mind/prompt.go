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

// 工具和结果解读耗时较长时，聊天主循环仍能响应 /model、/back 和本人私聊的工具授权命令。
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
	var speech []string
	var stop <-chan time.Time
	used, handled := 0, false
	reply := func(call capabilities.Call, result capabilities.Result) {
		if result.Forward != nil {
			err = c.send(ctx, memory.Line{Text: result.Text, Reply: c.target}, result.Forward)
			result.Text = "卡片由程序直接发送，停止调用，只回 [[noreply]]。"
		}
		call.Reply <- result
		if !result.Detached && result.Forward == nil {
			return
		}
		// 卡片和后台结果由程序直发，模型只收尾，不再复述。
		handled, stop = true, time.After(AnswerTime)
		if result.Detached && !c.spoke {
			ack := "收到啦，做好就发你。"
			if call.Tool(c.MCP.Load().Tools).IsLookup() {
				ack = "我看看，等我一下。"
			}
			err = c.send(ctx, memory.Line{Text: ack, Reply: c.target}, nil)
		}
	}
	for {
		select {
		case <-ctx.Done():
		case <-c.in.control:
			c.controls(ctx)
			continue
		case <-searches:
			if handled {
				break
			}
			used++
			if !c.closing && used <= maxQueries && time.Now().Before(until) {
				if used == maxQueries {
					stop = time.After(AnswerTime)
				} else {
					stop = time.After(time.Until(until))
				}
				continue
			}
		case call := <-c.MCP.Calls:
			if handled {
				call.Reply <- capabilities.Result{Text: "已经接下，只回 [[noreply]]。"}
				break
			}
			c.acted = true
			if !c.closing && (!group || !call.Tool(c.MCP.Load().Tools).IsLookup()) {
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
			if !c.closing && used <= maxQueries && time.Now().Before(until) {
				lookup, cancel := context.WithDeadline(ctx, until)
				result = c.serve(lookup, call, owner)
				if result.Detached || result.Forward != nil {
					cancel()
					reply(call, result)
					continue
				}
				if lookup.Err() != nil {
					result = capabilities.Result{}
				}
				cancel()
			}
			if c.closing || used >= maxQueries || !time.Now().Before(until) {
				result.Text = strings.TrimSpace(result.Text + "\n" + finishSearch)
				if used == maxQueries || stop == nil {
					stop = time.After(AnswerTime)
				}
			} else {
				stop = time.After(time.Until(until))
			}
			call.Reply <- result
			if !c.closing && used <= maxQueries+1 {
				continue
			}
		case <-r.Done():
		case <-stop:
		}

		// 等读循环交还本轮全部发言。查询预算耗尽后的收尾仍算同一轮。
		complete := r.Over()
		if !complete {
			r.Cancel()
		}
		tokens, runErr := r.Outcome()
		c.acted = c.acted || r.Acted
		if change, ok := errors.AsType[infra.SwitchAGY](runErr); ok && c.acted {
			runErr = change.Unwrap()
		}
		interrupted := !complete && errors.Is(runErr, context.Canceled)
		if interrupted {
			runErr = nil
		}
		if handled || runErr != nil || ctx.Err() != nil || c.forget() || c.state.ID == "" {
			return handled, tokens, errors.Join(err, ctx.Err(), runErr)
		}
		if !interrupted {
			speech = append(speech, r.Speech...)
			return len(speech) > 0, tokens, c.say(ctx, speech)
		}
		if c.closing {
			if !c.spoke {
				err = c.send(ctx, memory.Line{Text: "这次没查到能确认的结果，先不猜了。"}, nil)
			}
			return true, tokens, err
		}
		speech = r.Speech
		if c.acp.NeedsResume(c.state.ID) {
			id := c.state.ID
			if e := c.prepare(ctx, nil); e != nil {
				return false, 0, e
			}
			if c.state.ID != id {
				return false, 0, errors.New("查询会话已失效")
			}
		}
		c.closing, stop = true, time.After(AnswerTime)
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
