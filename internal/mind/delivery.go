package mind

import (
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/sbot5/soyo/internal/capabilities"
	"github.com/sbot5/soyo/internal/infra"
	"github.com/sbot5/soyo/internal/memory"
)

var (
	sticker = regexp.MustCompile(`\[\[表情[:：]([^\]]+)\]\]`)
	react   = regexp.MustCompile(`\[\[贴[:：]([^\]]+)\]\]`)
	heading = regexp.MustCompile(`(?m)^[ \t]*(?:#{1,6}|[-*+])[ \t]+`)
	bold    = regexp.MustCompile(`\*\*([^*\n]+)\*\*`)
	jobID   = regexp.MustCompile(`[ \t]*[0-9]+[ \t]*号活`)
	link    = regexp.MustCompile(`\[([^\]]+)\]\((https?://[^)\s]+)\)`)
)

// 普通回复和慢查询共用纯文本处理，折叠和记入聊天记录之前完成。
func plain(text string) string {
	text = link.ReplaceAllString(text, "$1 $2")
	return strings.TrimSpace(heading.ReplaceAllString(bold.ReplaceAllString(text, "$1"), ""))
}

func (c *Chat) say(ctx context.Context, reply string) error {
	for _, match := range react.FindAllStringSubmatch(reply, -1) {
		if c.Group == 0 || ctx.Err() != nil || c.forget() {
			break // 私聊贴不了
		}
		if err := c.QQ.React(ctx, c.target, match[1]); err != nil {
			log.Printf("表情没贴上: %v", err)
			continue
		}
		c.spoke = true
		if err := c.record(memory.Line{Name: c.Names[0], Text: "[贴表情] " + match[1]}); err != nil {
			return err
		}
	}
	reply = react.ReplaceAllString(reply, "")
	if strings.Contains(reply, "[[noreply]]") {
		return nil
	}
	reply = sticker.ReplaceAllString(reply, "[[split]]$0[[split]]")
	for i, part := range strings.Split(reply, "[[split]]") {
		if part = plain(part); part == "" {
			continue
		}
		if match := sticker.FindStringSubmatch(part); match != nil {
			name := match[1]
			path, ok := c.stickers[name]
			if !ok {
				log.Printf("没有表情 %s", name)
				continue
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			if err = c.send(ctx, memory.Line{Text: "[表情] " + name}, infra.File("sticker", data)); err != nil {
				return err
			}
			continue
		}
		if i > 0 {
			// 像打字一样停一下
			select {
			case <-time.After(min(3*time.Second, time.Duration(utf8.RuneCountInString(part))*100*time.Millisecond)):
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		if err := c.send(ctx, memory.Line{Text: part}); err != nil {
			return err
		}
	}
	return nil
}

// 群里一条比这还长，就折成一张聊天记录，免得刷屏。
const long = 300

var errWithdrawn = fmt.Errorf("消息已撤回，%w", infra.ErrUnsent)

// send 发一条。不给 parts 就发 text 本身。
func (c *Chat) send(ctx context.Context, line memory.Line, parts ...infra.Part) (err error) {
	if c.forget() {
		return errWithdrawn
	}
	if line.Sources == nil {
		line.Sources = slices.Sorted(maps.Keys(c.Used))
	}
	if c.Room.View().Recalled(line) {
		return errWithdrawn
	}
	if err = c.deliver(ctx, line, parts...); !errors.Is(err, infra.ErrUnsent) {
		c.spoke = true
	}
	return err
}

// 主动分享和上线回执独立于聊天回复，保留禁言取消和发送记录。
func (c *Chat) deliver(ctx context.Context, line memory.Line, parts ...infra.Part) (err error) {
	text := line.Text
	if err := ctx.Err(); err != nil {
		return errors.Join(infra.ErrUnsent, err)
	}
	if parts == nil && c.Group != 0 && utf8.RuneCountInString(text) > long {
		line.ID, err = c.QQ.Fold(ctx, c.Group, c.Owner, c.Names[0], strings.Split(text, "\n\n"))
	} else {
		if parts == nil {
			if c.Group != 0 && len(c.calls) == 0 {
				parts = []infra.Part{infra.Text(text)}
			} else {
				parts = c.address(text)
			}
		}
		if c.Primary != nil && c.target != 0 {
			line.Reply = c.target
		}
		if c.Group != 0 && line.Reply != 0 {
			parts = append([]infra.Part{infra.Reply(line.Reply)}, parts...)
		}
		var id int64
		id, err = c.QQ.Send(ctx, c.Group, c.Owner, text, parts...)
		if c.Group != 0 || line.ImageFor != 0 {
			line.ID = id
		}
	}
	return c.sent(line, err)
}

func (c *Chat) sent(l memory.Line, err error) error {
	l.Name = c.Names[0]
	if err != nil {
		if errors.Is(err, infra.ErrUnsent) {
			return err
		}
		l.Status = "不确定"
	}
	return errors.Join(err, c.record(l))
}

// address 把她写的「@名字」换成真的 @，名字照聊天里显示的认，认最长的那个。
func (c *Chat) address(text string) (parts []infra.Part) {
	from := 0
	for i := range text {
		if i < from || text[i] != '@' {
			continue
		}
		var who infra.Member
		for _, m := range c.people {
			if name := m.Name(); strings.HasPrefix(text[i+1:], name) && (who.ID == 0 || len(name) > len(who.Name())) {
				who = m
			}
		}
		if who.ID != 0 {
			parts = append(parts, infra.Text(text[from:i]), infra.At(who))
			from = i + 1 + len(who.Name())
		}
	}
	return append(parts, infra.Text(text[from:]))
}

func (c *Chat) sendFiles(ctx context.Context, result capabilities.Result, recipient, target int64) string {
	title, _, _ := strings.Cut(result.Text, "\n")
	var failures []string
	for i, file := range result.Files {
		line := memory.Line{Text: "[图片] " + title, ImageFor: recipient}
		if file.Kind == "record" {
			line = memory.Line{Text: "[语音] " + title}
		}
		line.Reply = target
		part := infra.File(file.Kind, file.Data)
		err := c.send(ctx, line, part)
		if err != nil {
			log.Print(err)
			state := "不确定发没发出去"
			if errors.Is(err, infra.ErrUnsent) {
				state = "未发出"
			}
			failures = append(failures, fmt.Sprintf("第 %d 个附件%s", i+1, state))
		}
	}
	if len(failures) > 0 {
		return strings.Join(failures, "，") + "，别再发一次"
	}
	return "已经发出去了，没别的要说就只回 [[noreply]]"
}
