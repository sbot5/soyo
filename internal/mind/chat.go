package mind

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/sbot5/soyo/internal/capabilities"
	"github.com/sbot5/soyo/internal/infra"
	"github.com/sbot5/soyo/internal/memory"
)

// 一个聊天一个 Chat，在自己的 goroutine 里从头跑到尾，互不等待。
type Chat struct {
	bot *Runtime
	startup
	role    infra.Profile
	Primary *Inbox // 只有分流的群聊有这一项
	memory.Notes
	Dir      string
	MCP      *capabilities.MCP
	QQ       *infra.QQ
	Agents   *infra.Agents
	Sessions *Sessions

	in                  *Inbox
	acp                 *infra.ACP
	active              string // 最近一次为这个聊天选到的实际模型
	failed              string // 上一轮没跑成的原因
	personal            string // 上次送入这段聊天的公开近况
	stickers            map[string]string
	imageID, imageQuote int64
	image               infra.Block // 她最近看到的一张图，存表情用
	history             memory.History
	state               Session
	private             *privateChat
	round

	quiet    int
	partner  int64 // 刚才在跟谁说话
	answered time.Time
	people   map[int64]infra.Member // 群名单
	met      time.Time              // 名单什么时候拉的
	target   int64                  // 贴表情贴在哪条上

}

type privateChat struct {
	pending map[string]infra.Request
}

type round struct {
	media          attachments
	calls          []infra.Content
	spoke, void    bool
	acted, closing bool
}

func (c *Chat) Run(in *Inbox, history memory.History) {
	c.history, c.in = history, in
	if c.Primary != nil {
		for range in.Ready {
			err := c.turn(in.Take(nil))
			in.Finished()
			if err != nil && !errors.Is(err, context.Canceled) {
				c.fail(err)
			}
			c.state = Session{}
		}
		return
	}
	if c.Group == 0 {
		c.private = &privateChat{pending: map[string]infra.Request{}}
	}
	if err := c.warm(); err != nil {
		log.Printf("聊天 %d 没准备好: %v", c.Group, err)
	} else if c.private != nil {
		if err := c.bot.jobs.Settle(func(text string) { in.Text(-1, "后台", text) }); err != nil {
			log.Printf("换版没收好尾: %v", err)
		}
	}
	var last, idle time.Time
	night := time.After(NextDream())
	for {
		r := c.config()
		var chime <-chan time.Time
		if c.Group != 0 {
			pace := r.pace(c.Group)
			interval := time.Duration(pace["chime"]) * time.Minute
			due := idle.Add(time.Duration(pace["quietSeconds"]) * time.Second)
			if interval == 0 {
				c.quiet = 0
			} else if c.quiet >= pace["chimeMessages"] && due.Sub(last) >= interval {
				chime = time.After(time.Until(due))
			}
		}
		var batch []message
		select {
		case <-r.changed:
			continue
		case _, ok := <-in.Ready:
			if !ok {
				return
			}
			batch = in.Take(nil)
		case <-chime:
			if r != c.config() || len(in.Ready) > 0 {
				continue
			}
			last = time.Now()
			c.quiet = 0
		case <-night:
			c.forget()
			if err := c.dream(); err != nil {
				log.Printf("聊天 %d 整理记忆: %v", c.Group, err)
			}
			night = time.After(NextDream())
			continue
		}
		if err := c.turn(batch); errors.Is(err, context.Canceled) {
			c.state = Session{}
		} else if err != nil {
			c.fail(err)
		}
		idle = time.Now()
	}
}

// 叫到她以后停两秒再想，免得别人一句话分几条发，她每条都回。
var Pause, MaxWait = 2 * time.Second, 6 * time.Second

// 撤回是共享的持久标记，各会话只清理自己的快照，不消费别人的通知。
func (c *Chat) forget() bool {
	b := c.Room.View()
	if b.Hidden[c.imageID] || b.Hidden[c.imageQuote] {
		c.image = infra.Block{}
	}
	c.history.Lines = slices.DeleteFunc(c.history.Lines, b.Hides)
	c.history.Older = slices.DeleteFunc(c.history.Older, b.Hides)
	n := len(c.calls)
	c.calls = slices.DeleteFunc(c.calls, func(m infra.Content) bool { return b.Withdrawn[m.ID] || b.Withdrawn[m.QuotedID] })
	c.void = c.void || n != len(c.calls)
	return c.void
}

