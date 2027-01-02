package capabilities

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sbot5/soyo/internal/infra"
)

// 授权随调用重读。配置有误时聊天可用上次的安全设置，开发和安装必须停止。
type ToolSettings struct {
	Policy
	Timeout time.Duration
	Fault   error
}

type Jobs struct {
	repository
	agents   *infra.Agents
	worker   string
	settings func(int64) ToolSettings
	notify   func(*Report)

	building      chan struct{}
	switching     sync.Mutex    // 退版只等正在进行的切换，不等开发。
	coreChanged   chan struct{} // switching 锁下通知等待发布的工具。
	retiring      bool
	cancelPublish context.CancelFunc

	mu      sync.Mutex
	history []*job
	nextID  int
	active  sync.Map // 同名工具只允许一单在复现或开发
	owners  int
	free    chan struct{} // 本人插单结束时唤醒自主开发
}

func NewJobs(agents *infra.Agents, worker string, settings func(int64) ToolSettings, notify func(*Report)) *Jobs {
	return &Jobs{repository: repository{agents.Home}, agents: agents, worker: worker, settings: settings, notify: notify,
		building: make(chan struct{}, 1), coreChanged: make(chan struct{})}
}

type job struct {
	mu sync.Mutex // 同一单的补话、停止和批准互斥
	ticket
	jobs       *Jobs
	acp        *infra.ACP
	pictures   []infra.Block
	sources    []int64
	archiveErr error
	tool       *ToolResult
	todo       string // 模型会话准备失败时保留尚未送达的输入。
	core       *coreWork
	candidate  []string    // 试跑通过，直接给本人看
	sealed     atomic.Bool // 补话和发布只有先到的一方可以继续
	run        *Run
}

func (s *Jobs) newJob(t ticket) *job {
	if t.Worker == "" {
		t.Worker = s.worker
	}
	return &job{ticket: t, jobs: s}
}

func (s *Jobs) job(group int64, id int) (*job, error) {
	for _, j := range s.listJobs() {
		if j.ID == id && (group == 0 || j.Group == group) {
			return j, nil
		}
	}
	return nil, fmt.Errorf("没有 %d 号活", id)
}

// 列表只追加，取到的这段不会被别的聊天改写。锁不跨模型调用。
func (s *Jobs) listJobs() []*job {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.history
}

// 每单独立存档。开发中只由执行者写，补话、停止和回报等这一趟结束再接手。
type ticket struct {
	ID                          int
	Group                       int64
	First, Task, Status, Result string
	Core, Hold, Chat            bool
	Plan, Session               string
	Action                      string `json:",omitempty"`
	Worker                      string `json:",omitempty"`
	Dev                         *development
	Started                     time.Time
}

func saveJSON(path string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if err = os.WriteFile(path+".tmp", data, 0600); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}

func (j *job) save() error {
	return saveJSON(filepath.Join(j.jobs.home, "jobs", fmt.Sprint(j.ID)+".json"), j.ticket)
}

func (j *job) register() error {
	s := j.jobs
	s.mu.Lock()
	defer s.mu.Unlock()
	fresh := j.ID == 0
	if fresh {
		s.nextID++
		j.ID = s.nextID
	}
	j.Started, j.Status, j.Result = time.Now(), "进行中", ""
	if err := j.save(); err != nil {
		return err
	}
	if fresh {
		s.history = append(s.history, j)
	}
	return nil
}

func (s *Jobs) Restore(groups []int64, talk bool) error {
	dir := filepath.Join(s.home, "jobs")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	files, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil {
		return err
	}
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
		if talk && t.Status == "进行中" { // talk 不能接管或中断在线任务
			continue
		}
		if t.Chat {
			t.Session = ""
		}
		j := s.newJob(t)
		s.history = append(s.history, j)
		if j.Core && j.Plan != "" {
			j.core = &coreWork{planning: true}
		}
		if j.Status == "进行中" {
			if j.Dev != nil && (j.Group == 0 || slices.Contains(groups, j.Group)) && s.claim(j.Dev.Tool) == nil {
				resume = append(resume, j)
				continue
			}
			j.Status = "已中断"
			if err = j.save(); err != nil {
				return err
			}
		}
	}
	slices.SortFunc(s.history, func(a, b *job) int { return a.ID - b.ID })
	for _, j := range resume {
		j.mu.Lock()
		j.launch()
		j.mu.Unlock()
	}
	return nil
}

