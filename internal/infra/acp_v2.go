package infra

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// v2 的 prompt 回包只确认插入。读循环按会话收状态，根会话独占一次
// Open、Prompt 或 Rewind；追加只占用发送和记账那一刻的锁。
type session struct {
	op sync.Mutex
	sync.Mutex
	id     string
	closed bool
	activity
	children       map[string]*activity
	used           int
	run            *turn
	last, rewound  string
	rewinding      int64
	cursor, anchor string
	rewind         bool
}

type activity struct {
	State      string
	Background []json.RawMessage
	missing    bool
}

func (w activity) busy() bool { return w.State != "idle" || w.missing || len(w.Background) > 0 }

type message struct {
	strings.Builder
	sent string
}

type turn struct {
	*reply
	done                         chan struct{}
	finished, started, uncertain bool
	pending                      int
	added                        []string
	users                        map[string]bool
	err                          error
	tools                        map[string]bool
	messages                     map[string]*message
	order                        []string
}

func (a *ACP) session(id string) *session {
	if v, ok := a.sessions.Load(id); ok {
		return v.(*session)
	}
	v, _ := a.sessions.LoadOrStore(id, &session{id: id, children: map[string]*activity{}})
	return v.(*session)
}

// NeedsResume 关闭后由调用方带最新人格与工具配置重新 Open。
func (a *ACP) NeedsResume(id string) bool {
	select {
	case <-a.closed:
		return true
	default:
	}
	if !a.v2.Load() {
		v, ok := a.replies.Load(id)
		return ok && v == (*reply)(nil)
	}
	v, ok := a.sessions.Load(id)
	if !ok {
		return true
	}
	s := v.(*session)
	s.Lock()
	defer s.Unlock()
	return s.id != id || s.closed
}

func (a *ACP) reset(s *session) {
	for child := range s.children {
		a.sessions.CompareAndDelete(child, s)
	}
	clear(s.children)
	s.activity = activity{}
	s.last, s.anchor, s.cursor, s.rewound = "", "", "", ""
	s.used = 0
}

func (s *session) busy() bool {
	if s.activity.busy() {
		return true
	}
	for _, c := range s.children {
		if c.busy() {
			return true
		}
	}
	return false
}

func (s *session) work(id string) *activity {
	if id == s.id {
		return &s.activity
	}
	return s.children[id]
}

func (a *ACP) active(id string) bool {
	v, ok := a.sessions.Load(id)
	if !ok {
		return false
	}
	s := v.(*session)
	s.Lock()
	defer s.Unlock()
	if s.run == nil || s.run.finished || s.run.ctx.Err() != nil {
		return false
	}
	w := s.work(id)
	return w != nil && (w.State == "running" || w.State == "requires_action" || w.State == "idle" && len(w.Background) > 0)
}

// idle 是快照。只有见过活动状态，本轮所有插入都确认了，且后台也结束才结单。
// 追加可能被留到下个活动区间，不能把上个区间的 idle 当作追加已执行。
func (s *session) settle() {
	r := s.run
	if r == nil || r.finished {
		return
	}
	if r.err == nil {
		if !r.started || r.pending != 0 || s.busy() {
			return
		}
		for _, id := range r.added {
			if !r.users[id] {
				return
			}
		}
	}
	r.finished = true
	close(r.done)
}