func (c *Chat) turn(batch []message) (err error) {
	c.bot.refresh()
	defer func() { c.round = round{} }()
	c.Agents.Busy.Add(1)
	defer c.Agents.Busy.Add(-1)
	for _, m := range batch {
		if m.Report != nil || m.receipt {
			defer c.Agents.Busy.Add(-1)
		}
	}
	limit := 3 * time.Minute
	if c.Group == 0 {
		limit = time.Hour
	}
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	if len(batch) > 0 {
		m := batch[0]
		switch m.Notice {
		case "recall":
			return c.withdraw(ctx, m.ID)
		case "stop":
			return c.Room.Stop(m.User)
		}
	}
	if !c.in.Start(cancel) {
		return nil
	}
	if len(batch) > 0 && batch[0].News != "" {
		ctx, stop := c.watch(ctx, true)
		defer stop()
		if err := c.follow(ctx, batch[0]); err != nil && ctx.Err() == nil {
			log.Printf("群 %d 回访：%v", c.Group, err)
		}
		return nil
	}
	if c.idle() {
		c.state = Session{}
	}
	chime := len(batch) == 0
	if err := c.receive(ctx, batch); err != nil || !chime && len(c.calls) == 0 {
		return err
	}
	return c.answer(ctx, chime)
}

// 一个批次里的叫名和续话合在一轮，命令和报告就地处理。
func (c *Chat) receive(ctx context.Context, batch []message) error {
	var deadline <-chan time.Time
	for len(batch) > 0 {
		c.meet(ctx, batch)
		for _, m := range batch {
			if err := c.accept(ctx, m); err != nil {
				return err
			}
			if deadline == nil && len(c.calls) > 0 {
				deadline = time.After(MaxWait)
			}
		}
		if deadline == nil {
			return nil
		}
		select {
		case _, ok := <-c.in.Ready:
			if !ok {
				return nil
			}
			batch = c.in.Take(batch)
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(Pause):
			return nil
		case <-deadline:
			return nil
		}
	}
	return nil
}

func (c *Chat) accept(ctx context.Context, m message) error {
	if m.Report != nil {
		var err error
		if m.Report.Tool != nil {
			err = c.toolReport(ctx, m.Report)
		} else {
			err = c.forwardReport(ctx, m.Report)
		}
		if err != nil {
			log.Printf("任务回报：%v", err)
		}
		return nil
	}
	if m.Outgoing != "" {
		return c.deliver(ctx, memory.Line{Text: m.Outgoing}, infra.Text(m.Outgoing))
	}
	if r := m.Request; r != nil {
		id := rand.Text()[:8]
		c.private.pending[id] = *r
		what := "申请加入群"
		if r.Sub == "invite" {
			what = "邀请我加入群"
		}
		_, err := c.QQ.Send(ctx, 0, c.Owner, fmt.Sprintf("%d %s %d，附言 %q。回复 /approve %s 或 /reject %s", r.User, what, r.Group, r.Comment, id, id))
		return err
	}
	if c.Room.View().Withdrawn[m.ID] {
		return nil
	}
	msg := c.QQ.Read(ctx, m.Message, c.people)
	// 私聊命令只接受本人直接发的一段文字，不把群审核和授权交给模型。
	direct := c.private != nil && c.QQ != nil && m.User == c.Owner && len(m.Segments) == 1 && m.Segments[0].Type == "text"
	text := strings.TrimSpace(msg.Written)
	cmd := commandFields(text)
	if len(cmd) == 0 || !strings.HasPrefix(cmd[0], "/") {
		return c.rememberMessage(ctx, msg)
	}
	var answer string
	switch {
	case cmd[0] == "/config" || cmd[0] == "/reload" || grantCommand(cmd):
		if !direct || strings.ContainsAny(text, "\r\n") {
			return nil
		}
		var nodes []string
		answer, nodes = c.bot.configure(cmd)
		if len(nodes) > 0 {
			_, err := c.QQ.Fold(ctx, 0, c.Owner, c.Names[0], nodes)
			return err
		}
	case direct && len(cmd) == 2 && (cmd[0] == "/deploy" || cmd[0] == "/discard"):
		text, err := c.bot.jobs.Decide(ctx, cmd[1], cmd[0] == "/deploy")
		if err != nil {
			return err
		}
		return c.deliver(ctx, memory.Line{Text: text}, infra.Text(text))
	case direct && len(cmd) == 2 && (cmd[0] == "/approve" || cmd[0] == "/reject"):
		answer = "没有这条待审核的请求"
		if r, ok := c.private.pending[cmd[1]]; ok {
			delete(c.private.pending, cmd[1])
			if err := c.QQ.Review(ctx, r, cmd[0] == "/approve"); err != nil {
				return err
			}
			answer = fmt.Sprintf("群 %d 的请求已处理", r.Group)
		}
	default:
		return c.rememberMessage(ctx, msg)
	}
	_, err := c.QQ.Send(ctx, 0, c.Owner, answer)
	return err
}

