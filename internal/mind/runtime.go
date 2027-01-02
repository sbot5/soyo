package mind

import (
	"context"
	"log"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sbot5/soyo/internal/capabilities"
	"github.com/sbot5/soyo/internal/infra"
	"github.com/sbot5/soyo/internal/memory"
)

type Runtime struct {
	agents   *infra.Agents
	home     string
	talk     bool
	rooms    map[int64]*Inbox
	jobs     *capabilities.Jobs
	server   *capabilities.Server
	wg       sync.WaitGroup
	stopLife context.CancelFunc

	mu          sync.Mutex // 串行化配置文件的修改与重读
	current     atomic.Pointer[Config]
	toolIssue   atomic.Pointer[string]
	publicLife  atomic.Pointer[string] // 只有生活会话能改经历。写入时刷新，聊天不逐条翻旧笔记。
	askedRepair sync.Map               // 每个已复现的故障只询问一次，复验通过或安装后清除。
}

func inbox() *Inbox { return &Inbox{Ready: make(chan struct{}, 1), control: make(chan struct{}, 1)} }

func (r *Runtime) privateInbox() *Inbox { return r.rooms[0] }
func (r *Runtime) Talk(text string)     { r.privateInbox().Text(r.current.Load().Owner, "主人", text) }

func Start(home string, cfg *Config, qq *infra.QQ, server *capabilities.Server, sessions *Sessions) (*Runtime, error) {
	history, err := memory.Recent(filepath.Join(home, "journal"), 30, time.Time{})
	if err != nil {
		return nil, err
	}
	r := &Runtime{home: home, talk: qq == nil, server: server, rooms: map[int64]*Inbox{0: inbox()}}
	if cfg.Life != "" {
		if err := r.refreshLife(); err != nil {
			return nil, err
		}
	}
	ownerRoom, err := memory.OpenRoom(home, 0)
	if err != nil {
		return nil, err
	}
	cfg.changed = make(chan struct{})
	r.current.Store(cfg)
	agents := &infra.Agents{Home: home}
	r.agents = agents
	r.jobs = capabilities.NewJobs(agents, cfg.Worker, func(group int64) capabilities.ToolSettings {
		cfg := r.refresh()
		return capabilities.ToolSettings{Policy: cfg.Policy, Timeout: cfg.pace(group).toolTimeout(), Fault: cfg.fault}
	}, r.report)
	base := Chat{bot: r, startup: cfg.startup, role: ownerProfile, Notes: memory.Notes{Home: home, Room: ownerRoom}, QQ: qq, Agents: agents, Sessions: sessions}
	base.Dir = filepath.Join(home, "work")
	chats := []Chat{base}
	if qq != nil {
		for _, id := range cfg.Groups {
			room, err := memory.OpenRoom(home, id)
			if err != nil {
				return nil, err
			}
			c := base
			c.Group, c.Room, c.role, c.Dir = id, room, guestProfile, filepath.Join(home, "guest")
			in := inbox()
			in.Extra = inbox()
			in.Extra.Handling = map[int64]bool{}
			r.rooms[id] = in
			chats = append(chats, c)
		}
	}
	if err := r.jobs.Restore(cfg.Groups, r.talk); err != nil {
		return nil, err
	}
	for _, c := range chats {
		in := r.rooms[c.Group]
		in.room = c.Room
		r.chat(c, in, history[c.Group])
		if in.Extra != nil {
			c.Primary = in
			r.chat(c, in.Extra, memory.History{})
		}
	}
	if qq != nil && cfg.Life != "" {
		ctx, cancel := context.WithCancel(context.Background())
		r.stopLife = cancel
		r.wg.Go(func() {
			m, closeEndpoint := server.Open()
			defer closeEndpoint()
			l := life{Runtime: r, mcp: m, qq: qq, groups: cfg.Groups, model: cfg.Life}
			if err := l.live(ctx); err != nil {
				log.Printf("自主生活已停止：%v", err)
			}
		})
	}
	return r, nil
}

func (r *Runtime) chat(c Chat, in *Inbox, h memory.History) {
	r.wg.Go(func() {
		m, closeEndpoint := r.server.Open()
		defer closeEndpoint()
		c.MCP = m
		c.Run(in, h)
	})
}

func (r *Runtime) Close(disconnected bool) {
	if r.stopLife != nil {
		r.stopLife()
	}
	for _, in := range r.rooms {
		in.Close(disconnected)
		if in.Extra != nil {
			in.Extra.Close(disconnected)
		}
	}
	r.wg.Wait()
}
