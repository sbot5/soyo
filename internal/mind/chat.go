package mind

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/sbot5/soyo/internal/capabilities"
	"github.com/sbot5/soyo/internal/infra"
	"github.com/sbot5/soyo/internal/memory"
)

type Config struct {
	replies       *atomic.Pointer[replies]
	Owner         int64
	URL, Token    string
	Models        map[string]string // 名字到模型，本人发 /名字 就换过去
	Model         string            // 平时用哪个，写名字
	Heavy, Worker string
	Life          string // 独立生活使用的 Codex 模型
	Planner       string // 改自己的核心代码时，出方案的那个
	Groups, Bots  []int64
	Names, Tools  []string
	Env           map[string]string
}

// 一个聊天一个 Chat，在自己的 goroutine 里从头跑到尾，互不等待。
type Chat struct {
	Rooms   map[int64]*infra.Inbox
	Private *infra.Inbox // 核心候选版只告诉本人
	Primary *infra.Inbox // 只有分流的群聊有这一项
	Config
	memory.Notes
	Dir      string
	MCP      *capabilities.MCP
	QQ       *infra.QQ
	Agents   *infra.Agents
	Sessions *Sessions

	in       *infra.Inbox
	acp      *infra.ACP
	active   string // 最近一次为这个聊天选到的实际模型
	failed   string // 上一轮没跑成的原因
	stickers map[string]string
	media    attachments
	route    string          // 私聊转后台时，下一轮换一个工具地址
	away     *sync.Map       // 只在私聊里，任务结束即释放
	image    infra.Block     // 她最近看到的一张图，存表情用
	quiet    int             // 上次开口以后，攒了几条没叫她的话
	spoke    bool            // 这一轮发过东西没有，语音和图也算
	calls    []infra.Content // 这一轮叫她的
	void     bool            // 这一轮作废了
	history  memory.History
	pending  map[string]infra.Request
	state    Session
	partner  int64 // 刚才在跟谁说话
	answered time.Time
	people   map[int64]infra.Member // 群名单
	met      time.Time              // 名单什么时候拉的
	self     int64                  // 她自己的号
	target   int64                  // 贴表情贴在哪条上

	drawWait func(time.Duration) // 群聊这一轮只加一次绘图时间
}