func (c *Chat) rememberMessage(ctx context.Context, msg infra.Content) error {
	if answer, err := c.command(msg.User, msg.Text); err != nil {
		return err
	} else if answer != "" {
		if _, err = c.QQ.Send(ctx, c.Group, c.Owner, answer); err != nil {
			return err
		}
		return nil
	}
	room := cmp.Or(c.Primary, c.in)
	var cited []int64
	if c.Group != 0 && msg.QuotedID != 0 {
		var err error
		cited, err = c.Citations(ctx, msg.QuotedID)
		if err != nil {
			return err
		}
	}
	if c.Room.View().Hides(memory.Line{Reply: msg.QuotedID, Sources: cited}) {
		cited = nil
		msg.Quoted, msg.Quote, msg.Images, msg.QuotedID = "", "（引用已收起）", nil, 0
		if msg.Direct != "" {
			msg.Images = []string{msg.Direct}
		}
	}
	other := c.Group != 0 && msg.Other && !msg.At
	called := c.Group == 0 || msg.User < 0 || msg.At
	if !other && !called {
		called = slices.ContainsFunc(c.Names, func(name string) bool { return strings.Contains(msg.Text, name) })
	}
	window := time.Duration(c.config().pace(c.Group)["followupSeconds"]) * time.Second
	hit := called || !other && msg.User == c.partner && time.Since(c.answered) < window
	// 只限制快速互引和自动接话。直接喊名字仍能开口，本人不受限。
	if hit && msg.User > 0 && msg.User != c.Owner && (msg.At || !called) && room.Repeating(msg.User) {
		return nil
	}
	line := memory.Line{ID: msg.ID, Reply: msg.QuotedID, QuoteLen: len([]rune(msg.Quote)), Sources: cited, Indirect: msg.Indirect || msg.Quote != "" && msg.QuotedID == 0, User: msg.User, Name: msg.Name, Text: capabilities.Clip(msg.Quote + msg.Text), Called: hit, Images: msg.Images}
	if msg.Direct != "" {
		line.ImageFor = msg.User
	}
	if err := c.record(line); err != nil {
		return err
	}
	if other {
		// 明确在叫别人，留下上下文，不把这句当续聊或插话的契机。
		c.quiet = 0
		if msg.User == c.partner {
			c.partner = 0
		}
		return nil
	}
	if msg.User > 0 {
		c.quiet++
		c.target = msg.ID
	}
	if hit {
		c.calls = append(c.calls, msg)
	}
	return nil
}

func (c *Chat) answer(parent context.Context, chime bool) error {
	var spent *infra.ACP
	for {
		c.forget()
		c.void = false
		if len(c.history.Lines) == 0 || !chime && len(c.calls) == 0 {
			return nil
		}
		var partner int64
		owner := c.Group == 0 || len(c.calls) > 0 && c.calls[0].User == c.Owner
		for _, m := range c.calls {
			if partner = m.User; partner < 0 {
				partner = c.Owner // 后台的活是替他干的，接话的多半是他
				continue
			}
			c.target = m.ID
		}
		c.quiet = 0
		if c.Group == 0 && c.QQ != nil {
			if err := c.QQ.Typing(parent, c.Owner); err != nil && parent.Err() == nil {
				log.Printf("未能显示输入状态：%v", err)
			}
		}
		ctx, stop := c.watch(parent, c.Group == 0)
		heard, tokens, err := c.exchange(ctx, spent, partner, owner)
		withdrawn := context.Cause(ctx) == errWithdrawn || c.forget()
		stop()
		if parent.Err() != nil {
			return parent.Err()
		}
		if withdrawn {
			if err := c.save(Session{}); err != nil {
				return err
			}
			if c.acted || c.spoke {
				return nil
			}
			continue
		}
		if _, ok := errors.AsType[infra.SwitchAGY](err); ok && !heard && !c.spoke {
			spent = c.acp
			c.state = Session{}
			continue
		}
		if err != nil {
			return err
		}
		if !heard && !c.spoke {
			return errors.New("模型什么都没说")
		}
		if c.spoke {
			c.partner, c.answered = partner, time.Now()
			if c.Group != 0 && partner > 0 {
				cmp.Or(c.Primary, c.in).Answered(partner)
			}
		}
		c.failed = ""
		s := c.state
		for id := range c.Used {
			if !slices.Contains(s.Batch, id) {
				s.Batch = append(s.Batch, id)
			}
		}
		s.Rewound = false
		s.Before, s.PreviousInput = s.Read, s.Input
		s.Read, s.Input = time.Now(), tokens
		s.MessageID, s.Cursor = c.acp.Turn(s.ID)
		if c.closing {
			s.Cursor = ""
		}
		return c.save(s)
	}
}

