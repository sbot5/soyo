package mind

import (
	"context"
	"log"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/sbot5/soyo/internal/capabilities"
	"github.com/sbot5/soyo/internal/infra"
	"github.com/sbot5/soyo/internal/memory"
)

// 报告、主动消息和来源权限只由进程内部添加，不能从 QQ 的 JSON 传入。
type message struct {
	infra.Message
	owner            bool
	control, receipt bool
	Report           *capabilities.Report
	News, Outgoing   string
}

func (r *Runtime) Route(m infra.Message) {
	if req := m.Request; req != nil {
		if req.Sub == "invite" || r.rooms[req.Group] != nil {
			r.privateInbox().Push(message{Message: m})
		}
		return
	}
	cfg := r.current.Load()
	in := r.rooms[m.Group]
	owner := m.User == cfg.Owner
	if in == nil || m.Group == 0 && !owner {
		return
	}
	switch m.Notice {
	case "mute":
		in.mute(m.Mute)
		in.Extra.mute(m.Mute)
		if m.Mute <= 0 {
			return
		}
		m.Notice = "stop"
	case "recall":
		if err := in.room.Withdraw(m.ID); err != nil {
			log.Printf("撤回来源登记失败：%v", err)
		}
		for _, dest := range []*Inbox{in, in.Extra} {
			if dest != nil {
				dest.interrupt(m.ID, false)
				dest.Push(message{Message: m})
			}
		}
		r.jobs.Withdraw(m.Group, m.ID)
		before := in.room.View().PublicRevision
		if err := (memory.Notes{Home: r.home, Group: m.Group, Room: in.room}).Erase(m.ID); err != nil {
			log.Printf("聊天 %d 撤回 #%d：%v", m.Group, m.ID, err)
		}
		if m.Group == 0 && in.room.View().PublicRevision != before {
			for group, room := range r.rooms {
				if group != 0 {
					room.interrupt(0, true)
					room.Extra.interrupt(0, true)
				}
			}
		}
		return
	case "":
		if !owner && slices.Contains(cfg.Bots, m.User) {
			return
		}
	}
	control := false
	if owner && len(m.Segments) == 1 && m.Segments[0].Type == "text" {
		text := strings.TrimSpace(m.Segments[0].Data.Text)
		control = text == "/back" || text == "/model" || m.Group == 0 && grantCommand(commandFields(text))
	}
	in.Push(message{Message: m, owner: m.Group != 0 && owner, control: control})
}

type exchange struct {
	at      time.Time
	count   int
	counted bool
}

type Inbox struct {
	Extra    *Inbox
	Handling map[int64]bool // 仅分流记录已出队、尚未答完的群友
	talking  int64
	peers    map[int64]exchange
	muted    time.Time
	stop     context.CancelFunc
	room     *memory.Room
	revoke   func(int64, bool)
	Ready    chan struct{}
	control  chan struct{}
	mu       sync.Mutex
	queue    []message
	closed   bool
	aborted  bool
}

// 主会话正在回答时，另外一个人的明确 @ 可以走第二路。
func (in *Inbox) Talking(user int64) {
	in.mu.Lock()
	defer in.mu.Unlock()
	in.talking = user
}

func (in *Inbox) Answered(user int64) {
	in.mu.Lock()
	defer in.mu.Unlock()
	if in.peers == nil {
		in.peers = map[int64]exchange{}
	}
	peer := in.peers[user]
	if !peer.counted || peer.count >= 3 || time.Since(peer.at) >= time.Minute {
		peer.count = 0
	}
	peer.at, peer.counted = time.Now(), false
	in.peers[user] = peer
}

// 对方发一串话只算一次。仅在她已经回复过、对方又快速接话时累计。
func (in *Inbox) Repeating(user int64) bool {
	in.mu.Lock()
	defer in.mu.Unlock()
	p, ok := in.peers[user]
	if !ok {
		return false
	}
	if p.count >= 3 {
		return time.Since(p.at) < time.Minute
	}
	if p.counted || time.Since(p.at) >= 12*time.Second {
		return false
	}
	p.count++
	p.counted = true
	in.peers[user] = p
	return p.count >= 3
}

func (in *Inbox) Close(disconnected bool) {
	in.mu.Lock()
	in.closed, in.aborted = true, disconnected
	stop := in.stop
	if disconnected {
		in.queue = nil
		select {
		case <-in.Ready:
		default:
		}
	}
	close(in.Ready)
	in.mu.Unlock()
	// 断桥时中断正在处理的回合，终端 EOF 仍让她说完。
	if disconnected && stop != nil {
		stop()
	}
}

