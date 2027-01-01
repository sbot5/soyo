package main

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"log"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/sbot5/soyo/internal/capabilities"
	"github.com/sbot5/soyo/internal/infra"
	"github.com/sbot5/soyo/internal/memory"
	"github.com/sbot5/soyo/internal/mind"
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	home := os.Getenv("SOYO_HOME")
	if home == "" {
		user, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		home = filepath.Join(user, "soyo")
	}
	talk := len(os.Args) == 2 && os.Args[1] == "talk"
	cfg, err := config(home, talk)
	if err != nil {
		return err
	}
	journal, work, guests := filepath.Join(home, "journal"), filepath.Join(home, "work"), filepath.Join(home, "guest")
	for _, d := range []string{journal, work, guests, filepath.Join(home, "stickers"), filepath.Join(home, "bin")} {
		if err = os.MkdirAll(d, 0700); err != nil {
			return err
		}
	}
	history, err := memory.Recent(journal, 30, time.Time{})
	if err != nil {
		return err
	}
	sessions, err := mind.Load(home)
	if err != nil {
		return err
	}
	var qq *infra.QQ
	if !talk {
		if qq, err = infra.Connect(cfg.URL, cfg.Token); err != nil {
			return err
		}
	}
	in := map[int64]*infra.Inbox{}
	var wg sync.WaitGroup
	ids := append([]int64{0}, cfg.Groups...)
	agents := &infra.Agents{Home: home}
	// 第二路只多一个独立的 MCP 地址，不增加 QQ 群或赋予私聊权限。
	endpoints := slices.Clone(ids)
	for _, id := range cfg.Groups {
		endpoints = append(endpoints, -id)
	}
	const life = math.MinInt64 // 0 是私聊，正数是群，负群号是分流会话
	if cfg.Life != "" && !talk {
		endpoints = append(endpoints, life)
	}
	mcp, err := capabilities.Listen(endpoints)
	if err != nil {
		return err
	}
	for _, id := range ids {
		in[id] = &infra.Inbox{Ready: make(chan struct{}, 1)}
	}
	base := mind.Chat{Rooms: in, Config: cfg, Private: in[0], Notes: memory.Notes{Home: home}, QQ: qq, Agents: agents, Sessions: sessions}
	if err := base.Restore(in); err != nil {
		return err
	}
	for _, id := range ids {
		ch := in[id]
		c := base
		c.Group, c.MCP, c.Dir = id, mcp[id], guests
		if id == 0 {
			c.Dir = work
		} else {
			c.Room, err = memory.OpenRoom(home, id)
			if err != nil {
				return err
			}
			ch.Extra = &infra.Inbox{Ready: make(chan struct{}, 1), Handling: map[int64]bool{}}
			extra := c
			extra.Primary, extra.MCP = ch, mcp[-id]
			wg.Go(func() { extra.Run(ch.Extra, memory.History{}) })
		}
		wg.Go(func() { c.Run(ch, history[id]) })
	}
	if talk {
		err = terminal(cfg.Owner, in[0])
	} else {
		ctx, cancel := context.WithCancel(context.Background())
		if mcp[life] != nil {
			c := base
			c.MCP = mcp[life]
			wg.Go(func() {
				if e := c.Live(ctx, in); e != nil {
					log.Printf("自主生活已停止：%v", e)
				}
			})
		}
		err = qq.Listen(cfg.Owner, cfg.Bots, in)
		cancel()
	}
	for _, ch := range in {
		ch.Close(err != nil)
		if ch.Extra != nil {
			ch.Extra.Close(err != nil)
		}
	}
	wg.Wait()
	return err
}

func config(home string, talk bool) (cfg mind.Config, err error) {
	data, err := os.ReadFile(filepath.Join(home, "config.json"))
	if err != nil {
		return cfg, err
	}
	if err = json.Unmarshal(data, &cfg); err != nil {
		return cfg, err
	}
	if cfg.Life != "" && (!strings.HasPrefix(cfg.Life, "gpt-") || !strings.HasSuffix(cfg.Life, "[max]")) {
		return cfg, errors.New("自主生活需要 Codex Max，检查配置里的 life")
	}
	if err = cfg.InitReplies(data); err != nil {
		return cfg, err
	}
	cfg.Heavy = cmp.Or(cfg.Heavy, cfg.Models[cfg.Model])
	cfg.Worker = cmp.Or(cfg.Worker, cfg.Heavy)
	cfg.Planner = cmp.Or(cfg.Planner, "gemini-4-neon-xhigh")
	if cfg.Owner <= 0 || cfg.Models[cfg.Model] == "" || len(cfg.Names) == 0 || slices.Contains(cfg.Names, "") || slices.Contains(cfg.Groups, 0) {
		return cfg, errors.New("config.json 里的 owner、models、model、names 或 groups 不对")
	}
	for i, dir := range cfg.Tools {
		cfg.Tools[i], err = filepath.EvalSymlinks(dir)
		if err != nil {
			return cfg, err
		}
	}
	if talk {
		cfg.Groups = nil
	} else if cfg.URL == "" || cfg.Token == "" {
		return cfg, errors.New("config.json 缺 url 或 token")
	}
	return cfg, nil
}

// 在终端里以主人身份跟她私聊，不经过 QQ。
func terminal(owner int64, in *infra.Inbox) error {
	s := bufio.NewScanner(os.Stdin)
	for s.Scan() {
		in.Text(owner, "主人", s.Text())
	}
	return s.Err()
}