func (a *ACP) receive(id string, u update) {
	s := a.session(id)
	s.Lock()
	defer s.Unlock()
	defer s.settle()
	r := s.run
	live := r != nil && !r.finished && r.ctx.Err() == nil
	root := s.id == id
	switch u.SessionUpdate {
	case "subagent_update":
		child := u.SessionID
		if child == "" || child == s.id {
			return
		}
		if v, _ := a.sessions.LoadOrStore(child, s); v != s {
			return
		}
		if s.children[child] == nil {
			s.children[child] = &activity{State: "idle"}
		}
		if len(u.State) > 0 {
			var w activity
			if json.Unmarshal(u.State, &w) != nil {
				w.State = "unknown"
			}
			if w.Background == nil {
				w.missing = s.children[child].Background != nil
				w.Background = s.children[child].Background
			}
			s.children[child] = &w
		}
		return
	case "state_update":
		w := s.work(id)
		if w == nil {
			return
		}
		previous := w.State
		if json.Unmarshal(u.State, &w.State) != nil || string(u.State) == "null" {
			w.State = "unknown"
		}
		w.missing = w.Background != nil && u.Background == nil
		if u.Background != nil {
			w.Background = u.Background
		}
		if !root || !live {
			if root && w.State != "idle" {
				s.last = ""
			}
			return
		}
		if w.State == "running" || w.State == "requires_action" {
			r.started = true
			for id := range r.users {
				r.users[id] = true
			}
		} else if w.State == "idle" && previous != "idle" && r.started {
			if u.StopReason == "error" && u.Error != nil {
				r.err = errors.New(u.Error.Message)
			} else if u.StopReason != "end_turn" {
				r.err = fmt.Errorf("模型没说完：%s", u.StopReason)
			}
		}
		return
	}
	if !root {
		return
	}
	switch u.SessionUpdate {
	case "cursor_update":
		if u.CursorID == "" {
			return
		}
		if u.Anchor.Type == "user_message" && u.Anchor.Position == "before" && u.Anchor.MessageID != "" {
			if s.cursor != u.CursorID {
				s.rewind = false
			}
			s.anchor, s.cursor = u.Anchor.MessageID, u.CursorID
		}
		if s.cursor == u.CursorID && len(u.Capabilities) > 0 {
			var caps struct{ Rewind *object }
			s.rewind = json.Unmarshal(u.Capabilities, &caps) == nil && caps.Rewind != nil
		}
	case "session_rewound":
		a.reset(s)
		s.State = "idle"
		if _, ok := a.waiting.Load(s.rewinding); ok {
			s.rewound = u.CursorID
		}
		if live {
			r.err = errors.New("模型已回退会话")
		}
	case "usage_update":
		var used int
		if len(u.Used) > 0 && json.Unmarshal(u.Used, &used) == nil {
			s.used = used
		}
	case "user_message", "user_message_chunk":
		if live && u.MessageID != "" {
			r.users[u.MessageID] = s.State != "idle" || r.users[u.MessageID]
		}
	default:
		if live && s.State != "idle" {
			r.output(u)
		}
	}
}

func (r *turn) output(u update) {
	switch u.SessionUpdate {
	case "tool_call_update":
		if u.ToolCallID == "" || r.tools[u.ToolCallID] {
			return
		}
		r.acted = true
		if u.Title == "" && u.Kind == "" && !u.search() {
			return
		}
		r.tools[u.ToolCallID] = true
		r.speak()
		r.doing(u.Title, u.search())
	case "agent_message", "agent_message_chunk":
		id := u.MessageID
		if id == "" {
			return
		}
		b, ok := r.messages[id]
		if !ok {
			b = &message{}
			r.messages[id] = b
			r.order = append(r.order, id)
		}
		if len(u.Content) == 0 {
			return
		}
		type part struct{ Type, Text string }
		var parts []part
		if u.SessionUpdate == "agent_message" {
			r.err = json.Unmarshal(u.Content, &parts)
			b.Reset()
		} else {
			parts = make([]part, 1)
			r.err = json.Unmarshal(u.Content, &parts[0])
		}
		for _, p := range parts {
			if p.Type == "text" {
				b.WriteString(p.Text)
			}
		}
	}
}

func (r *turn) speak() {
	for _, id := range r.order {
		m := r.messages[id]
		if tail, ok := strings.CutPrefix(m.String(), m.sent); ok {
			r.text.WriteString(tail)
		}
		m.sent = m.String() // 已发的话不再投递，交错的后续分块仍可续上。
		r.flush()
	}
}

