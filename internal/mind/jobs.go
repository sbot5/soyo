package mind

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/sbot5/soyo/internal/infra"
)

// 每单独立存档。开发中只由执行者写，补话、停止和回报等这一趟结束再接手。
type ticket struct {
	ID                          int
	Group, Self                 int64
	First, Task, Status, Result string
	Core, Hold, Chat            bool
	Plan, Session               string
	Dev                         *development
	Started                     time.Time
}

func (j *job) save() error {
	data, err := json.Marshal(j.ticket)
	if err != nil {
		return err
	}
	path := filepath.Join(j.from.Home, "jobs", fmt.Sprint(j.ID)+".json")
	if err = os.WriteFile(path+".tmp", data, 0600); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}

func (c *Chat) register(j *job) error {
	s := c.Sessions
	s.mu.Lock()
	defer s.mu.Unlock()
	fresh := j.ID == 0
	if fresh {
		s.nextID++
		j.ID, j.from, j.Self = s.nextID, c, c.self
		j.Group = c.Group
	}
	j.Started, j.Status, j.Result = time.Now(), "进行中", ""
	if err := j.save(); err != nil {
		return err
	}
	if fresh {
		s.jobs = append(s.jobs, j)
	}
	return nil
}

func (c *Chat) Restore(in map[int64]*infra.Inbox) error {
	dir := filepath.Join(c.Home, "jobs")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	files, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil {
		return err
	}
	s := c.Sessions
	var resume []*job
	for _, path := range files {
		id, err := strconv.Atoi(strings.TrimSuffix(filepath.Base(path), ".json"))
		if err != nil || id <= 0 {
			log.Printf("忽略无效任务档名 %s", filepath.Base(path))
			continue
		}
		s.nextID = max(s.nextID, id)
		var t ticket
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if err = json.Unmarshal(data, &t); err != nil || t.ID != id {
			log.Printf("%d 号任务存档损坏，保留原件，停止此单：%v", id, err)
			continue
		}
		if c.QQ == nil && t.Status == "进行中" { // talk 不能接管或中断在线任务
			continue
		}
		if t.Chat {
			t.Session = ""
		}
		from := *c
		from.Group, from.in = t.Group, in[t.Group]
		j := &job{ticket: t, from: &from}
		s.jobs = append(s.jobs, j)
		if j.Dev != nil {
			j.do = from.editTool(j)
		} else if j.Core && j.Plan != "" {
			j.do = from.plan(j, order{})
		}
		if j.Status == "进行中" {
			if j.Dev != nil && from.in != nil && s.claim(j.Dev.Tool) == nil {
				resume = append(resume, j)
				continue
			}
			j.Status = "已中断"
			if err = j.save(); err != nil {
				return err
			}
		}
		j.run = &run{since: j.Started, done: make(chan struct{})}
		j.step.Store(j.Status)
		close(j.done)
	}
	slices.SortFunc(s.jobs, func(a, b *job) int { return a.ID - b.ID })
	for _, j := range resume {
		j.from.begin(j, time.Hour, nil)
		go j.from.report(j, j.run)
	}
	return nil
}

// 本人随时开工。自主任务到下一步时等插单完成。
func (s *Sessions) owner(delta int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.owners += delta
	if s.owners == 0 {
		close(s.free)
		s.free = nil
	} else if s.free == nil {
		s.free = make(chan struct{})
	}
}

func (j *job) halt() error {
	if !j.over() {
		j.cancel()
		<-j.done
	}
	if errors.Is(j.err, context.Canceled) {
		j.Status = "已停"
		return j.save()
	}
	return nil
}