func (c *Chat) exchange(ctx context.Context, spent *infra.ACP, partner int64, owner bool) (bool, int, error) {
	if err := c.prepare(ctx, spent); err != nil {
		return false, 0, err
	}
	blocks, err := c.contextBlocks(ctx, partner)
	if err != nil {
		return false, 0, err
	}
	c.state.Prior = slices.Concat(c.state.Prior, c.state.Batch)
	c.state.Batch = nil
	for _, l := range c.history.Lines {
		if l.Time.After(c.state.Read) {
			if l.ID != 0 {
				c.state.Batch = append(c.state.Batch, l.ID)
			}
			if l.Reply != 0 {
				c.state.Batch = append(c.state.Batch, l.Reply)
			}
			c.state.Batch = append(c.state.Batch, l.Sources...)
		}
	}
	if c.in.Extra != nil {
		c.in.Talking(partner)
		defer c.in.Talking(0)
	}
	return c.prompt(ctx, blocks, owner)
}

// command 办本人的斜杠命令。不经过模型，哪家的额度用完了都换得动。
func (c *Chat) command(user int64, text string) (string, error) {
	name, rest, _ := strings.Cut(strings.TrimPrefix(strings.TrimSpace(text), "@你 "), " ")
	name, slash := strings.CutPrefix(name, "/")
	if user != c.Owner || !slash {
		return "", nil
	}
	if name == "back" {
		return c.bot.jobs.Rollback(func() error {
			return c.record(memory.Line{User: -1, Name: "后台", Text: "对方让你退回上一版，已切回上一版程序"})
		}), nil
	}
	if name == "model" {
		name := c.using()
		if c.active != "" && c.active != c.Models[name] {
			name += "，上次选用 " + c.active
		}
		return fmt.Sprintf("（现在是 %s，能换 %s。后面加 all 就全部聊天一起换）", name, c.others()), nil
	}
	if c.Models[name] == "" {
		return "", nil
	}
	groups, where := []int64{c.Group}, "这里"
	if strings.TrimSpace(rest) == "all" {
		groups, where = append([]int64{0}, c.Groups...), "全部聊天"
	}
	return "（" + where + "换成 " + name + " 了）", c.Sessions.Edit(func() {
		for _, group := range groups {
			c.Sessions.Models[group] = name
		}
	})
}

func (c *Chat) others() string {
	var names []string
	current := c.using()
	for _, name := range slices.Sorted(maps.Keys(c.Models)) {
		if name != current {
			names = append(names, "/"+name)
		}
	}
	return strings.Join(names, " ")
}

// meet 认一认群里的人。名单留一天，来了生人就重拉，但十分钟里最多拉一次。
func (c *Chat) meet(ctx context.Context, batch []message) {
	stranger := slices.ContainsFunc(batch, func(m message) bool { return m.User > 0 && c.people[m.User].ID == 0 })
	age := time.Since(c.met)
	if c.Group == 0 || age < 10*time.Minute || !stranger && age < 24*time.Hour {
		return
	}
	c.met = time.Now()
	people, err := c.QQ.Members(ctx, c.Group)
	if err != nil {
		log.Printf("聊天 %d 的名单没拉到: %v", c.Group, err)
		return
	}
	c.people = people
}

func (c *Chat) record(l memory.Line) error {
	l.Time, l.Group = time.Now(), c.Group
	if err := c.Append(l); err != nil {
		return err
	}
	c.history.Add(l, 30)
	return nil
}

const lost = "没跑成"

// 出错的会话不再用，下一轮带着原文重开。群里不吭声，私下告诉本人，同一个毛病只说一次。
func (c *Chat) fail(err error) {
	log.Printf("聊天 %d: %v", c.Group, err)
	if e := c.save(Session{}); e != nil {
		log.Print(e)
	}
	if c.Group != 0 && c.failed == err.Error() {
		return
	}
	c.failed = err.Error()
	where := "这轮"
	if c.Group != 0 {
		where = fmt.Sprintf("群 %d 那轮", c.Group)
	}
	text := fmt.Sprintf("（%s%s：%v。现在用的是 %s，能换 %s）", where, lost, err, c.using(), c.others())
	if _, e := c.QQ.Send(context.Background(), 0, c.Owner, text); e != nil {
		log.Print(e)
	}
}