func (c *Chat) Run(in *infra.Inbox, history memory.History) {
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
		c.away = new(sync.Map)
		c.route = rand.Text()
	}
	if err := c.warm(); err != nil {
		log.Printf("聊天 %d 没准备好: %v", c.Group, err)
	} else if err = c.settle(); err != nil {
		log.Printf("换版没收好尾: %v", err)
	}
	var last, idle time.Time
	night := time.After(NextDream())
	var calls chan capabilities.Call
	if c.Group == 0 {
		calls = c.MCP.Calls // 转到后台的那一轮还会用工具
	}
	for {
		r := c.replies.Load()
		var chime <-chan time.Time
		if c.Group != 0 {
			minutes := r.value(c.Group, "chime")
			if minutes == 0 {
				c.quiet = 0
			}
			if minutes > 0 && c.quiet >= r.value(c.Group, "chimeMessages") {
				due := idle.Add(time.Duration(r.value(c.Group, "quietSeconds")) * time.Second)
				if due.Sub(last) >= time.Duration(minutes)*time.Minute {
					chime = time.After(time.Until(due))
				}
			}
		}
		var batch []infra.Message
		select {
		case <-r.changed:
			continue
		case _, ok := <-in.Ready:
			if !ok {
				return
			}
			batch = in.Take(nil)
		case <-chime:
			if r != c.replies.Load() || len(in.Ready) > 0 {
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
		case call := <-calls:
			call.Reply <- c.serve(context.Background(), call, true)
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

// 私聊里她忙了这么久，对方又说话了，手上的活就带着会话转到后台，这边换个会话回他。
var Busy = 15 * time.Second

var errAway = errors.New("转到后台了")

// forget 抹掉对方撤回的话，聊天记录里也抹。这一轮她还没开口就作废，照剩下的重想。
func (c *Chat) forget() bool {
	erase := func(l memory.Line) bool {
		if _, gone := c.in.Gone.LoadAndDelete(l.ID); !gone {
			return false
		}
		if c.Room != nil {
			if err := c.Room.Withdraw(l.ID); err != nil {
				log.Printf("群 %d 撤回记录：%v", c.Group, err)
			}
		}
		if err := l.Erase(filepath.Join(c.Home, "journal")); err != nil {
			log.Printf("撤回的没抹掉: %v", err)
		}
		if c.away != nil {
			c.away.Range(func(key, v any) bool {
				p := v.(attachments)
				if l.ID == p.request.ID || l.ID == p.request.QuotedID || l.ID == p.original.ID || l.ID == p.result.ID {
					c.away.Delete(key)
				}
				return true
			})
		}
		c.calls = slices.DeleteFunc(c.calls, func(m infra.Content) bool { return m.ID == l.ID })
		for i, m := range c.calls {
			if m.QuotedID == l.ID {
				c.calls[i].Quoted = ""
			}
		}
		c.state, c.void = Session{}, !c.spoke
		return true
	}
	c.history.Lines = slices.DeleteFunc(c.history.Lines, erase)
	c.history.Older = slices.DeleteFunc(c.history.Older, erase)
	return c.void
}

func (c *Chat) turn(batch []infra.Message) (err error) {
	defer func() { c.calls, c.media, c.void = nil, attachments{}, false }()
	c.Agents.Busy.Add(1)
	defer c.Agents.Busy.Add(-1)
	const normal = 3 * time.Minute
	limit := normal + maxDrawWait
	if c.Group == 0 {
		limit = time.Hour
	}
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	if c.Group != 0 {
		// 模型和工具共用同一个取消信号，首次开画时才按本次时限推迟截止时间。
		var expire context.CancelCauseFunc
		ctx, expire = context.WithCancelCause(ctx)
		defer expire(nil)
		end := time.Now().Add(normal)
		timer := time.AfterFunc(normal, func() { expire(context.DeadlineExceeded) })
		c.drawWait = func(extra time.Duration) {
			if timer.Stop() {
				timer.Reset(time.Until(end.Add(extra)))
			}
		}
		defer func() {
			timer.Stop()
			if errors.Is(err, context.Canceled) && context.Cause(ctx) == context.DeadlineExceeded {
				err = context.DeadlineExceeded
			}
			c.drawWait = nil
		}()
	}
	if len(batch) > 0 {
		m := batch[0]
		switch m.Notice {
		case "recall":
			c.forget()
			return c.Room.Withdraw(m.ID)
		case "stop":
			return c.Room.Stop(m.User)
		}
	}
	if !c.in.Start(cancel) {
		return nil
	}
	if len(batch) > 0 && batch[0].News != "" {
		if err := c.follow(ctx, batch[0]); err != nil && ctx.Err() == nil {
			log.Printf("群 %d 回访：%v", c.Group, err)
		}
		return nil
	}
	if c.idle() {
		c.state = Session{}
	}
	room := c.in
	if c.Primary != nil {
		room = c.Primary
	}
	var partner int64
	var spent *infra.ACP
	var deadline <-chan time.Time
collect:
	for len(batch) > 0 {
		c.meet(ctx, batch)
		ambient := 0
		for _, m := range batch {
			if m.Report != nil {
				if err := c.forwardReport(ctx, m); err != nil {
					log.Printf("群 %d 的任务回报：%v", m.Group, err)
				}
				continue
			}
			if m.Outgoing != "" {
				if err := c.deliver(ctx, memory.Line{Text: m.Outgoing}, infra.Text(m.Outgoing)); err != nil {
					return err
				}
				continue
			}
			if handled, err := c.review(ctx, m); err != nil {
				return err
			} else if handled {
				continue
			}
			msg := c.QQ.Read(ctx, m, c.people)
			if cmd := strings.Fields(msg.Written); len(cmd) > 0 && (cmd[0] == "/config" || cmd[0] == "/reload") {
				if c.QQ != nil && c.Group == 0 && m.User == c.Owner && len(m.Message) == 1 && m.Message[0].Type == "text" {
					answer, err := c.configure(cmd)
					if err != nil {
						return err
					}
					if _, err = c.QQ.Send(ctx, 0, c.Owner, answer, infra.Text(answer)); err != nil {
						return err
					}
				}
				continue
			}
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
			if answer, err := c.command(m.User, msg.Text); err != nil {
				return err
			} else if answer != "" {
				if _, err = c.QQ.Send(ctx, c.Group, c.Owner, answer, infra.Text(answer)); err != nil {
					return err
				}
				// 换了模型就先把会话备好，下一句不用等
				if err = c.prepare(ctx, nil); err != nil {
					return err
				}
				continue
			}
			other := c.Group != 0 && msg.Other && !msg.At
			called := c.Group == 0 || m.User < 0 || msg.At
			if !other && !called {
				called = slices.ContainsFunc(c.Names, func(name string) bool { return strings.Contains(msg.Text, name) })
			}
			window := time.Duration(c.replies.Load().value(c.Group, "followupSeconds")) * time.Second
			hit := called || !other && m.User == c.partner && time.Since(c.answered) < window
			// 只限制快速互引和自动接话。直接喊名字仍能开口，本人不受限。
			if hit && m.User > 0 && m.User != c.Owner && (msg.At || !called) && room.Repeating(m.User) {
				continue
			}
			line := memory.Line{ID: m.ID, Reply: msg.QuotedID, Sources: cited, Indirect: msg.Indirect || msg.Quote != "" && msg.QuotedID == 0, User: m.User, Name: msg.Name, Text: capabilities.Clip(msg.Quote + msg.Text), Called: hit, Images: msg.Images}
			if msg.Direct != "" {
				line.ImageFor = m.User
			}
			if err := c.record(line); err != nil {
				return err
			}
			if other {
				// 明确在叫别人，留下上下文，不把这句当续聊或插话的契机。
				ambient, c.quiet = 0, 0
				if m.User == c.partner {
					c.partner = 0
				}
				continue
			}
			if m.User > 0 {
				ambient++
				c.self, c.target = m.Self, m.ID
			}
			if hit {
				if deadline == nil {
					deadline = time.After(MaxWait)
				}
				partner = m.User
				c.calls = append(c.calls, msg)
			}
		}
		if partner == 0 {
			c.quiet += ambient
			return nil
		}
		select {
		case _, ok := <-c.in.Ready:
			if !ok {
				break collect
			}
			batch = c.in.Take(batch)
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(Pause):
			break collect
		case <-deadline:
			break collect
		}
	}
again:
	c.forget()
	c.void = false
	b := c.Room.View()
	c.history.Lines = slices.DeleteFunc(c.history.Lines, b.Hides)
	c.history.Older = slices.DeleteFunc(c.history.Older, b.Hides)
	if len(c.history.Lines) == 0 || partner != 0 && len(c.calls) == 0 {
		return nil
	}
	owner := c.Group == 0 || len(c.calls) > 0 && c.calls[0].User == c.Owner
	for _, m := range c.calls {
		if partner = m.User; partner < 0 {
			partner = c.Owner // 后台的活是替他干的，接话的多半是他
			continue
		}
		c.self, c.target = m.Self, m.ID
	}
	c.quiet = 0
	if c.Group == 0 && c.QQ != nil {
		if err := c.QQ.Typing(ctx, c.Owner); err != nil {
			return err
		}
	}
	if err := c.prepare(ctx, spent); err != nil {
		return err
	}
	if c.Group != 0 {
		c.Seen = map[int64]int64{}
		c.Used = map[int64]bool{}
		for _, m := range c.calls {
			c.Cite(m.ID, m.QuotedID)
		}
		for _, l := range c.history.Lines {
			if l.User > 0 && l.ID != 0 {
				c.Seen[l.ID] = l.User
				if c.Used[l.ID] {
					c.Cite(l.Sources...)
				}
			}
		}
	}
	var index string
	if c.state.Read.IsZero() {
		var err error
		if index, err = c.Index(); err != nil {
			return err
		}
	}
	m := c.drawRequest()
	text, pictures := c.unread()
	text = c.company(false) + text
	if c.Group != 0 {
		p := c.people[c.Owner]
		if name := cmp.Or(p.Card, p.Nickname); name != "" {
			text = fmt.Sprintf("（本群维护者的显示名是 %q，仅供联系，身份只认「最熟的那位」标注）\n%s", name, text)
		}
	}
	if partner == 0 {
		text += "（没人叫你。有想接的就接一句，没有就 [[noreply]]）"
	}
	var blocks []infra.Block
	// 只给模型看四张图，不能让后来的闲聊挤掉这次指定的参考图。
	if len(pictures) > 4 {
		n := len(pictures) - 4
		for _, p := range pictures[:n] {
			if p.id == m.ID && p.url == cmp.Or(m.Direct, m.Quoted) {
				pictures[n] = p
				break
			}
		}
		pictures = pictures[n:]
	}
	c.media = attachments{request: m, chat: ToolContext(c.Group, c.calls)}
	for _, p := range pictures {
		b, err := infra.Image(ctx, p.url)
		if err != nil {
			log.Printf("聊天 %d 的图没取到: %v", c.Group, err)
			b = infra.Block{Type: "text", Text: "（没取到）"}
		} else {
			c.image = b
			if p.id == m.ID && p.url == cmp.Or(m.Direct, m.Quoted) {
				c.media.ref = b.Data
				if p.id == c.target && p.url == m.Direct {
					c.media.input = b.Data
				}
			}
		}
		blocks = append(blocks, infra.Block{Type: "text", Text: p.who + "那句里的图："}, b)
	}
	if m.User > 0 {
		var refs string
		switch {
		case c.media.ref != nil && m.Direct != "":
			refs = "这条消息的附图"
		case c.media.ref != nil:
			refs = "这条消息引用的图"
		case m.Quote == "" && m.Direct == "":
			original, result := c.history.Drawings(m.User)
			c.media.original, c.media.result = original, result
			if original.ID != 0 {
				refs += " original 对方发的图 " + original.Time.Format("15:04")
			}
			if result.ID != 0 {
				refs += " result 你给对方画的图 " + result.Time.Format("15:04")
			}
		}
		if refs != "" {
			text = "（对方明确要求改图时可直接用 draw，edit=true，不用让对方重发或引用。可用参考：" + refs + "）\n" + text
		}
	}
	blocks = append(blocks, infra.Block{Type: "text", Text: index + text})
	c.spoke = false
	if c.in.Extra != nil {
		c.in.Talking(partner)
		defer c.in.Talking(0)
	}
	heard, tokens, err := c.prompt(ctx, blocks, owner, c.say)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if c.void {
		goto again
	}
	if _, ok := errors.AsType[infra.SwitchAGY](err); ok && !heard && !c.spoke {
		spent = c.acp
		c.state = Session{}
		goto again
	}
	if err == errAway {
		return c.save(Session{})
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
			room.Answered(partner)
		}
	}
	c.failed = ""
	return c.save(Session{c.state.ID, c.state.Hash, time.Now(), tokens})
}

// 加群审核和核心上线只走本人私聊。附言不送模型，桥的 flag 不出进程。
func (c *Chat) review(ctx context.Context, m infra.Message) (bool, error) {
	if c.Group != 0 || c.QQ == nil {
		return false, nil
	}
	var answer string
	if r := m.Request; r != nil {
		if c.pending == nil {
			c.pending = map[string]infra.Request{}
		}
		id := rand.Text()[:8]
		c.pending[id] = *r
		what := "申请加入群"
		if r.Sub == "invite" {
			what = "邀请我加入群"
		}
		answer = fmt.Sprintf("%d %s %d，附言 %q。回复 /approve %s 或 /reject %s", r.User, what, r.Group, r.Comment, id, id)
	} else {
		if m.User != c.Owner || len(m.Message) != 1 || m.Message[0].Type != "text" {
			return false, nil
		}
		cmd := strings.Fields(m.Message[0].Data.Text)
		if len(cmd) == 2 && (cmd[0] == "/deploy" || cmd[0] == "/discard") {
			answer, err := c.decide(ctx, cmd[1], cmd[0] == "/deploy")
			if err != nil {
				return true, err
			}
			return true, c.deliver(ctx, memory.Line{Text: answer}, infra.Text(answer))
		}
		if len(cmd) != 2 || (cmd[0] != "/approve" && cmd[0] != "/reject") {
			return false, nil
		}
		r, ok := c.pending[cmd[1]]
		answer = "没有这条待审核的请求"
		if ok {
			delete(c.pending, cmd[1])
			if err := c.QQ.Review(ctx, r, cmd[0] == "/approve"); err != nil {
				return true, err
			}
			answer = fmt.Sprintf("群 %d 的请求已处理", r.Group)
		}
	}
	_, err := c.QQ.Send(ctx, 0, c.Owner, answer, infra.Text(answer))
	return true, err
}

// command 办本人的斜杠命令。不经过模型，哪家的额度用完了都换得动。
func (c *Chat) command(user int64, text string) (string, error) {
	name, rest, _ := strings.Cut(strings.TrimPrefix(strings.TrimSpace(text), "@你 "), " ")
	name, slash := strings.CutPrefix(name, "/")
	if user != c.Owner || !slash {
		return "", nil
	}
	if name == "back" {
		return c.back(), nil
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
	for _, name := range slices.Sorted(maps.Keys(c.Models)) {
		if name != c.using() {
			names = append(names, "/"+name)
		}
	}
	return strings.Join(names, " ")
}

// meet 认一认群里的人。名单留一天，来了生人就重拉，但十分钟里最多拉一次。
func (c *Chat) meet(ctx context.Context, batch []infra.Message) {
	stranger := slices.ContainsFunc(batch, func(m infra.Message) bool { return m.User > 0 && c.people[m.User].ID == 0 })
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

type picture struct {
	who, url string
	id       int64
}

// 她还没看过的原文和最后几张图，没叫她的也算。隔得久了插一个时间，不然她不知道冷场过。
func (c *Chat) unread() (string, []picture) {
	var b strings.Builder
	var pictures []picture
	var last time.Time
	seen := map[int64]bool{}
	for _, l := range c.history.Lines {
		if l.Time.After(c.state.Read) {
			if l.Time.Sub(last) > 30*time.Minute {
				fmt.Fprintf(&b, "（%s）\n", l.Time.Format("1月2日 15:04"))
			}
			who := l.Name
			if l.User == 0 {
				who = "你"
			}
			if c.Group != 0 && l.User != 0 {
				// 名片是自己填的，不能让人冒充
				who = infra.Indent(strings.ReplaceAll(who, "最熟的那位", "") + c.tags(l.User, seen[l.User]))
				if l.ID != 0 {
					fmt.Fprintf(&b, "〔%s #%d〕", l.Speaker(), l.ID)
				}
				seen[l.User] = true
			}
			if l.Called && c.Group != 0 {
				who += "→你"
			}
			if l.Status != "" {
				who += "（" + l.Status + "发没发出去）"
			}
			fmt.Fprintf(&b, "%s：%s\n", who, infra.Indent(l.Text))
			for _, url := range l.Images {
				pictures = append(pictures, picture{l.Name, url, l.ID})
			}
		}
		last = l.Time
	}
	return b.String(), pictures
}

// tags 是跟在名字后面的身份。群里的职位和头衔，一批里只在头一次写。
func (c *Chat) tags(user int64, seen bool) string {
	var tags []string
	if user == c.Owner {
		tags = append(tags, "最熟的那位")
	}
	if p := c.people[user]; !seen {
		if role := map[string]string{"owner": "群主", "admin": "管理员"}[p.Role]; role != "" {
			tags = append(tags, role)
		}
		if p.Title != "" {
			tags = append(tags, "头衔「"+p.Title+"」")
		}
	}
	if tags == nil {
		return ""
	}
	return "（" + strings.Join(tags, "，") + "）"
}

var (
	sticker = regexp.MustCompile(`\[\[表情[:：]([^\]]+)\]\]`)
	react   = regexp.MustCompile(`\[\[贴[:：]([^\]]+)\]\]`)
	link    = regexp.MustCompile(`\[([^\]]+)\]\((https?://[^)\s]+)\)`)
)

func (c *Chat) say(ctx context.Context, reply string) error {
	for _, match := range react.FindAllStringSubmatch(reply, -1) {
		if c.Group == 0 || c.forget() {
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
	reply = link.ReplaceAllString(react.ReplaceAllString(reply, ""), "$1 $2") // QQ 不认 Markdown
	if strings.Contains(reply, "[[noreply]]") {
		return nil
	}
	reply = sticker.ReplaceAllString(reply, "[[split]]$0[[split]]")
	for i, part := range strings.Split(reply, "[[split]]") {
		if part = strings.TrimSpace(part); part == "" {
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
			time.Sleep(min(3*time.Second, time.Duration(utf8.RuneCountInString(part))*100*time.Millisecond))
		}
		if err := c.send(ctx, memory.Line{Text: part}); err != nil {
			return err
		}
	}
	return nil
}

// 群里一条比这还长，就折成一张聊天记录，免得刷屏。
const long = 300

// send 发一条。不给 parts 就发 text 本身。
func (c *Chat) send(ctx context.Context, line memory.Line, parts ...infra.Part) (err error) {
	if c.forget() {
		return errors.New("有话被撤回，没发")
	}
	c.spoke = true
	if c.Group != 0 {
		line.Sources = slices.Sorted(maps.Keys(c.Used))
	}
	return c.deliver(ctx, line, parts...)
}

// 主动分享和上线回执独立于聊天回复，保留禁言取消和发送记录。
func (c *Chat) deliver(ctx context.Context, line memory.Line, parts ...infra.Part) (err error) {
	text := line.Text
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if parts == nil && c.Group != 0 && utf8.RuneCountInString(text) > long {
		line.ID, err = c.QQ.Fold(ctx, c.Group, c.Owner, c.self, c.Names[0], strings.Split(text, "\n\n"))
	} else {
		if parts == nil {
			if c.Group != 0 && len(c.calls) == 0 {
				parts = []infra.Part{infra.Text(text)}
			} else {
				parts = c.address(text)
			}
		}
		if c.Primary != nil && c.target != 0 {
			parts = append([]infra.Part{infra.Reply(c.target)}, parts...)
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

func (c *Chat) record(l memory.Line) error {
	l.Time, l.Group = time.Now(), c.Group
	if err := l.Append(filepath.Join(c.Home, "journal")); err != nil {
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
	if _, e := c.QQ.Send(context.Background(), 0, c.Owner, text, infra.Text(text)); e != nil {
		log.Print(e)
	}
}

const finishSearch = "停止查询，不再调用工具。用已有线索直接回答刚才的问题，没查实就直说，不重复已经发过的内容。"

// prompt 跑一轮：她说一句就发一句，要用工具就当场给，直到她说完。
func (c *Chat) prompt(ctx context.Context, blocks []infra.Block, owner bool, say func(context.Context, string) error) (heard bool, tokens int, err error) {
	const maxQueries, answerTime = 4, 25 * time.Second
	group := c.Group != 0 && len(c.calls) != 0
	until := time.Now().Add(90 * time.Second)
	var used int
	var stop <-chan time.Time
	closing := false
	acted := false
start:
	first, _, _ := strings.Cut(c.history.Lines[len(c.history.Lines)-1].Text, "\n")
	j := &job{acp: c.acp, route: c.route, ticket: ticket{Chat: true, Session: c.state.ID, First: first, Task: first}}
	if group {
		j.search = make(chan struct{}, maxQueries+1)
	}
	j.do = func(ctx context.Context, blocks []infra.Block) error { return c.speak(ctx, j, blocks) }
	deadline, _ := ctx.Deadline()
	c.begin(j, time.Until(deadline), blocks)
	var busy <-chan time.Time
	if c.Group == 0 && owner {
		busy = time.After(Busy)
	}
loop:
	for {
		select {
		case <-ctx.Done():
			j.cancel()
			return heard, 0, ctx.Err()
		case <-j.search:
			acted = true
			used++
			if closing || used > maxQueries || !time.Now().Before(until) {
				break loop
			}
			stop = time.After(time.Until(until))
		case <-stop:
			break loop
		case text := <-j.said:
			heard = true
			err = errors.Join(err, say(ctx, text))
		case call := <-c.MCP.Calls:
			if c.Group != 0 || call.Route == c.route {
				acted = true
			}
			if !closing && (!group || !call.Lookup()) {
				stop = nil // 查询时限不打断画图、配音和派工。
				call.Reply <- c.serve(ctx, call, owner)
				continue
			}
			// 原生搜索通知和 MCP 请求可能同时就绪，先计入在途通知。
			for range len(j.search) {
				<-j.search
				used++
			}
			used++
			var content []infra.Block
			if !closing && used <= maxQueries && time.Now().Before(until) {
				lookup, cancel := context.WithDeadline(ctx, until)
				content = c.serve(lookup, call, owner)
				if lookup.Err() != nil {
					content = nil
				}
				cancel()
			}
			if closing || used >= maxQueries || !time.Now().Before(until) {
				content = append(content, infra.Block{Type: "text", Text: finishSearch})
				stop = time.After(answerTime)
			} else {
				stop = time.After(time.Until(until))
			}
			call.Reply <- content
			if closing || used > maxQueries+1 {
				break loop
			}
		case <-j.done:
			if len(j.said) == 0 {
				if change, ok := errors.AsType[infra.SwitchAGY](j.err); ok && acted {
					return heard, j.tokens, errors.Join(change.Unwrap(), err)
				}
				return heard, j.tokens, errors.Join(j.err, err)
			}
		case <-busy:
			if !j.over() && c.in.Has(c.Owner) && !c.forget() && c.state.ID != "" {
				if err := c.register(j); err != nil {
					return heard, 0, err
				}
				c.away.Store(j.route, c.media)
				c.route = rand.Text()
				go c.report(j, j.run)
				text := fmt.Sprintf("%d 号活：「%s」还没做完，接着做，做完来报", j.ID, j.First)
				if err := c.record(memory.Line{User: -1, Name: "后台", Text: text, Called: true}); err != nil {
					return heard, 0, err
				}
				return heard, 0, errAway
			}
			busy = time.After(Busy / 15)
		}
	}

	// 内置搜索没有 MCP 回调可送提示。先等这一轮取消，再让原会话只收尾一次。
	j.cancel()
	select {
	case <-j.done:
	case <-ctx.Done():
		return heard, 0, ctx.Err()
	}
	if c.forget() || c.state.ID == "" || ctx.Err() != nil || err != nil {
		return heard, 0, errors.Join(err, ctx.Err())
	}
	// 截止时可能刚好已有完整答复在排队。
	for len(j.said) > 0 {
		heard = true
		err = errors.Join(err, say(ctx, <-j.said))
	}
	if !errors.Is(j.err, context.Canceled) || err != nil {
		return heard, j.tokens, errors.Join(err, j.err)
	}
	if !closing {
		closing = true
		stop = time.After(answerTime)
		blocks = []infra.Block{{Type: "text", Text: finishSearch}}
		goto start
	}
	if !c.spoke {
		err = say(ctx, "这次没查到能确认的结果，先不猜了。")
	}
	return true, 0, err
}

// 同一个人的图和要求可以分两条发。后台通知不替换正在说话的人。
func (c *Chat) drawRequest() (req infra.Content) {
	if c.QQ == nil {
		return
	}
	for _, m := range slices.Backward(c.calls) {
		if m.User <= 0 {
			continue
		}
		if req.User != 0 && req.User != m.User {
			break
		}
		req = m
		if m.Direct != "" || m.Quote != "" {
			break
		}
	}
	return
}

func (c *Chat) endpoint() string {
	if c.Group != 0 {
		return c.MCP.URL
	}
	return c.MCP.URL + "?" + c.route
}

type attachments struct {
	chat             capabilities.Context
	request          infra.Content
	input, ref       []byte
	original, result memory.Line
}

// ToolContext 只认本轮触发消息。插话不能借用上一轮的说话人。
func ToolContext(group int64, calls []infra.Content) capabilities.Context {
	chat := capabilities.Context{Chat: "private"}
	if group != 0 {
		chat.Chat, chat.Group = "group", group
	}
	for _, m := range calls {
		if m.User <= 0 {
			continue
		}
		if chat.User != 0 && chat.User != m.User {
			chat.User, chat.Mentions, chat.Ambiguous = 0, nil, true
			break
		}
		chat.User = m.User
		for _, id := range m.Mentions {
			if !slices.Contains(chat.Mentions, id) {
				chat.Mentions = append(chat.Mentions, id)
			}
		}
	}
	return chat
}

func (c *Chat) drawInput(ctx context.Context, p attachments, raw json.RawMessage) ([]byte, error) {
	m := p.request
	var req struct {
		Edit      bool
		Reference string
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, err
	}
	if !req.Edit || m.User == 0 {
		return nil, nil
	}
	if m.Direct != "" || m.Quote != "" {
		if _, gone := c.in.Gone.Load(m.QuotedID); m.Direct == "" && gone {
			return nil, errors.New("引用的消息已撤回")
		}
		return p.ref, nil
	}
	if req.Reference != "" && req.Reference != "original" && req.Reference != "result" {
		return nil, errors.New("改图参考只能选 original 或 result")
	}
	original, result := p.original, p.result
	ref := original
	if req.Reference == "result" || req.Reference == "" && result.Time.After(original.Time) {
		ref = result
	}
	if !ref.Available() {
		return nil, nil
	}
	return c.QQ.Picture(ctx, c.Group, cmp.Or(ref.User, m.Self), ref.ID)
}

var bindGame = regexp.MustCompile(`^(?:海斗(?:绑定|改绑)|(?:绑定|改绑)海斗)[ ：:]*([^#＃\r\n]+[#＃][0-9]{5})[。！!]?$`)

// 未读消息里也有旁人的话。只有本轮直接请求的原文能授权修改绑定。
func (c *Chat) checkBinding(raw json.RawMessage) error {
	var a struct {
		Action string
		Source int64
		GameID string `json:"game_id"`
	}
	if err := json.Unmarshal(raw, &a); err != nil {
		return err
	}
	if a.Action != "bind" && a.Action != "unbind" {
		return nil
	}
	for _, m := range c.calls {
		if a.Source == 0 || m.ID != a.Source || m.User <= 0 || m.Indirect || m.Quote != "" || m.QuotedID != 0 {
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
			text = strings.TrimLeft(text[len(prefix):], " ,，、:：")
		}
		if a.Action == "unbind" {
			if t := strings.TrimRight(text, "。！!"); t == "解绑海斗" || t == "海斗解绑" {
				return nil
			}
		} else if id := bindGame.FindStringSubmatch(text); id != nil && strings.ReplaceAll(id[1], "＃", "#") == strings.ReplaceAll(a.GameID, "＃", "#") {
			return nil
		}
	}
	return errors.New("请本人单独发「绑定海斗 游戏名#五位数字」或「解绑海斗」，不要引用或转发。")
}

func (c *Chat) serve(ctx context.Context, call capabilities.Call, owner bool) []infra.Block {
	start := time.Now()
	p := c.media
	away := c.away != nil && call.Route != c.route
	if c.in != nil {
		c.forget()
	}
	if c.in != nil && !away && (c.void || c.state.ID == "") {
		return []infra.Block{{Type: "text", Text: "消息已撤回，停止处理。"}}
	}
	if away {
		saved, ok := c.away.Load(call.Route)
		if !ok {
			return []infra.Block{{Type: "text", Text: "原来的任务已结束或消息已撤回。"}}
		}
		p = saved.(attachments)
	} else if c.in != nil {
		p.chat = ToolContext(c.Group, c.calls)
	}
	input := p.input
	var content []infra.Block
	var err error
	var drawer int64
	var drawTimeout time.Duration
	if call.Name == "haidou_player" && c.Group != 0 && !p.chat.Ambiguous {
		err = c.checkBinding(call.Arguments)
	}
	if call.Name == "draw" {
		drawTimeout = c.drawTimeout()
		drawer = p.request.User
		input, err = c.drawInput(ctx, p, call.Arguments)
		if err == nil && c.drawWait != nil {
			c.drawWait(drawTimeout)
			c.drawWait = nil
		}
	}
	if err == nil {
		content, err = call.Run(ctx, c.MCP.Load().Tools, owner, c.Notes, c.Env, p.chat, input, drawTimeout, func(text, kind string, data []byte) error {
			line := memory.Line{Text: text}
			if kind == "image" {
				line.ImageFor = drawer
			}
			if away {
				c.forget()
				if _, ok := c.away.Load(call.Route); !ok {
					return errors.New("消息已撤回，没发")
				}
				return c.deliver(ctx, line, infra.File(kind, data))
			}
			return c.send(ctx, line, infra.File(kind, data))
		})
	}
	log.Printf("聊天 %d 用了 %s，%.1f 秒，错误 %v", c.Group, call.Name, time.Since(start).Seconds(), err)
	if err != nil {
		content = []infra.Block{{Type: "text", Text: err.Error()}}
	}
	return content
}