func (a *ACP) prompt2(id string, callbacks *reply, blocks []Block) (int, error) {
	ctx := callbacks.ctx
	s := a.session(id)
	if s.id != id || !s.op.TryLock() {
		return 0, errors.New("该会话上一轮还没结束或不是根会话")
	}
	defer s.op.Unlock()
	r := &turn{reply: callbacks, done: make(chan struct{}), pending: 1, users: map[string]bool{}, tools: map[string]bool{}, messages: map[string]*message{}}
	s.Lock()
	if s.closed || s.busy() {
		s.Unlock()
		return 0, errors.New("会话仍有工作或状态未知，未投递消息")
	}
	s.run, s.last, s.anchor, s.cursor = r, "", "", ""
	s.Unlock()
	p, err := a.request(ctx, "session/prompt", object{"sessionId": id, "prompt": blocks})
	if err == nil && p.Result.MessageID == "" {
		err = errors.New("缺少 messageId，投递情况不明")
	}
	if err == nil {
		s.Lock()
		r.pending--
		r.added = append(r.added, p.Result.MessageID)
		s.settle()
		s.Unlock()
		select {
		case <-r.done:
		case <-ctx.Done():
		case <-a.closed:
			err = errors.New("连接断了，执行结果不明")
		}
	}
	s.Lock()
	s.run = nil
	if err == nil {
		err = r.err
	}
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	if err == nil {
		s.last = p.Result.MessageID
		if len(r.added) > 1 {
			s.anchor = ""
		}
		used := s.used
		s.Unlock()
		r.speak()
		return used, nil
	}
	closeRoot := ctx.Err() != nil || s.busy() || p.Error == nil && (r.pending > 0 || !r.finished || r.uncertain)
	s.closed = closeRoot
	s.Unlock()
	if closeRoot {
		// session/cancel 只管前台。关闭根会话一并停止子会话、后台终端和挂起的插入。
		stop, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		result, e := a.request(stop, "session/close", object{"sessionId": id})
		s.Lock()
		a.reset(s)
		s.Unlock()
		if e != nil && (result.Error == nil || result.Error.Code != -32002) {
			return 0, fmt.Errorf("无法确认模型已停止：%v（%v）", e, err)
		}
	}
	return 0, a.spent(err, r.acted)
}

// Append 只有明确没有投递时才返回 false,nil；断线或丢失回包不能补发。
func (a *ACP) Append(ctx context.Context, id string, blocks []Block) (bool, error) {
	if !a.v2.Load() {
		return false, nil
	}
	s := a.session(id)
	s.Lock()
	r := s.run
	if id != s.id || r == nil || r.finished || r.ctx.Err() != nil || (s.State != "running" && s.State != "requires_action") {
		s.Unlock()
		return false, nil
	}
	if ctx.Err() != nil {
		s.Unlock()
		return false, ctx.Err()
	}
	r.pending++
	// 与取消排序；请求写完就释放会话锁，不等待插入。
	wait, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(r.ctx, cancel)
	defer stop()
	p, err := a.call(wait, func(seq int64) error {
		defer s.Unlock()
		return a.write(object{"id": seq, "method": "session/prompt", "params": object{"sessionId": id, "prompt": blocks}})
	})
	s.Lock()
	defer s.Unlock()
	defer s.settle()
	r.pending--
	if err == nil {
		err = p.check("session/prompt")
	}
	if p.Error != nil {
		if p.Error.Code == -32601 {
			return false, nil
		}
		return false, err
	}
	if err == nil && p.Result.MessageID == "" {
		err = errors.New("缺少 messageId")
	}
	if err != nil {
		r.uncertain = true
		r.err = fmt.Errorf("补话投递不明，不能重发：%w", err)
		return false, r.err
	}
	r.added = append(r.added, p.Result.MessageID)
	return true, nil
}

// Turn 给出最近成功轮次的首条用户消息。只有明确锚定在它之前的可回退游标才安全。
func (a *ACP) Turn(id string) (messageID, cursor string) {
	if !a.v2.Load() || a.NeedsResume(id) {
		return
	}
	s := a.session(id)
	s.Lock()
	defer s.Unlock()
	if s.busy() {
		return
	}
	if s.last != "" && s.anchor == s.last && s.rewind {
		cursor = s.cursor
	}
	return s.last, cursor
}

func (a *ACP) Rewind(ctx context.Context, id, cursor string) error {
	if !a.v2.Load() || cursor == "" {
		return errors.New("没有可回退的游标")
	}
	s := a.session(id)
	if !s.op.TryLock() {
		return errors.New("会话仍在使用")
	}
	defer s.op.Unlock()
	a.agents.Busy.Add(1)
	defer a.agents.Busy.Add(-1)
	p, err := a.call(ctx, func(seq int64) error {
		s.Lock()
		defer s.Unlock()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if s.id != id || s.closed || s.busy() || s.last == "" || s.anchor != s.last || !s.rewind || s.cursor != cursor {
			return errors.New("游标已失效")
		}
		s.last, s.rewound, s.rewinding = "", "", seq
		return a.write(object{"id": seq, "method": "session/rewind", "params": object{"sessionId": id, "cursorId": cursor}})
	})
	if err != nil {
		return err
	}
	if err = p.check("session/rewind"); err != nil {
		return err
	}
	s.Lock()
	defer s.Unlock()
	if s.rewound != cursor {
		return errors.New("没有收到对应的 session_rewound")
	}
	return nil
}
