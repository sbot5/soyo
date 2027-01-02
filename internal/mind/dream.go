package mind

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/sbot5/soyo/internal/capabilities"
	"github.com/sbot5/soyo/internal/infra"
	"github.com/sbot5/soyo/internal/memory"
)

var NextDream = func() time.Duration {
	now := time.Now()
	next := time.Date(now.Year(), now.Month(), now.Day(), 4, 0, 0, 0, now.Location())
	if !next.After(now) {
		next = next.AddDate(0, 0, 1)
	}
	return next.Sub(now)
}

// 用副本，临时会话和这一天的原文不挤掉正在聊的那一轮。
func (main *Chat) dream() error {
	c := *main
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	if !c.in.Start(cancel) {
		return nil
	}
	ctx, stop := c.watch(ctx, true)
	defer stop()
	history, err := memory.Recent(filepath.Join(c.Home, "journal"), 2000, time.Now().Add(-24*time.Hour))
	c.history, c.state, c.Used, c.Seen = history[c.Group], Session{}, nil, nil
	c.forget()
	if err != nil || len(c.history.Lines) == 0 {
		return err
	}
	persona, err := os.ReadFile(filepath.Join(c.Home, "mind/dream.md"))
	if err != nil {
		return err
	}
	tools := c.memoryTools(true)
	if c.Life != "" {
		persona = append(persona, "旁听时即使没人叫你，也可以从公开话题里挑出自己感兴趣的。只用当日直接发言的消息号。\n"...)
	}
	if c.Group != 0 {
		persona = append(persona, company+"\n先整理本群事实，habit 只写适合在聊天中使用的相处方式。只取当事人的直接发言，不替人订约，不重记已结束的事。最后有想反思的，用 remember 的 action=reflect 加 source 读这个人的旧日记。读后只可写 diary，保留或修正看法都行。\n"...)
	}
	index, err := c.Index()
	if err != nil {
		return err
	}
	c.private = nil
	text, _ := c.unread()
	_, err = c.consult(ctx, c.Heavy, withTools(persona, tools), index+c.company(true)+text, tools)
	return err
}

// 只在临时 Chat 上运行，回访不公布工具。执行过任何调用后不换号重放。
func (c *Chat) consult(ctx context.Context, model string, persona []byte, text string, tools []capabilities.Tool, images ...[]byte) (string, error) {
	mcp, closeEndpoint := c.bot.server.Open()
	defer closeEndpoint()
	c.MCP, c.private = mcp, nil
	if len(tools) == 0 {
		empty, stop := context.WithCancel(ctx)
		stop()
		mcp.Publish(empty, nil)
	} else {
		mcp.Publish(ctx, tools)
	}
	var spent *infra.ACP
	for {
		acp, chosen, err := c.Agents.Route(ctx, model, c.role, c.Models["codex"], spent)
		if err != nil {
			return "", err
		}
		c.acp = acp
		c.state.ID, err = acp.Open(ctx, "", c.Dir, chosen, mcp.URL, persona)
		if err != nil {
			return "", err
		}
		var answer strings.Builder
		acted := false
		if len(tools) == 0 {
			blocks := []infra.Block{{Type: "text", Text: text}}
			for _, img := range images {
				blocks = append(blocks, infra.Block{Type: "image", MIME: http.DetectContentType(img), Data: img})
			}
			_, err = acp.Prompt(ctx, c.state.ID, blocks, func(string, bool) { acted = true }, func(s string) { answer.WriteString(s) })
		} else {
			done := quiet(ctx, acp, c.state.ID, text)
		wait:
			for {
				select {
				case err = <-done:
					break wait
				case call := <-mcp.Calls:
					acted = true
					call.Reply <- c.serve(ctx, call, false)
				}
			}
		}
		if _, ok := errors.AsType[infra.SwitchAGY](err); ok && !acted && answer.Len() == 0 {
			spent = acp
			continue
		}
		return answer.String(), err
	}
}
