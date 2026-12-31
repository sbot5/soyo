package mind

import (
	"context"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/sbot5/soyo/internal/capabilities"
	"github.com/sbot5/soyo/internal/infra"
	"github.com/sbot5/soyo/internal/memory"
)

type Config struct {
	Owner             int64
	URL, Token, Model string
	Groups            []int64
	Names, Tools      []string
	Env               map[string]string
}

// 一个聊天一个 Chat，在自己的 goroutine 里从头跑到尾，互不等待。
type Chat struct {
	Config
	memory.Notes
	Dir      string
	MCP      *capabilities.MCP
	QQ       *infra.QQ
	ACP      *infra.ACP
	Sessions *Sessions

	history []memory.Line
	state   Session
	partner int64 // 刚才在跟谁说话，until 之前他接着说不用再 @
	until   time.Time
}

func (c *Chat) Run(in *infra.Inbox, history []memory.Line) {
	c.history = history
	if err := c.warm(); err != nil {
		log.Printf("聊天 %d 没准备好: %v", c.Group, err)
	}
	for range in.Ready {
		batch := in.Take()
		if c.Group == 0 {
			batch = append(batch, more(in)...)
		}
		if err := c.turn(batch); err != nil {
			c.fail(err)
		}
	}
}

// 主人连着发的几条，等两秒没动静了再一起看。
func more(in *infra.Inbox) (batch []infra.Message) {
	for {
		select {
		case _, ok := <-in.Ready:
			if !ok {
				return batch
			}
			batch = append(batch, in.Take()...)
		case <-time.After(2 * time.Second):
			return batch
		}
	}
}

func (c *Chat) turn(batch []infra.Message) error {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	if c.idle() {
		c.state = Session{}
	}
	var partner int64
	owner := false
	var images []string
	for _, m := range batch {
		msg := c.QQ.Read(ctx, m)
		called := c.Group == 0 || msg.At || slices.ContainsFunc(c.Names, func(name string) bool { return strings.Contains(msg.Text, name) })
		if err := c.record(memory.Line{User: m.User, Name: msg.Name, Text: msg.Quote + msg.Text, Called: called}); err != nil {
			return err
		}
		if called || m.User == c.partner && time.Now().Before(c.until) {
			partner = m.User
			owner = owner || m.User == c.Owner
			images = append(images, msg.Images...)
		}
	}
	if partner == 0 {
		return nil
	}
	if err := c.prepare(ctx, false); err != nil {
		return err
	}
	var index string
	if c.state.Read.IsZero() {
		var err error
		if index, err = c.Index(); err != nil {
			return err
		}
	}
	blocks := []infra.Block{{Type: "text", Text: index + c.unread()}}
	for _, url := range images {
		b, err := infra.Image(ctx, url)
		if err != nil {
			log.Printf("聊天 %d 的图没取到: %v", c.Group, err)
			b = infra.Block{Type: "text", Text: "（有张图没取到）"}
		}
		blocks = append(blocks, b)
	}
	reply, tokens, err := c.prompt(ctx, blocks, owner)
	if err != nil {
		return err
	}
	if reply == "" {
		return errors.New("模型什么都没说")
	}
	if !strings.Contains(reply, "[[noreply]]") {
		if err := c.say(ctx, reply); err != nil {
			return err
		}
		c.partner, c.until = partner, time.Now().Add(time.Minute)
	}
	c.state.Read, c.state.Input = time.Now(), tokens
	return c.Sessions.Save(c.Group, c.state)
}

// 她还没看过的原文。隔得久了插一个时间，不然她不知道冷场过。
func (c *Chat) unread() string {
	var b strings.Builder
	var last time.Time
	for _, l := range c.history {
		if l.Time.After(c.state.Read) {
			if l.Time.Sub(last) > 30*time.Minute {
				fmt.Fprintf(&b, "（%s）\n", l.Time.Format("1月2日 15:04"))
			}
			who := l.Name
			if l.User == 0 {
				who = "你"
			} else if l.Called && c.Group != 0 {
				who += "→你"
			}
			if l.Status != "" {
				who += "（" + l.Status + "发没发出去）"
			}
			fmt.Fprintf(&b, "%s：%s\n", who, l.Text)
		}
		last = l.Time
	}
	return b.String()
}

func (c *Chat) say(ctx context.Context, reply string) error {
	for i, part := range strings.Split(reply, "[[split]]") {
		if part = strings.TrimSpace(part); part == "" {
			continue
		}
		if i > 0 {
			// 像打字一样停一下
			time.Sleep(min(3*time.Second, time.Duration(utf8.RuneCountInString(part))*100*time.Millisecond))
		}
		if err := c.send(ctx, part, "", nil); err != nil {
			return err
		}
	}
	return nil
}

func (c *Chat) send(ctx context.Context, text, kind string, data []byte) error {
	l := memory.Line{Name: c.Names[0], Text: text}
	err := c.QQ.Send(ctx, c.Group, c.Owner, text, kind, data)
	if err != nil {
		l.Status = "不确定"
	}
	return errors.Join(err, c.record(l))
}

func (c *Chat) record(l memory.Line) error {
	l.Time, l.Group = time.Now(), c.Group
	if err := l.Append(filepath.Join(c.Home, "journal")); err != nil {
		return err
	}
	c.history = append(c.history, l)
	c.history = c.history[max(0, len(c.history)-30):]
	return nil
}

// 出错的会话不再用，下一轮带着原文重开。
func (c *Chat) fail(err error) {
	log.Printf("聊天 %d: %v", c.Group, err)
	c.state = Session{}
	if e := c.Sessions.Save(c.Group, c.state); e != nil {
		log.Print(e)
	}
	if c.Group == 0 {
		if e := c.send(context.Background(), "（这轮没跑成："+err.Error()+"）", "", nil); e != nil {
			log.Print(e)
		}
	}
}

func (c *Chat) prompt(ctx context.Context, blocks []infra.Block, owner bool) (reply string, tokens int, err error) {
	done := make(chan struct{})
	go func() {
		reply, tokens, err = c.ACP.Prompt(ctx, c.state.ID, blocks)
		close(done)
	}()
	menu := c.MCP.Load()
	for {
		select {
		case <-done:
			return
		case call := <-menu.Calls:
			start := time.Now()
			content, e := call.Run(ctx, menu.Tools, owner, c.Notes, c.Env, func(text, kind string, data []byte) error { return c.send(ctx, text, kind, data) })
			log.Printf("聊天 %d 用了 %s，%.1f 秒，错误 %v", c.Group, call.Name, time.Since(start).Seconds(), e)
			if e != nil {
				content = []infra.Block{{Type: "text", Text: e.Error()}}
			}
			call.Reply <- content
		}
	}
}
