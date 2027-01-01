package mind

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/sbot5/soyo/internal/capabilities"
	"github.com/sbot5/soyo/internal/infra"
	"github.com/sbot5/soyo/internal/memory"
)

type Config struct {
	Chime         int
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
	failed   string // 上一轮没跑成的原因
	stickers map[string]string
	input    []byte          // 只取这一轮调用者直接附上的图片，不能把旁人的图送出去
	image    infra.Block     // 她最近看到的一张图，存表情用
	quiet    int             // 上次开口以后，攒了几条没叫她的话
	spoke    bool            // 这一轮发过东西没有，语音和图也算
	calls    []infra.Message // 这一轮叫她的
	void     bool            // 这一轮作废了
	history  []memory.Line
	pending  map[string]infra.Request
	state    Session
	partner  int64 // 刚才在跟谁说话，until 之前他接着说不用再 @
	until    time.Time
	people   map[int64]infra.Member // 群名单
	met      time.Time              // 名单什么时候拉的
	self     int64                  // 她自己的号
	target   int64                  // 贴表情贴在哪条上
}

func (c *Chat) Run(in *infra.Inbox, history []memory.Line) {
	c.history, c.in = history, in
	if c.Primary != nil {
		for range in.Ready {
			if err := c.turn(in.Take(nil)); err != nil && !errors.Is(err, context.Canceled) {
				c.fail(err)
			}
			c.state, c.calls = Session{}, nil
		}
		return
	}
	if err := c.warm(); err != nil {
		log.Printf("聊天 %d 没准备好: %v", c.Group, err)
	} else if err = c.settle(); err != nil {
		log.Printf("换版没收好尾: %v", err)
	}
	var chime <-chan time.Time
	var next time.Time
	night := time.After(NextDream())
	var calls chan capabilities.Call
	if c.Group == 0 {
		calls = c.MCP.Calls // 转到后台的那一轮还会用工具
	}
	for {
		var batch []infra.Message
		select {
		case _, ok := <-in.Ready:
			if !ok {
				return
			}
			batch = in.Take(nil)
		case <-chime:
			next = time.Now().Add(time.Duration(c.Chime) * time.Minute)
		case <-night:
			c.forget()
			if err := c.dream(); err != nil {
				log.Printf("聊天 %d 整理记忆: %v", c.Group, err)
			}
			night = time.After(NextDream())
			continue
		case call := <-calls:
			c.serve(context.Background(), call, true)
			continue
		}
		chime = nil
		if err := c.turn(batch); errors.Is(err, context.Canceled) {
			c.state = Session{}
		} else if err != nil {
			c.fail(err)
		}
		if c.Chime > 0 && c.quiet >= 15 && time.Now().Add(Quiet).After(next) {
			chime = time.After(Quiet)
		}
	}
}

// 叫到她以后停两秒再想，免得别人一句话分几条发，她每条都回。聊热了安静四十五秒才插话。
var Pause, MaxWait, Quiet = 2 * time.Second, 6 * time.Second, 45 * time.Second

// 私聊里她忙了这么久，对方又说话了，手上的活就带着会话转到后台，这边换个会话回他。
var Busy = 15 * time.Second

var errAway = errors.New("转到后台了")

// forget 抹掉对方撤回的话，聊天记录里也抹。这一轮她还没开口就作废，照剩下的重想。
func (c *Chat) forget() bool {
	c.history = slices.DeleteFunc(c.history, func(l memory.Line) bool {
		if _, gone := c.in.Gone.LoadAndDelete(l.ID); !gone {
			return false
		}
		if err := l.Erase(filepath.Join(c.Home, "journal")); err != nil {
			log.Printf("撤回的没抹掉: %v", err)
		}
		c.calls = slices.DeleteFunc(c.calls, func(m infra.Message) bool { return m.ID == l.ID })
		c.state, c.void = Session{}, !c.spoke
		return true
	})
	return c.void
}

