package mind

import (
	"context"
	"encoding/json"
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

type job struct {
	session, first string
	todo           string // 还没交给模型的要求
	since          time.Time
	elapsed        time.Duration
	step           atomic.Value
	cancel         context.CancelFunc
	done           chan struct{}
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
				select {
				case <-j.done:
					elapsed = j.elapsed
				default:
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
	if j.cancel != nil {
		j.cancel()
		<-j.done
	}
	if a.Stop != 0 {
		return "停了", nil
	}
	j.todo += a.Task + "\n"
	ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
	j.cancel, j.done, j.since = cancel, make(chan struct{}), time.Now()
	j.step.Store("开始")
	go func() {
		defer close(j.done)
		defer cancel()
		answer, err := c.work(ctx, j)
		j.elapsed = time.Since(j.since)
		if ctx.Err() == context.Canceled {
			j.step.Store("已停")
			return
		}
		if err != nil {
			j.step.Store("失败")
			answer = "失败：" + err.Error()
		} else {
			j.step.Store("完成")
		}
		c.in.Text(-1, "后台", capabilities.Clip(fmt.Sprintf("%d 号活：%s", a.ID, answer)))
	}()
	return fmt.Sprintf("%d 号活", a.ID), nil
}

func (c *Chat) work(ctx context.Context, j *job) (string, error) {
	if j.session == "" {
		persona, err := os.ReadFile(filepath.Join(c.Home, "mind/work.md"))
		if err != nil {
			return "", err
		}
		j.session, err = c.ACP.New(ctx, c.Dir, c.Heavy, "", persona)
		if err != nil {
			return "", err
		}
	}
	task := j.todo
	j.todo = ""
	reply, _, err := c.ACP.Prompt(ctx, j.session, []infra.Block{{Type: "text", Text: task}}, func(s string) {
		s, _, _ = strings.Cut(s, "\n")
		log.Printf("后台在做：%s", s)
		j.step.Store(s)
	})
	return reply, err
}
