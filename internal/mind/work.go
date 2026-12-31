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

// 她派活、查活、存表情时填的参数。
type order struct {
	Name, Task string
	ID, Stop   int
}

// hands 是替本人干活的工具，私聊和群里都有，只在他开口的那一轮能用。
func (c *Chat) hands() []capabilities.Tool {
	tool := func(name, about, props string, do func(order) (string, error)) capabilities.Tool {
		return capabilities.Tool{Name: name, Description: about, Audience: "owner", Input: json.RawMessage(`{"type":"object","properties":{` + props + `}}`),
			Do: func(data json.RawMessage) (string, error) {
				var o order
				if err := json.Unmarshal(data, &o); err != nil {
					return "", err
				}
				return do(o)
			}}
	}
	return []capabilities.Tool{
		tool("keep", "把最近那张图存成你的表情，name 是表情名，同名的会换掉。", `"name":{"type":"string"}`, c.keep),
		tool("work", "花一分钟以上的活交给后台，要求写在 task 里。那边看不见聊天，要求、背景、路径都要写全。传 id 给已有的活补要求或追问。", `"task":{"type":"string"},"id":{"type":"integer"}`, c.hire),
		tool("jobs", "查看后台进度，传 stop 编号叫停那个活。", `"stop":{"type":"integer"}`, c.progress),
	}
}

func (c *Chat) keep(o order) (string, error) {
	if !memory.ValidName(o.Name) {
		return "", fmt.Errorf("表情名不能空着，也不能带路径")
	}
	if c.image.Data == nil {
		return "", fmt.Errorf("还没收到图")
	}
	if old, ok := c.stickers[o.Name]; ok {
		if err := os.Remove(old); err != nil {
			return "", err
		}
	}
	path := filepath.Join(c.Home, "stickers", o.Name+"."+strings.TrimPrefix(c.image.MIME, "image/"))
	return "存好了", os.WriteFile(path, c.image.Data, 0600)
}

func (c *Chat) progress(o order) (string, error) {
	if o.Stop != 0 {
		if _, err := c.halt(o.Stop); err != nil {
			return "", err
		}
		return "停了", nil
	}
	if len(c.jobs) == 0 {
		return "还没有活", nil
	}
	var b strings.Builder
	for i, j := range c.jobs {
		elapsed := time.Since(j.since)
		if j.over() {
			elapsed = j.took
		}
		fmt.Fprintf(&b, "%d. %s（%s）%s\n", i+1, j.first, elapsed.Round(time.Second), j.step.Load())
	}
	return b.String(), nil
}

// halt 停下 id 号活，等它真的停住。
func (c *Chat) halt(id int) (*job, error) {
	if id < 1 || id > len(c.jobs) {
		return nil, fmt.Errorf("没有 %d 号活", id)
	}
	j := c.jobs[id-1]
	j.cancel()
	<-j.done
	return j, nil
}

func (c *Chat) hire(o order) (string, error) {
	if strings.TrimSpace(o.Task) == "" {
		return "", fmt.Errorf("没说要做什么")
	}
	first, _, _ := strings.Cut(o.Task, "\n")
	j := &job{first: first}
	if o.ID != 0 {
		var err error
		if j, err = c.halt(o.ID); err != nil {
			return "", err
		}
	} else {
		c.jobs = append(c.jobs, j)
		o.ID = len(c.jobs)
	}
	j.todo += o.Task + "\n"
	c.begin(j, time.Hour, []infra.Block{{Type: "text", Text: j.todo}})
	go c.report(o.ID, j.run)
	return fmt.Sprintf("%d 号活", o.ID), nil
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