func (c *Chat) turn(batch []infra.Message) error {
	c.calls = nil
	defer func() { c.input = nil }()
	c.Agents.Busy.Add(1)
	defer c.Agents.Busy.Add(-1)
	limit := 3 * time.Minute
	if c.Group == 0 {
		limit = time.Hour
	}
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	if !c.in.Start(cancel) {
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
				if err := c.deliver(ctx, m.Outgoing, infra.Text(m.Outgoing)); err != nil {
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
			if answer, err := c.command(m.User, msg.Text); err != nil {
				return err
			} else if answer != "" {
				if err = c.QQ.Send(ctx, c.Group, c.Owner, answer, infra.Text(answer)); err != nil {
					return err
				}
				// 换了模型就先把会话备好，下一句不用等
				if err = c.prepare(ctx); err != nil {
					return err
				}
				continue
			}
			called := c.Group == 0 || m.User < 0 || msg.At || slices.ContainsFunc(c.Names, func(name string) bool { return strings.Contains(msg.Text, name) })
			hit := called || m.User == c.partner && time.Now().Before(c.until)
			// 只限制快速互引和自动接话。直接喊名字仍能开口，本人不受限。
			if hit && m.User > 0 && m.User != c.Owner && (msg.At || !called) && room.Repeating(m.User) {
				continue
			}
			if err := c.record(memory.Line{ID: m.ID, User: m.User, Name: msg.Name, Text: capabilities.Clip(msg.Quote + msg.Text), Called: called, Images: msg.Images}); err != nil {
				return err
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
				c.calls = append(c.calls, m)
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
	if c.forget(); len(c.history) == 0 || partner != 0 && len(c.calls) == 0 {
		return nil
	}
	c.void = false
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
	if err := c.prepare(ctx); err != nil {
		return err
	}
	var index string
	if c.state.Read.IsZero() {
		var err error
		if index, err = c.Index(); err != nil {
			return err
		}
	}
	text, pictures := c.unread()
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
	c.input = nil
	for _, p := range pictures {
		b, err := infra.Image(ctx, p.url)
		if err != nil {
			log.Printf("聊天 %d 的图没取到: %v", c.Group, err)
			b = infra.Block{Type: "text", Text: "（没取到）"}
		} else {
			c.image = b
			if n := len(c.calls); n > 0 && p.id == c.target {
				for _, part := range c.calls[n-1].Message {
					if part.Type == "image" && part.Data.URL == p.url {
						c.input = b.Data
					}
				}
			}
		}
		blocks = append(blocks, infra.Block{Type: "text", Text: p.who + "那句里的图："}, b)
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
		c.partner, c.until = partner, time.Now().Add(time.Minute)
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
			return true, c.deliver(ctx, answer, infra.Text(answer))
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
	return true, c.QQ.Send(ctx, 0, c.Owner, answer, infra.Text(answer))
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
		return fmt.Sprintf("（现在是 %s，能换 %s。后面加 all 就全部聊天一起换）", c.using(), c.others()), nil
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
	for _, l := range c.history {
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
				who = strings.ReplaceAll(who, "最熟的那位", "") + c.tags(l.User, seen[l.User])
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
	return b.String(), pictures[max(0, len(pictures)-4):]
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
			if err = c.send(ctx, "[表情] "+name, infra.File("sticker", data)); err != nil {
				return err
			}
			continue
		}
		if i > 0 {
			// 像打字一样停一下
			time.Sleep(min(3*time.Second, time.Duration(utf8.RuneCountInString(part))*100*time.Millisecond))
		}
		if err := c.send(ctx, part); err != nil {
			return err
		}
	}
	return nil
}

// 群里一条比这还长，就折成一张聊天记录，免得刷屏。
const long = 300

// send 发一条。不给 parts 就发 text 本身。
func (c *Chat) send(ctx context.Context, text string, parts ...infra.Part) (err error) {
	if c.forget() {
		return errors.New("有话被撤回，没发")
	}
	c.spoke = true
	return c.deliver(ctx, text, parts...)
}

// 主动分享和上线回执独立于聊天回复，保留禁言取消和发送记录。
func (c *Chat) deliver(ctx context.Context, text string, parts ...infra.Part) (err error) {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if parts == nil && c.Group != 0 && utf8.RuneCountInString(text) > long {
		err = c.QQ.Fold(ctx, c.Group, c.Owner, c.self, c.Names[0], strings.Split(text, "\n\n"))
	} else {
		if parts == nil {
			parts = c.address(text)
		}
		if c.Primary != nil && c.target != 0 {
			parts = append([]infra.Part{infra.Reply(c.target)}, parts...)
		}
		err = c.QQ.Send(ctx, c.Group, c.Owner, text, parts...)
	}
	return c.sent(text, err)
}

func (c *Chat) sent(text string, err error) error {
	l := memory.Line{Name: c.Names[0], Text: text}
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
	c.history = append(c.history, l)
	c.history = c.history[max(0, len(c.history)-30):]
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
	if e := c.QQ.Send(context.Background(), 0, c.Owner, text, infra.Text(text)); e != nil {
		log.Print(e)
	}
}

// prompt 跑一轮：她说一句就发一句，要用工具就当场给，直到她说完。
func (c *Chat) prompt(ctx context.Context, blocks []infra.Block, owner bool, say func(context.Context, string) error) (heard bool, tokens int, err error) {
	first, _, _ := strings.Cut(c.history[len(c.history)-1].Text, "\n")
	j := &job{acp: c.acp, session: c.state.ID, first: first}
	j.do = func(ctx context.Context, blocks []infra.Block) error { return c.speak(ctx, j, blocks) }
	deadline, _ := ctx.Deadline()
	c.begin(j, time.Until(deadline), blocks)
	var busy <-chan time.Time
	if c.Group == 0 && owner {
		busy = time.After(Busy)
	}
	for {
		select {
		case <-ctx.Done():
			j.cancel()
			return heard, 0, ctx.Err()
		case text := <-j.said:
			heard = true
			err = errors.Join(err, say(ctx, text))
		case call := <-c.MCP.Calls:
			c.serve(ctx, call, owner && !c.forget())
		case <-j.done:
			if len(j.said) == 0 {
				return heard, j.tokens, errors.Join(j.err, err)
			}
		case <-busy:
			if !j.over() && c.in.Has(c.Owner) && !c.forget() {
				c.track(j)
				text := fmt.Sprintf("%d 号活：「%s」还没做完，接着做，做完来报", j.id, j.first)
				if err := c.record(memory.Line{User: -1, Name: "后台", Text: text, Called: true}); err != nil {
					return heard, 0, err
				}
				return heard, 0, errAway
			}
			busy = time.After(Busy / 15)
		}
	}
}

func (c *Chat) serve(ctx context.Context, call capabilities.Call, owner bool) {
	start := time.Now()
	content, err := call.Run(ctx, c.MCP.Load().Tools, owner, c.Notes, c.Env, c.input, func(text, kind string, data []byte) error { return c.send(ctx, text, infra.File(kind, data)) })
	log.Printf("聊天 %d 用了 %s，%.1f 秒，错误 %v", c.Group, call.Name, time.Since(start).Seconds(), err)
	if err != nil {
		content = []infra.Block{{Type: "text", Text: err.Error()}}
	}
	call.Reply <- content
}