// 暂缓版本由本人放行时，仍按原工具任务的来源排队。
func (j *job) byOwner() bool {
	if j.Dev != nil {
		return j.Dev.Source == ownerRequest
	}
	return j.core == nil || !j.core.fromLife
}

// 本人随时开工。自主任务到下一步时等插单完成。
func (s *Jobs) trackOwner(delta int) {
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

func (j *job) priority(ctx context.Context) error {
	if j.byOwner() {
		return ctx.Err()
	}
	j.jobs.mu.Lock()
	free := j.jobs.free
	j.jobs.mu.Unlock()
	if free == nil {
		return ctx.Err()
	}
	j.run.step.Store("等本人插单完成")
	j.jobs.agents.Busy.Add(-1)
	defer j.jobs.agents.Busy.Add(1)
	return wait(ctx, free)
}

func (j *job) halt() error {
	if j.run == nil {
		return nil
	}
	<-j.run.Cancel()
	return j.archiveErr
}

func (s *Jobs) Progress(group int64, id, stop int) (string, error) {
	if id := cmp.Or(stop, id); id != 0 {
		j, err := s.job(group, id)
		if err != nil {
			return "", err
		}
		j.mu.Lock()
		defer j.mu.Unlock()
		if stop != 0 && !j.run.Over() {
			if err := j.halt(); err != nil {
				return "", err
			}
			if j.Status != "已停" {
				return j.brief(), nil
			}
			if j.Dev == nil || j.Dev.Commit == "" {
				return "停了", nil
			}
			if group != 0 {
				return "已停，发布状态请私聊查单", nil
			}
			return "已停，远端可能已经收下提交，按原编号核对：" + j.Dev.Commit, nil
		}
		if group != 0 || stop != 0 {
			return j.brief(), nil
		}
		text := fmt.Sprintf("%d. %s（%s）", j.ID, j.Task, j.progress())
		if j.run.Over() {
			text += j.Result
		}
		if d := j.Dev; d != nil && j.run.Over() {
			text += fmt.Sprintf("\n来源 %s，独立目录 %s，验收提交 %s，已推送 %t，安装 %s，暂缓发布 %t", d.Source, d.Room, d.Commit, d.Pushed, d.Installed, d.Hold)
		}
		return text, nil
	}
	var lines []string
	for _, j := range slices.Backward(s.listJobs()) {
		if group != 0 && j.Group != group {
			continue
		}
		j.mu.Lock()
		if group != 0 {
			lines = append(lines, j.brief())
		} else {
			first := j.First
			if j.Group != 0 {
				first = fmt.Sprintf("群 %d · %s", j.Group, first)
			}
			lines = append(lines, fmt.Sprintf("%d. %s（%s）%s", j.ID, first, j.run.elapsed().Round(time.Second), j.progress()))
		}
		j.mu.Unlock()
	}
	return cmp.Or(strings.Join(lines, "\n"), "还没有活"), nil
}

// 群里只给最终状态，不透露执行中的命令和文件名。
func (j *job) brief() string {
	step := "进行中"
	if j.run.Over() {
		step = j.progress()
	}
	return fmt.Sprintf("%d 号活%s", j.ID, step)
}

func (j *job) progress() string {
	if j.run.Over() {
		return j.Status
	}
	return j.run.step.Load().(string)
}

// 自主生活只能读最近一项兴趣工具的结果。
func (s *Jobs) LatestInterest() (name, status, result string) {
	for _, j := range slices.Backward(s.listJobs()) {
		j.mu.Lock()
		if j.run.Over() && j.Dev != nil && j.Dev.Source == Interest {
			name, status, result = j.Dev.Tool, j.Status, j.Result
			j.mu.Unlock()
			return
		}
		j.mu.Unlock()
	}
	return
}

// 普通工具和原聊天的来源绑定，独立委托由本人按编号停止。
func (s *Jobs) Withdraw(group, id int64) {
	for _, j := range s.listJobs() {
		if j.Group == group && slices.Contains(j.sources, id) {
			j.run.Cancel()
		}
	}
}