func (in *Inbox) Text(user int64, name, text string) {
	m := message{Message: infra.Message{User: user, Segments: []infra.Segment{{Type: "text"}}}}
	m.Sender.Nickname = name
	m.Segments[0].Data.Text = text
	in.Push(m)
}

func (in *Inbox) Push(m message) bool {
	in.mu.Lock()
	defer in.mu.Unlock()
	if in.closed || m.Notice == "" && time.Now().Before(in.muted) {
		return false
	}
	if m.Notice == "" && in.Extra != nil && !m.owner && in.talking != 0 && in.talking != m.User && m.MentionsSelf() {
		return in.Extra.Push(m)
	}
	in.queue = append(in.queue, m)
	if m.control {
		select {
		case in.control <- struct{}{}:
		default:
		}
	}
	if len(in.queue) == 1 {
		in.Ready <- struct{}{}
	}
	return true
}

// 读桥时就叫停正忙的那一轮，不能等模型或工具回来才处理禁言。
func (in *Inbox) mute(d time.Duration) {
	in.mu.Lock()
	in.muted = time.Now().Add(d)
	stop := in.stop
	in.mu.Unlock()
	if d > 0 && stop != nil {
		stop()
	}
}

func (in *Inbox) Start(stop context.CancelFunc) bool {
	in.mu.Lock()
	defer in.mu.Unlock()
	in.stop = stop
	return !in.aborted && time.Now().After(in.muted)
}

func (in *Inbox) Finished() {
	in.mu.Lock()
	clear(in.Handling)
	in.mu.Unlock()
}

func (in *Inbox) Has(user int64) bool {
	in.mu.Lock()
	defer in.mu.Unlock()
	return in.Handling[user] || slices.ContainsFunc(in.queue, func(m message) bool { return m.User == user }) || in.Extra != nil && in.Extra.Has(user)
}

// 群里本人和其他人分轮处理。私聊回报单独送，不能插到本人补话后面。
func (in *Inbox) Take(prev []message) (batch []message) {
	in.mu.Lock()
	defer in.mu.Unlock()
	if in.aborted {
		return nil
	}
	first := in.queue[0]
	if len(prev) != 0 {
		first = prev[0]
	}
	n := 0
	for _, m := range in.queue {
		if m.owner != first.owner || (m.Report != nil) != (first.Report != nil) || m.receipt != first.receipt {
			break
		}
		if n+len(prev) > 0 && (m.Notice != "" || first.Notice != "" || m.News != "" || first.News != "" || m.Outgoing != "" || first.Outgoing != "") {
			break
		}
		if in.Handling != nil {
			in.Handling[m.User] = true
		}
		n++
	}
	batch = in.queue[:n:n]
	in.queue = in.queue[n:]
	if len(in.queue) > 0 && !in.closed {
		in.Ready <- struct{}{}
	}
	return batch
}

func (in *Inbox) interrupt(id int64, shared bool) {
	in.mu.Lock()
	defer in.mu.Unlock()
	if in.revoke != nil {
		in.revoke(id, shared)
	}
}

// 由读桥侧立即打断相关调用，历史和会话仍只在各自 Chat 循环里修改。
func (c *Chat) watch(parent context.Context, all bool) (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(parent)
	seen := slices.Concat(c.state.Prior, c.state.Batch)
	for _, m := range c.calls {
		seen = append(seen, m.ID, m.QuotedID)
	}
	for _, card := range c.Room.View().Cards {
		seen = append(seen, card.Sources...)
	}
	for _, l := range c.history.Lines {
		seen = append(seen, l.ID, l.Reply)
		seen = append(seen, l.Sources...)
	}
	for _, l := range c.history.Older {
		seen = append(seen, l.ID)
	}
	in := c.in
	in.mu.Lock()
	in.revoke = func(id int64, shared bool) {
		if shared || all || slices.Contains(seen, id) {
			cancel(errWithdrawn)
		}
	}
	in.mu.Unlock()
	return ctx, func() {
		in.mu.Lock()
		in.revoke = nil
		in.mu.Unlock()
		cancel(nil)
	}
}

// 命令仍由本聊天串行处理。模型未收尾时，直接查询和紧急退版可以先应答。
func (in *Inbox) takeControl(ctx context.Context) (message, bool) {
	in.mu.Lock()
	defer in.mu.Unlock()
	// 撤回已取消本轮时，留给下一轮用有效的上下文答复。
	if ctx.Err() != nil {
		return message{}, false
	}
	for i, m := range in.queue {
		if m.control {
			in.queue = slices.Delete(in.queue, i, i+1)
			if len(in.queue) == 0 {
				<-in.Ready
			}
			return m, true
		}
	}
	return message{}, false
}
