package capabilities

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/sbot5/soyo/internal/infra"
)

var (
	workerProfile   = infra.Profile{Name: "work", Files: infra.FullAccess, Shell: true, Search: true}
	plannerProfile  = infra.Profile{Name: "plan", Files: infra.ReadOnly}
	coreProfile     = infra.Profile{Name: "core", Files: infra.WorkspaceWrite, Shell: true, CodexOnly: true}
	editorProfile   = infra.Profile{Name: "tool", Files: infra.WorkspaceWrite, CodexOnly: true}
	reviewerProfile = infra.Profile{Name: "review", Files: infra.ReadOnly, CodexOnly: true}
)

type Order struct {
	Task, Tool string
	ID         int
	Hold, Plan *bool
	Examples   []Example
}

const taskModel = "gpt-6.3-astra[max]"

// 工具和核心开发共用同一档 Codex。
func codingModel(worker string) string {
	model, _, _ := strings.Cut(worker, "[")
	if !strings.HasPrefix(model, "gpt-") {
		return ""
	}
	return model + "[high]"
}

func (s *Jobs) Work(ctx context.Context, group int64, o Order, pictures []infra.Block) (string, error) {
	if o.Tool != "" && o.ID == 0 {
		return s.Develop(ctx, group, o, ownerRequest)
	}
	o.Task = strings.TrimSpace(o.Task)
	if o.Task == "" && (o.ID == 0 || o.Hold == nil || *o.Hold) {
		return "", errors.New("没说要做什么")
	}
	if o.ID == 0 {
		first, _, _ := strings.Cut(o.Task, "\n")
		j := s.newJob(ticket{Group: group, First: first, Worker: taskModel})
		j.pictures = pictures
		return j.assign(o.Task)
	}
	j, err := s.job(group, o.ID)
	if err != nil {
		return "", err
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.Dev != nil {
		if err := j.reviseTool(o); err != nil {
			return "", err
		}
		return j.assign(o.Task)
	}
	if o.Tool != "" {
		return "", errors.New("工具名与原任务不符")
	}
	if o.Task == "" {
		return "", errors.New("没有可放行的工具任务")
	}
	if j.Action != "" {
		return "", errors.New("普通工具只执行一次，不能补话重跑")
	}
	if !j.Core && !j.run.Over() {
		add := addition{o.Task, pictures, make(chan error, 1)}
		select {
		case j.run.more <- add:
			if err := <-add.reply; err != nil {
				return "", err
			}
			return fmt.Sprintf("%d 号活收到补充了", j.ID), nil
		case <-j.run.done:
		case <-ctx.Done():
			return "", ctx.Err()
		default:
			// 准备会话或等上条插入回包时，不能拿着任务锁堵住查询和停止。
			return "", fmt.Errorf("%d 号活正在准备会话或投递上一条补充，本条未接收。仍可查询或停止", j.ID)
		}
	}
	if err = j.halt(); err != nil {
		return "", err
	}
	if j.Core {
		if j.core == nil {
			return "", errors.New("已中断的核心开发请重新发起")
		}
		if err = j.jobs.reserveCore(); err != nil {
			return "", err
		}
		j.core.fromLife = false
		if o.Hold != nil {
			j.Hold = *o.Hold
		}
	} else {
		// 旧聊天档案只供查阅，不能将历史委托当作新指令再次发送。
		if j.Chat || !strings.HasPrefix(j.Worker, "gpt-") {
			j.Session, j.acp = "", nil
		}
		j.Chat, j.Worker = false, taskModel
		j.pictures = pictures
	}
	return j.assign(o.Task)
}

func (j *job) execute(ctx context.Context) error {
	switch {
	case j.Dev != nil:
		return j.editTool(ctx)
	case j.Core:
		return j.changeCore(ctx, j.todo)
	}
	data, err := os.ReadFile(filepath.Join(j.jobs.home, "mind/work.md"))
	if err != nil {
		return err
	}
	return j.perform(ctx, workerProfile, "work", string(data), j.todo)
}

// 私聊可以续办群里的活，回报仍走原来的路线。
func (j *job) assign(task string) (string, error) {
	if j.ID == 0 {
		j.mu.Lock()
		defer j.mu.Unlock()
	}
	j.Task = strings.TrimSpace(j.Task + "\n" + task)
	if err := j.register(); err != nil {
		j.release()
		return "", err
	}
	if j.Dev == nil {
		j.todo += task + "\n"
	}
	j.launch()
	return fmt.Sprintf("%d 号活开工了，做完会来报，别守着等，也别去查", j.ID), nil
}

func (j *job) launch() {
	r := &Run{}
	j.run, j.candidate = r, nil
	limit := time.Hour
	if j.Dev != nil {
		limit = 0
		j.sealed.Store(j.Dev.Commit != "")
	}
	if j.Dev == nil && !j.Core {
		r.more = make(chan addition)
	}

	owner := j.byOwner()
	if owner {
		j.jobs.trackOwner(1)
	}
	j.jobs.agents.Busy.Add(1)
	j.run.finish = func() {
		defer j.jobs.agents.Busy.Add(-1)
		j.report()
		j.release()
		if owner {
			j.jobs.trackOwner(-1)
		}
	}
	j.run.start(limit, j.execute)
}

func (j *job) release() {
	if j.Dev != nil {
		j.jobs.active.Delete(j.Dev.Tool)
	}
	if j.Core {
		<-j.jobs.building
	}
}

// 模型换进程时，用任务自己的会话号恢复。核心编辑现场不跨重启。
func (j *job) perform(ctx context.Context, role infra.Profile, dir, persona, text string) error {
	model := j.Worker
	if j.Dev != nil || j.Core {
		model = codingModel(model)
	}
	acp, err := j.jobs.agents.Get(model, role)
	if err != nil {
		return err
	}
	if acp != j.acp || j.Session == "" || acp.NeedsResume(j.Session) {
		id, err := acp.Open(ctx, j.Session, filepath.Join(j.jobs.home, dir), model, "", []byte(persona))
		if err != nil {
			return err
		}
		j.acp, j.Session = acp, id
	}
	// 同一会话也会补话或返工，送入模型前保存本次任务状态。
	if !j.Core {
		if err := j.save(); err != nil {
			return err
		}
	}
	if j.run.more != nil {
		return j.task(ctx, text)
	}
	return j.speak(ctx, text)
}

func (j *job) speak(ctx context.Context, text string) error {
	j.todo = ""
	return j.run.speak(ctx, j.acp, j.Session, j.Group, []infra.Block{{Type: "text", Text: text}}, nil)
}

type addition struct {
	text     string
	pictures []infra.Block
	reply    chan error
}

// 只有执行者更改存档。新要求只送一次，插入结果不明时不再排队。
func (j *job) task(ctx context.Context, text string) error {
	input := append([]infra.Block{{Type: "text", Text: text}}, j.pictures...)
	j.todo, j.pictures = "", nil
	var refused error
	for len(input) > 0 {
		done := make(chan error, 1)
		go func(blocks []infra.Block) {
			done <- j.run.speak(ctx, j.acp, j.Session, j.Group, blocks, nil)
		}(input)
		input = nil
	wait:
		for {
			select {
			case err := <-done:
				if err != nil {
					return err
				}
				break wait
			case a := <-j.run.more:
				task := j.Task
				j.Task += "\n" + a.text
				if err := j.save(); err != nil {
					j.Task = task
					a.reply <- err
					continue
				}
				// 存档后立即交还聊天。适配器可推迟插入，期间整单仍能停止。
				a.reply <- nil
				blocks := append([]infra.Block{{Type: "text", Text: a.text}}, a.pictures...)
				inserted, err := j.acp.Append(ctx, j.Session, blocks)
				if err != nil {
					refused = fmt.Errorf("补话未确认：%w", err)
				} else if !inserted {
					input = append(input, blocks...)
				}
			}
		}
	}
	return refused
}

// 短调用直接交还模型。超过窗口才分配编号，移交的是同一次执行。
var toolWait = 2 * time.Second

type ToolResult struct {
	Result
	Question     string // 仅本轮解读工具结果，不写任务档案。
	Sources      []int64
	User, Target int64
	Reference    bool
}

func (s *Jobs) Invoke(ctx context.Context, call Call, tool Tool, in Invocation, dest ToolResult) (Result, error) {
	r := &Run{}
	j := s.newJob(ticket{Group: in.Chat.Group, Action: tool.Name, First: tool.Name, Task: tool.Name})
	j.run, j.tool = r, &dest
	j.sources = dest.Sources
	finished := make(chan struct{})
	background := make(chan bool, 1)
	r.finish = func() {
		close(finished)
		if <-background {
			defer s.agents.Busy.Add(-1)
			j.report()
		}
	}
	wait := toolWait
	if tool.IsLookup() {
		wait = 15 * time.Second
	}
	limit := tool.Limit(in.Timeout)
	if deadline, ok := ctx.Deadline(); ok && tool.IsLookup() && in.Chat.Group != 0 {
		limit = min(limit, time.Until(deadline))
		if limit <= 0 {
			return Result{}, context.DeadlineExceeded
		}
	}
	r.start(limit, func(ctx context.Context) error {
		var err error
		dest.Result, err = tool.Run(ctx, call.Arguments, in)
		return err
	})
	select {
	case <-finished:
		background <- false
		<-r.done
		return dest.Result, r.err
	case <-ctx.Done():
	case <-call.Context.Done():
	case <-time.After(wait):
		j.mu.Lock()
		defer j.mu.Unlock()
		if err := j.register(); err != nil {
			background <- false
			<-r.Cancel()
			return Result{}, err
		}
		if ctx.Err() != nil || call.Context.Err() != nil {
			r.Cancel()
		}
		s.agents.Busy.Add(1)
		background <- true
		return Result{Detached: true, Text: "本次请求已经接下，稍后会直接回复。停止查询和调用，只回 [[noreply]]。"}, nil
	}
	background <- false
	<-r.Cancel()
	return Result{}, context.Canceled
}
