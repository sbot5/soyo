package mind

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"
)

type Session struct {
	ID, Hash string
	Read     time.Time // 这之前的原文她都看过
	Input    int       // 上一轮喂进去多少 token
}

type Sessions struct {
	mu    sync.Mutex
	file  string
	saved map[int64]Session
}

func Load(home string) (*Sessions, error) {
	s := &Sessions{file: filepath.Join(home, "sessions.json"), saved: map[int64]Session{}}
	data, err := os.ReadFile(s.file)
	if os.IsNotExist(err) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	return s, json.Unmarshal(data, &s.saved)
}

func (s *Sessions) Save(group int64, state Session) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.saved[group] = state
	data, err := json.Marshal(s.saved)
	if err != nil {
		return err
	}
	if err = os.WriteFile(s.file+".tmp", data, 0600); err != nil {
		return err
	}
	return os.Rename(s.file+".tmp", s.file)
}

// Persona 是人格加上她在私聊还是在群里。
func Persona(home string, owner bool) ([]byte, error) {
	place := "group.md"
	if owner {
		place = "owner.md"
	}
	var all []byte
	for _, name := range []string{"soul.md", place} {
		part, err := os.ReadFile(filepath.Join(home, "mind", name))
		if err != nil {
			return nil, err
		}
		all = append(append(all, part...), '\n')
	}
	return all, nil
}

// 程序一启动就把会话接好，第一句话不用等。
func (c *Chat) warm() error {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	c.Sessions.mu.Lock()
	c.state = c.Sessions.saved[c.Group]
	c.Sessions.mu.Unlock()
	if c.idle() {
		c.state = Session{}
	}
	if c.state.ID != "" {
		if err := c.ACP.Resume(ctx, c.state.ID, c.Dir, c.Model); err != nil {
			log.Printf("聊天 %d 接不上原来的会话: %v", c.Group, err)
			c.state = Session{}
		}
	}
	return c.prepare(ctx)
}

// 平时一直续同一个会话。没有会话、人格改了、或者聊得太长，就新开一个，带上最近的原文。
func (c *Chat) prepare(ctx context.Context) error {
	persona, err := Persona(c.Home, c.Group == 0)
	if err != nil {
		return err
	}
	hash := fmt.Sprintf("%x", sha256.Sum256(persona))
	if c.state.ID != "" && c.state.Hash == hash && c.state.Input <= 60000 {
		return nil
	}
	id, err := c.ACP.New(ctx, c.Dir, c.Model, persona)
	if err != nil {
		return err
	}
	c.state = Session{ID: id, Hash: hash}
	return c.Sessions.Save(c.Group, c.state)
}

// 聊过之后三小时没人说话。刚建好还没用过的会话不算。
func (c *Chat) idle() bool {
	n := len(c.history)
	return n > 0 && !c.state.Read.IsZero() && time.Since(c.history[n-1].Time) > 3*time.Hour
}
