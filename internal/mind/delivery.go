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

func (c *Chat) say(ctx context.Context, speech []string) error {
	var parts, texts []string
	size := 0
	for _, reply := range speech {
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
		// 工具后的静默只管这一段，前面的正文仍要发。
		reply = react.ReplaceAllString(reply, "")
		if strings.Contains(reply, "[[noreply]]") {
			continue
		}
		reply = sticker.ReplaceAllString(reply, "[[split]]$0[[split]]")
		for part := range strings.SplitSeq(reply, "[[split]]") {
			if part = plain(part); part != "" {
				parts = append(parts, part)
				if !sticker.MatchString(part) {
					texts = append(texts, part)
					size += utf8.RuneCountInString(part)
				}
			}
		}
	}
	// 长回复在首段位置发一次，表情仍独立发送。
	for i, part := range parts {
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
			if err = c.send(ctx, memory.Line{Text: "[表情] " + name}, nil, infra.File("sticker", data)); err != nil {
				return err
			}
			continue
		}
		if size > long {
			if texts == nil {
				continue
			}
			part, texts = strings.Join(texts, "\n\n"), nil
		} else if i > 0 {
			// 像打字一样停一下
			select {
			case <-time.After(min(3*time.Second, time.Duration(utf8.RuneCountInString(part))*100*time.Millisecond)):
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		if err := c.send(ctx, memory.Line{Text: part}, nil); err != nil {
			return err
		}
	}
	return nil
}

const long = 300

var errWithdrawn = fmt.Errorf("消息已撤回，%w", infra.ErrUnsent)

// 工具指定的节点逐条原样转发。普通长回复沿用自然段。
func (c *Chat) send(ctx context.Context, line memory.Line, nodes []string, parts ...infra.Part) (err error) {
	line.Sources = slices.Sorted(maps.Keys(c.Used))
	if c.forget() || c.Room.View().Recalled(line) {
		return errWithdrawn
	}
	if nodes == nil && parts == nil && utf8.RuneCountInString(line.Text) > long {
		nodes = reportNodes(strings.Split(line.Text, "\n\n"))
	}
	if nodes != nil {
		line.ID, err = c.QQ.Fold(ctx, c.Group, c.Owner, c.Names[0], nodes)
		err = c.sent(line, err)
	} else {
		err = c.deliver(ctx, line, parts...)
	}
	c.spoke = c.spoke || !errors.Is(err, infra.ErrUnsent)
	return err
}

// 主动分享和上线回执独立于聊天回复，保留禁言取消和发送记录。
func (c *Chat) deliver(ctx context.Context, line memory.Line, parts ...infra.Part) error {
	if parts == nil {
		parts = c.address(line.Text)
	}
	if c.Primary != nil && c.target != 0 {
		line.Reply = c.target
	}
	if c.Group != 0 && line.Reply != 0 {
		parts = append([]infra.Part{infra.Reply(line.Reply)}, parts...)
	}
	id, err := c.QQ.Send(ctx, c.Group, c.Owner, line.Text, parts...)
	if c.Group != 0 || line.ImageFor != 0 {
		line.ID = id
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
		if i < from || text[i] != '@' || len(c.calls) == 0 {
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
		if err := c.send(ctx, line, nil, infra.File(file.Kind, file.Data)); err != nil {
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
