package mind

import (
	"context"
	"os"
	"path/filepath"
	"slices"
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
func (c Chat) dream() error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	history, err := memory.Recent(filepath.Join(c.Home, "journal"), 2000, time.Now().Add(-24*time.Hour))
	c.history = history[c.Group]
	if c.Group != 0 {
		c.history.Lines = slices.DeleteFunc(c.history.Lines, c.Room.View().Hides)
	}
	if err != nil || len(c.history.Lines) == 0 {
		return err
	}
	persona, err := os.ReadFile(filepath.Join(c.Home, "mind/dream.md"))
	if err != nil {
		return err
	}
	tools := capabilities.Memory(c.Group == 0)
	if c.Group != 0 {
		c.groupMemory(tools, true)
		persona = append(persona, company+"\n先整理本群事实，habit 只写适合在聊天中使用的相处方式。只取当事人的直接发言，不替人订约，不重记已结束的事。最后有想反思的，用 remember 的 action=reflect 加 source 读这个人的旧日记。读后只可写 diary，保留或修正看法都行。\n"...)
	}
	c.MCP.Publish(ctx, tools)
	persona = withTools(persona, tools)
	index, err := c.Index()
	if err != nil {
		return err
	}
	acp, model, err := c.Agents.Route(ctx, c.Heavy, c.role(), c.Models["codex"], nil)
	if err != nil {
		return err
	}
	c.acp = acp
	c.state = Session{}
	if c.state.ID, err = c.acp.Open(ctx, "", c.Dir, model, c.endpoint(), persona); err != nil {
		return err
	}
	text, _ := c.unread()
	_, _, err = c.prompt(ctx, []infra.Block{{Type: "text", Text: index + c.company(true) + text}}, false, func(context.Context, string) error { return nil })
	return err
}
