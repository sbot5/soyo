package mind

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/sbot5/soyo/internal/capabilities"
	"github.com/sbot5/soyo/internal/infra"
	"github.com/sbot5/soyo/internal/memory"
)

// 一次 prompt。聊天的一轮和后台的活都是它。
type run struct {
	since  time.Time
	cancel context.CancelFunc
	step   atomic.Value  // 在做什么
	said   chan string   // 每想完一步说的话
	done   chan struct{} // 关上以后，下面三个才能读
	took   time.Duration
	tokens int
	err    error
}

func (r *run) over() bool {
	select {
	case <-r.done:
		return true
	default:
		return false
	}
}

type job struct {
	acp            *infra.ACP // 会话开在哪家
	session, first string
	todo           string // 还没交给模型的要求
	*run
}

func (c *Chat) private(call capabilities.Call) (string, error) {
	var a struct {
		Name, Task string
		ID, Stop   int
	}
	if err := json.Unmarshal(call.Arguments, &a); err != nil {
		return "", err
	}
	if call.Name == "keep" {
		if !memory.ValidName(a.Name) {
			return "", fmt.Errorf("表情名不能带路径")
		}
		if c.image.Data == nil {
			return "", fmt.Errorf("还没收到图")
		}
		if old, ok := c.stickers[a.Name]; ok {
			if err := os.Remove(old); err != nil {
				return "", err
			}
		}
		path := filepath.Join(c.Home, "stickers", a.Name+"."+strings.TrimPrefix(c.image.MIME, "image/"))
		return "存好了", os.WriteFile(path, c.image.Data, 0600)
	}
	if call.Name == "jobs" {
		a.ID = a.Stop
		if a.ID == 0 {
			var b strings.Builder
			for i, j := range c.jobs {
				elapsed := time.Since(j.since)
				if j.over() {
					elapsed = j.took
				}
				fmt.Fprintf(&b, "%d. %s（%s）%s\n", i+1, j.first, elapsed.Round(time.Second), j.step.Load())
			}
			if b.Len() == 0 {
				return "还没有活", nil
			}
			return b.String(), nil
		}
	}
	if call.Name == "work" && strings.TrimSpace(a.Task) == "" {
		return "", fmt.Errorf("没说要做什么")
	}
	if a.ID < 0 || a.ID > len(c.jobs) {
		return "", fmt.Errorf("没有 %d 号活", a.ID)
	}
	if a.ID == 0 {
		first, _, _ := strings.Cut(a.Task, "\n")
		c.jobs = append(c.jobs, &job{first: first})
		a.ID = len(c.jobs)
	}
	j := c.jobs[a.ID-1]
	if j.run != nil {
		j.cancel()
		<-j.done
	}
	if a.Stop != 0 {
		return "停了", nil
	}
	j.todo += a.Task + "\n"
	c.begin(j, time.Hour, []infra.Block{{Type: "text", Text: j.todo}})
	go c.report(a.ID, j.run)
	return fmt.Sprintf("%d 号活", a.ID), nil
}

// begin 让模型在 j 的会话里开工，不等它做完。
func (c *Chat) begin(j *job, limit time.Duration, blocks []infra.Block) {
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	r := &run{since: time.Now(), cancel: cancel, said: make(chan string, 100), done: make(chan struct{})}
	r.step.Store("开始")
	j.run = r
	go func() {
		defer close(r.done)
		defer cancel()
		r.err = c.work(ctx, j, blocks)
		r.took = time.Since(r.since)
		switch {
		case r.err == nil:
			r.step.Store("完成")
		case errors.Is(r.err, context.Canceled):
			r.step.Store("已停")
		default:
			r.step.Store("失败")
		}
	}()
}

func (c *Chat) work(ctx context.Context, j *job, blocks []infra.Block) (err error) {
	if j.session == "" {
		persona, err := os.ReadFile(filepath.Join(c.Home, "mind/work.md"))
		if err != nil {
			return err
		}
		if j.acp, err = c.Agents.Get(c.Worker, infra.Owner); err != nil {
			return err
		}
		if j.session, err = j.acp.Open(ctx, "", filepath.Join(c.Home, "work"), c.Worker, "", persona); err != nil {
			return err
		}
	}
	j.todo = ""
	j.tokens, err = j.acp.Prompt(ctx, j.session, blocks, func(title string) {
		title, _, _ = strings.Cut(title, "\n")
		log.Printf("聊天 %d 在做：%s", c.Group, title)
		j.step.Store(title)
	}, func(text string) { j.said <- text })
	return err
}

// report 等后台的活做完，把最后那句话交给她，由她转告。
func (c *Chat) report(id int, r *run) {
	answer := "做完了"
	for done := false; !done; {
		select {
		case answer = <-r.said:
		case <-r.done:
			done = len(r.said) == 0
		}
	}
	if errors.Is(r.err, context.Canceled) {
		return
	}
	if r.err != nil {
		answer = "失败：" + r.err.Error()
	}
	c.in.Text(-1, "后台", capabilities.Clip(fmt.Sprintf("%d 号活：%s", id, strings.ReplaceAll(answer, "[[split]]", "\n"))))
}
