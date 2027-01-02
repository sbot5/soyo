package main

import (
	"bufio"
	"log"
	"os"
	"path/filepath"

	"github.com/sbot5/soyo/internal/capabilities"
	"github.com/sbot5/soyo/internal/infra"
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
	home, err := filepath.Abs(home)
	if err != nil {
		return err
	}
	talk := len(os.Args) == 2 && os.Args[1] == "talk"
	cfg, err := mind.ReadConfig(home, talk)
	if err != nil {
		return err
	}
	for _, dir := range []string{"journal", "work", "guest", "stickers", "bin"} {
		if err = os.MkdirAll(filepath.Join(home, dir), 0700); err != nil {
			return err
		}
	}
	sessions, err := mind.Load(home, cfg.Owner)
	if err != nil {
		return err
	}
	server, err := capabilities.Listen()
	if err != nil {
		return err
	}
	defer server.Close()
	var qq *infra.QQ
	if !talk {
		if qq, err = infra.Connect(cfg.URL, cfg.Token); err != nil {
			return err
		}
	}
	bot, err := mind.Start(home, cfg, qq, server, sessions)
	if err != nil {
		return err
	}
	if talk {
		s := bufio.NewScanner(os.Stdin)
		for s.Scan() {
			bot.Talk(s.Text())
		}
		err = s.Err()
	} else {
		err = qq.Listen(bot.Route)
	}
	bot.Close(err != nil)
	return err
}
