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
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sbot5/soyo/internal/capabilities"
	"github.com/sbot5/soyo/internal/infra"
	"github.com/sbot5/soyo/internal/memory"
)

// 一次 prompt。聊天的一轮和后台的活都是它。
type run struct {
	since     time.Time
	cancel    context.CancelFunc
	sealed    atomic.Bool   // 补话和发布只有先到的一方可以继续
	step      atomic.Value  // 在做什么
	said      chan string   // 每想完一步说的话
	done      chan struct{} // 关上以后，下面三个才能读
	took      time.Duration
	tokens    int
	self      int64  // 派工时的机器人账号，私聊合并转发要用
	candidate string // 试跑通过，直接给本人看
	err       error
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
	mu sync.Mutex // 同一单的补话、停止和批准互斥
	ticket
	from        *Chat
	acp         *infra.ACP
	route       string        // 转到后台的私聊会话，补话还用原地址
	search      chan struct{} // 群里的模型自带搜索，不经过 MCP
	todo, words string
	do          func(context.Context, []infra.Block) error
	*run
}

// 她派活、查活、存表情时填的参数。
type order struct {
	Name, Task, Tool string
	ID, Stop         int
	Go               bool
	Hold, Plan       *bool
	Examples         []example
}

// hands 是替本人干活的工具，私聊和群里都有，只在他开口的那一轮能用。
func (c *Chat) hands() []capabilities.Tool {
	tool := func(name, about, props string, do func(order) (string, error)) capabilities.Tool {
		return capabilities.Tool{Name: name, Description: about, Audience: "owner", Input: json.RawMessage(`{"type":"object","properties":{` + props + `}}`),
			Do: func(ctx context.Context, data json.RawMessage) (string, error) {
				var o order
				if err := json.Unmarshal(data, &o); err != nil {
					return "", err
				}
				if name == "work" && o.Tool != "" && o.ID == 0 {
					return c.develop(ctx, o, "本人")
				}
				return do(o)
			}}
	}
	return []capabilities.Tool{
		tool("keep", "把最近那张图存成你的表情，name 是表情名，同名的会换掉。", `"name":{"type":"string"}`, c.keep),
		tool("work", "本人交办的长任务放后台。开发工具必填 tool 和用途 task，给原例和相邻用法 examples，每例含 input 和预期文字片段 want。只给不含私人信息的必要样例。独立验收和审查通过后自动发布，先别推填 hold，只看方案填 plan。补话传原 id，保留原先限制。本人明确放行已验版本或要求续接未完成的安装，只传 id 和 hold=false，不填 task。其他任务不填 tool。", developArgs+`,"id":{"type":"integer"},"hold":{"type":"boolean"},"plan":{"type":"boolean"}`, c.hire),
		tool("jobs", "查看后台进度。私聊能查全部，群里只查本群。传 id 查一单的结果和未完成项，传 stop 编号叫停。", `"id":{"type":"integer"},"stop":{"type":"integer"}`, c.progress),
		tool("upgrade", "改你自己的核心程序，试跑通过后给本人私聊发候选版，只有本人确认才上线。工具能解决就用 work 并填 tool。先传 task 写清想改成什么样，Neon 去读代码出方案；方案回来你用大白话讲给对方听，他点头了再传方案的 id，Codex 才动手，他想改方案就用 work 补话。他一开始就说直接做，就带上 go 直接开发，仍需本人确认上线。他说先别推 GitHub，就带上 hold。", `"task":{"type":"string"},"id":{"type":"integer"},"go":{"type":"boolean"},"hold":{"type":"boolean"}`, c.upgrade),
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

// 列表只追加，取到的这段不会被别的聊天改写。锁不跨模型调用。
func (c *Chat) jobs() []*job {
	s := c.Sessions
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.jobs
}

func (c *Chat) job(id int) (*job, error) {
	all := c.jobs()
	i := slices.IndexFunc(all, func(j *job) bool { return j.ID == id })
	if i < 0 || c.Group != 0 && all[i].Group != c.Group {
		return nil, fmt.Errorf("没有 %d 号活", id)
	}
	return all[i], nil
}

func (c *Chat) progress(o order) (string, error) {
	if o.Stop != 0 {
		j, err := c.job(o.Stop)
		if err != nil {
			return "", err
		}
		j.mu.Lock()
		defer j.mu.Unlock()
		if j.over() {
			return fmt.Sprintf("%d 号活%s", j.ID, j.step.Load()), nil
		}
		if err := j.halt(); err != nil {
			return "", err
		}
		if d := j.Dev; d != nil && d.Commit != "" {
			if c.Group != 0 {
				return "已停，发布状态请私聊查单", nil
			}
			return "已停，远端可能已经收下提交，按原编号核对：" + d.Commit, nil
		}
		return "停了", nil
	}
	var b strings.Builder
	all := c.jobs()
	if o.ID != 0 {
		j, err := c.job(o.ID)
		if err != nil {
			return "", err
		}
		all = []*job{j}
	}
	for _, j := range slices.Backward(all) {
		if c.Group != 0 && j.from.Group != c.Group {
			continue
		}
		j.mu.Lock()
		r := j.run
		done := r.over()
		if o.ID != 0 && c.Group == 0 {
			fmt.Fprintf(&b, "%d. %s（%s）%s\n", j.ID, j.Task, r.step.Load(), j.Result)
			if d := j.Dev; done && d != nil {
				fmt.Fprintf(&b, "来源 %s，独立目录 %s，验收提交 %s，已推送 %t，安装 %s，暂缓发布 %t\n", d.Source, d.Room, d.Commit, d.Pushed, d.Installed, d.Hold)
			}
			j.mu.Unlock()
			continue
		}
		j.mu.Unlock()
		if c.Group != 0 {
			step := "进行中"
			if done {
				step = r.step.Load().(string)
			}
			fmt.Fprintf(&b, "%d 号活%s\n", j.ID, step)
			continue
		}
		elapsed := time.Since(r.since)
		if done {
			elapsed = r.took
		}
		fmt.Fprintf(&b, "%d. ", j.ID)
		if j.from.Group != 0 {
			fmt.Fprintf(&b, "群 %d · ", j.from.Group)
		}
		fmt.Fprintf(&b, "%s（%s）%s\n", j.First, elapsed.Round(time.Second), r.step.Load())
	}
	if b.Len() == 0 {
		return "还没有活", nil
	}
	return b.String(), nil
}

// 工具和核心开发共用同一档 Codex。普通后台任务沿用原配置。
func (c *Chat) codingModel() string {
	model, _, _ := strings.Cut(c.Worker, "[")
	if !strings.HasPrefix(model, "gpt-") {
		return ""
	}
	return model + "[high]"
}

func (c *Chat) hire(o order) (string, error) {
	o.Task = strings.TrimSpace(o.Task)
	if o.Task == "" && (o.ID == 0 || o.Hold == nil || *o.Hold) {
		return "", errors.New("没说要做什么")
	}
	if o.ID == 0 {
		first, _, _ := strings.Cut(o.Task, "\n")
		j := &job{ticket: ticket{First: first}}
		j.do = c.general(j)
		return c.assign(j, o.Task)
	}
	j, err := c.job(o.ID)
	if err != nil {
		return "", err
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if o.Tool != "" && (j.Dev == nil || j.Dev.Tool != o.Tool) {
		return "", errors.New("工具名与原任务不符")
	}
	if o.Task == "" {
		d := j.Dev
		if !j.over() || d == nil || d.Tree == "" || d.Plan || len(o.Examples) > 0 || o.Plan != nil || !d.Hold && j.Status == "完成" {
			return "", errors.New("没有可放行的暂缓版本或未完成的发布")
		}
		if err = c.Sessions.claim(d.Tool); err != nil {
			return "", err
		}
		d.Hold = false
		return c.assign(j, "")
	}
	if j.Dev != nil && o.Hold != nil && !*o.Hold {
		return "", errors.New("放行只传 id 和 hold=false，补充要求请先单独提出")
	}
	var cases []example
	if j.Dev != nil && len(o.Examples) > 0 {
		cases, err = c.examples(j.Dev.Tool, "本人", o.Examples)
		if err != nil {
			return "", err
		}
	}
	if j.Dev != nil && !j.over() && j.sealed.Swap(true) {
		return "", errors.New("正在发布，未打断安装。结束后再补话")
	}
	if err = j.halt(); err != nil {
		return "", err
	}
	if j.Dev != nil {
		d := j.Dev
		if d.Commit != "" && d.Installed != d.Commit {
			return "", errors.New("有未完成的发布，本人确认后只传 id 和 hold=false 续接原版本")
		}
		if err = c.Sessions.claim(d.Tool); err != nil {
			return "", err
		}
		if d.Commit != "" {
			d.Room, d.Base, d.Commit, d.Installed, j.Session = "", "", "", "", ""
			d.Pushed = false
		}
		d.Source, d.Summary, d.Tree, d.Evidence, d.Review = "本人", "", "", "", ""
		d.instructions(o)
		if cases != nil {
			d.Examples = cases
		}
	} else if j.Core {
		if j.do == nil {
			return "", errors.New("已中断的核心开发请重新发起")
		}
		if err = c.reserveCore(); err != nil {
			return "", err
		}
		if o.Hold != nil {
			j.Hold = *o.Hold
		}
	} else if j.do == nil {
		if j.Chat {
			j.Chat = false
			j.todo = j.Task + "\n"
		}
		j.do = c.general(j)
	}
	return c.assign(j, o.Task)
}

func (c *Chat) general(j *job) func(context.Context, []infra.Block) error {
	return func(ctx context.Context, blocks []infra.Block) error {
		data, err := os.ReadFile(filepath.Join(c.Home, "mind/work.md"))
		if err != nil {
			return err
		}
		if err = c.open(ctx, j, c.Worker, infra.Work, "work", string(data)); err != nil {
			return err
		}
		if err = j.save(); err != nil {
			return err
		}
		return c.speak(ctx, j, blocks)
	}
}

// 私聊可以续办群里的活，回报仍走原来的路线。
func (c *Chat) assign(j *job, task string) (string, error) {
	if j.ID == 0 {
		j.mu.Lock()
		defer j.mu.Unlock()
	}
	j.Task = strings.TrimSpace(j.Task + "\n" + task)
	if err := c.register(j); err != nil {
		if j.Dev != nil {
			c.Sessions.active.Delete(j.Dev.Tool)
		}
		if j.Core {
			<-building
		}
		return "", err
	}
	if j.Chat {
		c.away.Store(j.route, c.media)
	}
	j.todo += task + "\n"
	c.begin(j, time.Hour, []infra.Block{{Type: "text", Text: j.todo}})
	go j.from.report(j, j.run)
	return fmt.Sprintf("%d 号活开工了，做完会来报，别守着等，也别去查", j.ID), nil
}

// begin 让模型在 j 的会话里开工，不等它做完。
func (c *Chat) begin(j *job, limit time.Duration, blocks []infra.Block) {
	var ctx context.Context
	var cancel context.CancelFunc
	if j.Dev != nil {
		ctx, cancel = context.WithCancel(context.Background()) // 等核心确认时不消耗开发时限
	} else {
		ctx, cancel = context.WithTimeout(context.Background(), limit)
	}
	r := &run{self: j.Self, since: time.Now(), cancel: cancel, said: make(chan string, 100), done: make(chan struct{})}
	r.step.Store("开始")
	if j.Dev != nil && j.Dev.Commit != "" {
		r.sealed.Store(true)
	}
	j.run = r
	priority := j.ID != 0 && j.from.in != nil && (j.Dev == nil || j.Dev.Source == "本人")
	if priority {
		c.Sessions.owner(1)
	}
	go func() {
		if priority {
			defer c.Sessions.owner(-1)
		}
		defer close(r.done)
		if j.Dev != nil {
			defer c.Sessions.active.Delete(j.Dev.Tool)
		}
		if j.Core {
			defer func() { <-building }()
		}
		defer cancel()
		r.err = j.do(ctx, blocks)
		if ctx.Err() != nil {
			r.err = ctx.Err()
		}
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

// open 给 j 开一个会话，在 Home 下的 dir 里干活。那家的进程断过，就在新起的里面接回来。
func (c *Chat) open(ctx context.Context, j *job, model, role, dir, persona string) error {
	acp, err := c.Agents.Get(model, role)
	if err != nil || acp == j.acp && j.Session != "" {
		return err
	}
	j.acp = acp
	j.Session, err = acp.Open(ctx, j.Session, filepath.Join(c.Home, dir), model, "", []byte(persona))
	return err
}

// speak 把话交给 j 的会话，边听边转。
func (c *Chat) speak(ctx context.Context, j *job, blocks []infra.Block) (err error) {
	j.todo, j.words = "", ""
	j.tokens, err = j.acp.Prompt(ctx, j.Session, blocks, func(title string, search bool) {
		if search && j.search != nil {
			// ACP 读循环由多个会话共用，超出上限的重复通知不必排队。
			select {
			case j.search <- struct{}{}:
			default:
			}
		}
		title, _, _ = strings.Cut(title, "\n")
		log.Printf("聊天 %d 在做：%s", c.Group, title)
		j.step.Store(title)
	}, func(text string) {
		j.words += text + "\n"
		j.said <- text
	})
	return err
}

// 群里派的活，结果不进群会话。私聊收单仍由她自己转告。
func (c *Chat) report(j *job, r *run) {
	id := j.ID
	answer := "做完了"
	for done := false; !done; {
		select {
		case answer = <-r.said:
		case <-r.done:
			done = len(r.said) == 0
		}
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.run == r && j.Chat {
		c.away.Delete(j.route)
	}
	if j.run != r || errors.Is(r.err, context.Canceled) {
		return
	}
	status := "完成了"
	if j.Dev != nil {
		answer = j.words
	}
	if r.candidate != "" {
		status, answer = "试跑通过，待确认", r.candidate
	}
	if r.err != nil {
		status = "没做成"
		answer = "失败：" + r.err.Error()
		if d := j.Dev; d != nil && d.Commit != "" {
			answer += fmt.Sprintf("\n验收提交 %s，安装 %s。请核对远端，确认后可按原编号续接。", d.Commit, d.Installed)
		}
		log.Printf("聊天 %d 的 %d 号活%s", c.Group, id, answer)
	}
	// 出站前先结单。进程在桥回执前断开时，重启只供查阅。
	j.Status, j.Result = r.step.Load().(string), answer
	if err := j.save(); err != nil {
		log.Print(err)
		return
	}
	if d := j.Dev; d != nil && r.err == nil && d.Commit != "" && d.Installed == d.Commit {
		for _, group := range c.Groups {
			c.Rooms[group].Push(infra.Message{News: d.Tool})
		}
	}
	// 私聊刚转后台时图片可能已经发出，静默标记不能变成下一轮的后台来信。
	if j.Chat && strings.TrimSpace(answer) == "[[noreply]]" {
		return
	}
	if c.Group == 0 && (r.candidate != "" || j.Dev != nil) {
		if r.candidate == "" {
			answer = fmt.Sprintf("%d 号活%s\n%s", id, status, answer)
		}
		if !c.Private.Push(infra.Message{Outgoing: answer}) {
			log.Print("私聊已断开，结果保留在本机")
		}
		return
	}
	if c.in == nil {
		return
	}
	answer = strings.ReplaceAll(answer, "[[split]]", "\n")
	if c.Group != 0 {
		report := &infra.JobReport{Status: fmt.Sprintf("%d 号活%s", id, status), Detail: answer, From: c.in}
		if !c.Private.Push(infra.Message{Group: c.Group, Self: r.self, Report: report}) {
			log.Printf("群 %d 的 %d 号活没能送进私聊", c.Group, id)
		}
		return
	}
	c.in.Text(-1, "后台", capabilities.Clip(fmt.Sprintf("%d 号活：%s", id, answer)))
}

// 每段优先在空行处分开，长段按字符切开，整份报告仍只发一张卡片。
func reportNodes(title, text string) []string {
	nodes := []string{title}
	const limit = 1000
	for rest := []rune(text); len(rest) > 0; {
		n := min(len(rest), limit)
		if n < len(rest) {
			for i := n; i > 1; i-- {
				if rest[i-1] == '\n' && rest[i-2] == '\n' {
					n = i
					break
				}
			}
		}
		if part := string(rest[:n]); strings.TrimSpace(part) != "" {
			nodes = append(nodes, part)
		}
		rest = rest[n:]
	}
	return nodes
}

func (c *Chat) forwardReport(ctx context.Context, m infra.Message) error {
	r := m.Report
	title := fmt.Sprintf("群 %d · %s", m.Group, r.Status)
	_, err := c.QQ.Fold(ctx, 0, c.Owner, m.Self, c.Names[0], reportNodes(title, r.Detail))
	notice := r.Status + "，详情已私发。"
	if err != nil {
		notice = r.Status + "，私聊回执未确认。"
	}
	if !r.From.Push(infra.Message{Outgoing: notice}) {
		log.Printf("群 %d 已禁言或断开，跳过任务通知", m.Group)
	}
	return c.sent(memory.Line{Text: capabilities.Clip(title + "\n" + r.Detail)}, err)
}
