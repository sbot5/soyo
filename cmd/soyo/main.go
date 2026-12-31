package main

import (
	"bufio"
	"cmp"
	"encoding/json"
	"errors"
	"log"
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
	for _, d := range []string{journal, work, guests, filepath.Join(home, "stickers")} {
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
	owner, err := start(home, true)
	if err != nil {
		return err
	}
	var guest *infra.ACP
	if len(cfg.Groups) > 0 {
		if guest, err = start(home, false); err != nil {
			return err
		}
	}
	back := owner
	if strings.HasPrefix(cfg.Worker, "gpt-") {
		if back, err = infra.Codex(filepath.Join(home, "acp/node_modules/.bin/codex-acp")); err != nil {
			return err
		}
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
	mcp, err := capabilities.Listen(ids)
	if err != nil {
		return err
	}
	for _, id := range ids {
		ch := &infra.Inbox{Ready: make(chan struct{}, 1)}
		in[id] = ch
		c := mind.Chat{Config: cfg, Notes: memory.Notes{Home: home, Group: id}, MCP: mcp[id], QQ: qq, ACP: guest, Dir: guests, Sessions: sessions}
		if id == 0 {
			c.ACP, c.Back, c.Dir = owner, back, work
		}
		wg.Go(func() { c.Run(ch, history[id]) })
	}
	if talk {
		err = terminal(cfg.Owner, in[0])
	} else {
		err = qq.Listen(cfg.Owner, in)
	}
	for _, ch := range in {
		ch.Close()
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
	cfg.Heavy = cmp.Or(cfg.Heavy, cfg.Model)
	cfg.Worker = cmp.Or(cfg.Worker, cfg.Heavy)
	if cfg.Owner <= 0 || cfg.Model == "" || len(cfg.Names) == 0 || slices.Contains(cfg.Names, "") || slices.Contains(cfg.Groups, 0) {
		return cfg, errors.New("config.json 里的 owner、model、names 或 groups 不对")
	}
	for _, dir := range cfg.Tools {
		if _, err := os.Stat(dir); err != nil {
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

func start(home string, owner bool) (*infra.ACP, error) {
	persona, err := mind.Persona(home, owner)
	if err != nil {
		return nil, err
	}
	return infra.Start(owner, persona)
}

// 在终端里以主人身份跟她私聊，不经过 QQ。
func terminal(owner int64, in *infra.Inbox) error {
	s := bufio.NewScanner(os.Stdin)
	for s.Scan() {
		in.Text(owner, "主人", s.Text())
	}
	return s.Err()
}
