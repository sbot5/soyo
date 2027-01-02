package memory

import (
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

type Change struct {
	Related                                    []int64
	Source                                     int64
	Title, Summary, Kind, Action, Invite, Tool string
}

func (c Card) public() bool { return c.Kind != "habit" && c.Kind != "diary" && c.Kind != "interest" }

var topic = regexp.MustCompile(`^[\p{L}\p{N} 《》·、]{1,32}$`)

// 当前说话人和点名许可由聊天核实。落盘时仍需在锁内核对出处是否已撤回。
func (n Notes) Update(user int64, a Change, night bool) (string, error) {
	if a.Action != "quiet" && a.Action != "allow" && (!ValidName(a.Title) || strings.TrimSpace(a.Title) == "" || utf8.RuneCountInString(a.Title) > 48) {
		return "", errors.New("每件事用一个简短标题")
	}
	reply := "记住了"
	err := n.Room.edit(func(b *Book) error {
		if b.Hidden[a.Source] {
			return errors.New("原话已经撤回或忘记")
		}
		switch a.Action {
		case "save":
			return b.saveCard(user, a, night)
		case "allow":
			delete(b.Quiet, user)
			reply = "允许新约定，旧约不恢复"
		case "quiet":
			b.Quiet[user] = true
			b.stop(user)
			reply = "不再主动点名"
		case "close":
			for i, x := range b.Cards {
				if x.User == user && x.Title == a.Title && (x.Kind == "thread" || x.Kind == "idea") {
					b.Cards[i].Kind, b.Cards[i].Invite = "done", 0
					b.Cards[i].Sources = append(slices.Clone(x.Sources), a.Source)
					reply = "这件事结束了"
					return nil
				}
			}
			return errors.New("没有这件待续的事")
		case "forget":
			var err error
			reply, err = n.forget(b, user, a)
			return err
		default:
			return errors.New("未知记忆操作")
		}
		return nil
	})
	return reply, err
}

func (n Notes) forget(b *Book, user int64, a Change) (string, error) {
	for _, id := range a.Related {
		if n.Seen[id] != user {
			return "", errors.New("只能清理本群当事人的原话")
		}
		b.Hidden[id] = true
	}
	found := len(a.Related) > 0
	for _, x := range b.Cards {
		if x.User == user && x.Title == a.Title {
			found = true
			for _, id := range x.Sources {
				b.Hidden[id] = true
			}
		}
	}
	if !found {
		return "", errors.New("没找到本人这件事，核对标题或用 recall 查原话")
	}
	b.Hidden[a.Source] = true
	b.prune()
	legacy, err := n.unattributed(a.Title)
	if err != nil {
		return "", err
	}
	if legacy {
		return "已清理能确认归属的记忆和提醒。原始聊天和无法核实作者的同名旧词条仍保留，不要承诺已全部忘记", nil
	}
	return "已清理这件事的记忆和提醒，原始聊天记录仍保留", nil
}

func (b *Book) saveCard(user int64, a Change, night bool) error {
	if a.Kind == "interest" {
		if !topic.MatchString(a.Title) || a.Invite != "" {
			return errors.New("只留短主题，不带链接、账号或委托")
		}
		a.Summary = a.Title
	} else if !slices.Contains([]string{"fact", "lore", "thread", "idea", "habit", "diary"}, a.Kind) || strings.TrimSpace(a.Summary) == "" || utf8.RuneCountInString(a.Summary) > 240 || strings.ContainsAny(a.Summary, "\r\n") {
		return errors.New("按用途写一行短记")
	}
	x := Card{User: user, Title: a.Title, Kind: a.Kind, Text: a.Summary}
	i := slices.IndexFunc(b.Cards, func(v Card) bool {
		return v.User == user && v.Title == x.Title && (v.Kind == x.Kind || v.public() && x.public())
	})
	if i >= 0 {
		prior := b.Cards[i]
		if night && x.public() {
			return errors.New("已有现状，夜间不拿旧话覆盖")
		}
		x.Sources = slices.Clone(prior.Sources)
		// 新的需求不继承旧许可。相同内容重复整理时沿用原约。
		if prior.Kind == x.Kind && prior.Text == x.Text && prior.Invite != 0 {
			x.Invite, x.Tool = prior.Invite, prior.Tool
		}
		b.Cards = slices.Delete(b.Cards, i, i+1)
	}
	if a.Kind == "interest" {
		// 忘记要覆盖所有来源；撤回只按最后一次依据决定是否移除整张卡。
		x.Sources = slices.DeleteFunc(x.Sources, func(id int64) bool { return id == a.Source })
		x.Noticed = time.Now().UnixNano()
	}
	if a.Invite != "" {
		if b.Quiet[user] {
			return errors.New("对方已明确不要主动点名")
		}
		x.Invite, x.Tool = a.Source, a.Tool
	}
	if !slices.Contains(x.Sources, a.Source) {
		x.Sources = append(x.Sources, a.Source)
	}
	b.Cards = append(b.Cards, x)
	return nil
}
