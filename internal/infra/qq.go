package infra

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

var ErrUnsent = errors.New("QQ 消息尚未发出")

type QQ struct {
	requests[event]
	self atomic.Int64
	conn *websocket.Conn
}

// Member 是群名单里的一行。消息里的发送者也长这样，只是没有头衔。
type Member struct {
	ID                          int64 `json:"user_id"`
	Nickname, Card, Role, Title string
}

func (m Member) Name() string {
	return cmp.Or(m.Card, m.Nickname, strconv.FormatInt(m.ID, 10))
}

type Message struct {
	Request  *Request      `json:"-"`
	Notice   string        `json:"-"`
	Mute     time.Duration `json:"-"`
	ID       int64         `json:"message_id"`
	Group    int64         `json:"group_id"`
	User     int64         `json:"user_id"`
	Self     int64         `json:"self_id"`
	Sender   Member
	Segments []Segment `json:"message"`
}

type Segment struct {
	Type string
	Data struct{ Text, QQ, ID, URL, Summary, Data string }
}

func (m Message) MentionsSelf() bool {
	return slices.ContainsFunc(m.Segments, func(s Segment) bool {
		return s.Type == "at" && s.Data.QQ == strconv.FormatInt(m.Self, 10)
	})
}

type event struct {
	Message
	RequestType   string `json:"request_type"`
	Sub           string `json:"sub_type"`
	Duration      int
	Flag, Comment string
	Notice        string `json:"notice_type"`
	Post          string `json:"post_type"`
	Kind          string `json:"message_type"`
	Echo          int64
	Meta          string `json:"meta_event_type"`
	Interval      int64
	Status        json.RawMessage // 心跳是对象，动作回执是字符串
	Data          json.RawMessage
}

func Connect(url, token string) (*QQ, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + token}}})
	if err != nil {
		return nil, fmt.Errorf("无法连接 QQ 桥")
	}
	conn.SetReadLimit(8 << 20)
	q := &QQ{conn: conn}
	q.closed = make(chan struct{})
	return q, nil
}

func (q *QQ) Listen(route func(Message)) error {
	defer q.conn.CloseNow()
	defer close(q.closed)
	var watchdog *time.Timer
	for {
		_, data, err := q.conn.Read(context.Background())
		if err != nil {
			return errors.New("QQ 桥连接断开")
		}
		var e event
		if err = json.Unmarshal(data, &e); err != nil {
			log.Print("QQ 桥事件格式不对")
			continue
		}
		if e.Self > 0 {
			q.self.Store(e.Self)
		}
		if e.Post == "meta_event" {
			if e.Meta == "heartbeat" && e.Interval > 0 {
				// 桥自己声明心跳间隔。连续三个周期都收不到就关掉失效的连接。
				wait := 3 * time.Duration(e.Interval) * time.Millisecond
				if watchdog == nil {
					watchdog = time.AfterFunc(wait, func() { q.conn.CloseNow() })
					defer watchdog.Stop()
				} else {
					watchdog.Reset(wait)
				}
			}
			continue
		}
		if e.Echo != 0 {
			q.answer(e.Echo, e)
			continue
		}
		switch e.Post {
		case "message":
			if e.User != e.Self && e.User > 0 && e.Self > 0 && (e.Group == 0 && e.Kind == "private" || e.Group > 0 && e.Kind == "group") {
				route(e.Message)
			}
		case "request":
			if e.RequestType == "group" && e.Flag != "" && e.Group > 0 && e.User > 0 && (e.Sub == "invite" || e.Sub == "add") {
				route(Message{Request: &Request{e.Group, e.User, e.Sub, e.Flag, e.Comment}})
			}
		case "notice":
			switch {
			case e.Notice == "group_ban" && e.Group > 0 && (e.User == e.Self || e.User == 0):
				route(Message{Group: e.Group, Notice: "mute", Mute: time.Duration(e.Duration) * time.Second})
			case e.Notice == "group_decrease" && e.Group > 0 && e.User > 0:
				if e.User == q.self.Load() {
					e.User = 0 // 自己离群，结束全群约定
				}
				route(Message{Group: e.Group, User: e.User, Notice: "stop"})
			case e.ID != 0 && (e.Group > 0 && e.Notice == "group_recall" || e.Group == 0 && e.Notice == "friend_recall"):
				route(Message{Group: e.Group, User: e.User, Notice: "recall", ID: e.ID})
			}
		}
	}
}

func (q *QQ) action(ctx context.Context, name string, params object, out any) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	e, err := q.call(ctx, func(id int64) error {
		return q.write(ctx, name, params, id)
	})
	if err != nil {
		return err
	}
	if string(e.Status) != `"ok"` {
		return fmt.Errorf("QQ 桥未完成 %s", name)
	}
	if err := json.Unmarshal(e.Data, out); err != nil {
		return fmt.Errorf("QQ 桥返回的 %s 数据格式不对", name)
	}
	return nil
}

// GroupNames 只给她看已开启聊天的群名，编号和配置顺序一致。
func (q *QQ) GroupNames(ctx context.Context, groups []int64) (string, error) {
	var list []struct {
		ID   int64  `json:"group_id"`
		Name string `json:"group_name"`
	}
	if err := q.action(ctx, "get_group_list", object{}, &list); err != nil {
		return "", err
	}
	var result strings.Builder
	for _, g := range list {
		if i := slices.Index(groups, g.ID); i >= 0 {
			fmt.Fprintf(&result, "%d %q\n", i+1, g.Name)
		}
	}
	return result.String(), nil
}

// Members 拉一个群的名单。每条消息都查会被腾讯封号，拉到的要留着用。
func (q *QQ) Members(ctx context.Context, group int64) (map[int64]Member, error) {
	var list []Member
	err := q.action(ctx, "get_group_member_list", object{"group_id": group}, &list)
	people := map[int64]Member{}
	for _, m := range list {
		people[m.ID] = m
	}
	return people, err
}

type Request struct {
	Group, User        int64
	Sub, Flag, Comment string
}

func (q *QQ) Review(ctx context.Context, r Request, approve bool) error {
	return q.action(ctx, "set_group_add_request", object{"flag": r.Flag, "sub_type": r.Sub, "approve": approve}, &struct{}{})
}

func (q *QQ) Typing(ctx context.Context, owner int64) error {
	return q.write(ctx, "set_input_status", object{"user_id": owner, "event_type": 1}, 0)
}

func (q *QQ) write(ctx context.Context, name string, params object, id int64) error {
	frame := object{"action": name, "params": params}
	if id != 0 {
		frame["echo"] = id
	}
	data, err := json.Marshal(frame)
	if err = cmp.Or(ctx.Err(), err); err != nil {
		// 写入前的失败才能证明没有发出。
		return errors.Join(ErrUnsent, err)
	}
	if err := q.conn.Write(ctx, websocket.MessageText, data); err != nil {
		return cmp.Or(ctx.Err(), fmt.Errorf("QQ 桥写入 %s 失败", name))
	}
	return nil
}

// Part 是要发出去的一段。
type Part struct {
	Type string `json:"type"`
	Data object `json:"data"`
}

func Reply(id int64) Part { return Part{"reply", object{"id": strconv.FormatInt(id, 10)}} }

func Text(text string) Part { return Part{"text", object{"text": text}} }

func At(m Member) Part {
	return Part{"at", object{"qq": strconv.FormatInt(m.ID, 10), "name": m.Name()}}
}

// File 的 kind 是 image、record 或 sticker。
func File(kind string, data []byte) Part {
	payload := object{"file": "base64://" + base64.StdEncoding.EncodeToString(data)}
	if kind == "sticker" {
		kind, payload["sub_type"], payload["summary"] = "image", 1, "[动画表情]"
	}
	return Part{kind, payload}
}

func (q *QQ) Send(ctx context.Context, group, owner int64, text string, parts ...Part) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, errors.Join(ErrUnsent, err)
	}
	if q == nil {
		_, err := fmt.Println(text)
		return 0, err
	}
	if len(parts) == 0 {
		parts = []Part{Text(text)}
	}
	if group == 0 {
		return q.deliver(ctx, "send_private_msg", object{"user_id": owner, "message": parts})
	}
	return q.deliver(ctx, "send_group_msg", object{"group_id": group, "message": parts})
}

// Fold 把几段话合成一张聊天记录。私聊只发给本人。
func (q *QQ) Fold(ctx context.Context, group, owner int64, name string, texts []string) (int64, error) {
	if q == nil {
		return q.Send(ctx, group, owner, strings.Join(texts, "\n\n"))
	}
	self := q.self.Load()
	if self <= 0 {
		var bot Member
		if err := q.action(ctx, "get_login_info", object{}, &bot); err != nil {
			return 0, errors.Join(ErrUnsent, err)
		}
		if bot.ID <= 0 {
			return 0, fmt.Errorf("%w：缺少机器人账号", ErrUnsent)
		}
		self = bot.ID
		q.self.Store(self)
	}
	var nodes []Part
	for _, text := range texts {
		nodes = append(nodes, Part{"node", object{"user_id": self, "nickname": name, "content": []Part{Text(text)}}})
	}
	if group == 0 {
		return q.deliver(ctx, "send_private_forward_msg", object{"user_id": owner, "messages": nodes})
	}
	return q.deliver(ctx, "send_group_forward_msg", object{"group_id": group, "messages": nodes})
}

func (q *QQ) deliver(ctx context.Context, method string, params object) (int64, error) {
	var ack Message
	if err := q.action(ctx, method, params, &ack); err != nil {
		return 0, err
	}
	if ack.ID == 0 {
		return 0, fmt.Errorf("发送回执缺少 message_id")
	}
	return ack.ID, nil
}

// React 给一条群消息贴表情。
func (q *QQ) React(ctx context.Context, message int64, face string) error {
	id, ok := faceID[face]
	if !ok {
		return fmt.Errorf("没有表情 %s", face)
	}
	return q.action(ctx, "set_msg_emoji_like", object{"message_id": message, "emoji_id": id, "set": true}, &struct{}{})
}

type Content struct {
	ID, User, Self int64
	QuotedID       int64
	Indirect       bool
	Written        string // 只取本人输入的文字，不含名片、图片摘要和转发
	Direct, Quoted string // 消息本身和明确引用的末张图，转发内的图只供阅读
	Name, Text     string
	Quote          string // 引用的那条，不算他这次说的
	Images         []string
	Mentions       []int64
	At             bool // @ 了她，或者回复她
	Other          bool // 这条消息里还 @ 了别人
}

var labels = map[string]string{"video": "[视频]", "file": "[文件]"}

// 一份聊天记录最多念这么多条。
const foldLimit = 50

// content 把一条消息读成文字和图。转发和语音要再问桥，转发里还能套转发，left 是还能打开几份。
func (q *QQ) content(ctx context.Context, m Message, people map[int64]Member, left *int) (c Content, reply string) {
	c.ID, c.User, c.Self = m.ID, m.User, m.Self
	m.Sender.ID = m.User
	c.Name = m.Sender.Name()
	for _, s := range m.Segments {
		switch s.Type {
		case "text":
			c.Written += s.Data.Text + "\n"
			c.Text += s.Data.Text
		case "at":
			name := s.Data.QQ
			if id, err := strconv.ParseInt(name, 10, 64); err != nil {
				name, c.Other = "全体成员", true
			} else if id == m.Self {
				name, c.At = "你", true
			} else {
				c.Other = true
				if id > 0 && !slices.Contains(c.Mentions, id) {
					c.Mentions = append(c.Mentions, id)
				}
				if p, ok := people[id]; ok {
					name = p.Name()
				}
			}
			c.Text += "@" + name + " "
		case "face":
			c.Text += "[" + cmp.Or(faceName[s.Data.ID], "表情") + "]"
		case "json":
			c.Text += "[卡片]"
			var card struct {
				Meta map[string]struct{ Title, Desc, QQDocURL, JumpURL string }
			}
			if json.Unmarshal([]byte(s.Data.Data), &card) == nil && len(card.Meta) == 1 {
				for _, v := range card.Meta {
					c.Text += fmt.Sprintf(" %s %s %s", v.Title, v.Desc, cmp.Or(v.QQDocURL, v.JumpURL))
				}
			}
		case "reply":
			reply = s.Data.ID
		case "image":
			c.Text += cmp.Or(s.Data.Summary, "[图片]")
			c.Direct = s.Data.URL
			c.Images = append(c.Images, s.Data.URL)
		case "record":
			c.Text += "[语音]"
			if m.ID == 0 {
				break
			}
			var heard struct{ Text string }
			if err := q.action(ctx, "fetch_ptt_text", object{"message_id": m.ID}, &heard); err != nil {
				log.Printf("语音没转成字: %v", err)
				heard.Text = "（没听清）"
			}
			c.Text += heard.Text
		case "forward":
			c.Indirect = true
			c.Text += "[聊天记录]"
			if *left == 0 {
				break
			}
			*left--
			var inside struct{ Messages []Message }
			if err := q.action(ctx, "get_forward_msg", object{"id": s.Data.ID}, &inside); err != nil {
				log.Printf("聊天记录没打开: %v", err)
				c.Text += "（没打开）"
			}
			for i, node := range inside.Messages {
				if i == foldLimit {
					c.Text += fmt.Sprintf("\n（后面还有 %d 条）", len(inside.Messages)-i)
					break
				}
				node.ID = 0 // 里面的语音桥转不了
				one, _ := q.content(ctx, node, people, left)
				c.Text += "\n" + one.Name + "：" + Indent(one.Text)
				c.Images = append(c.Images, one.Images...)
			}
		default:
			c.Text += cmp.Or(labels[s.Type], "["+s.Type+"]")
		}
	}
	return c, reply
}

// Indent 让一段话从第二行起缩进。顶格的一行就一定是真的有人在说话，换行冒充不了。
func Indent(text string) string { return strings.ReplaceAll(text, "\n", "\n  ") }

// Read 把一条 QQ 消息读成文字和图，连同它引用的那条。
func (q *QQ) Read(ctx context.Context, m Message, people map[int64]Member) Content {
	left := 5
	c, reply := q.content(ctx, m, people, &left)
	if reply == "" {
		return c
	}
	quoted, err := q.lookup(ctx, m.Group, json.Number(reply))
	if err == nil && m.Group == 0 && quoted.User != m.User && quoted.User != m.Self {
		err = fmt.Errorf("引用不属于当前私聊")
	}
	if err != nil {
		log.Printf("引用的消息没取到: %v", err)
		c.Quote = "（引用了一条看不到的消息）"
		return c
	}
	c.QuotedID = quoted.ID
	quoted.Self = m.Self
	ref, _ := q.content(ctx, quoted, people, &left)
	if quoted.User == m.Self {
		ref.Name = "你"
		c.At = c.At || !c.Other
	}
	if quoted.User == m.User || quoted.User == m.Self {
		c.Quoted = ref.Direct
	}
	c.Quote = fmt.Sprintf("（引用%s：%s）", ref.Name, ref.Text)
	c.Images = append(ref.Images, c.Images...)
	return c
}

func (q *QQ) lookup(ctx context.Context, group int64, id json.Number) (Message, error) {
	var m Message
	if err := q.action(ctx, "get_msg", object{"message_id": id}, &m); err != nil {
		return m, err
	}
	if m.Group != group || strconv.FormatInt(m.ID, 10) != id.String() {
		return Message{}, fmt.Errorf("消息不在当前聊天")
	}
	return m, nil
}

// 旧图的网址会过期。只按本地记录的消息号取原件，不展开转发或引用链。
func (q *QQ) Picture(ctx context.Context, group, user, id int64) ([]byte, error) {
	m, err := q.lookup(ctx, group, json.Number(strconv.FormatInt(id, 10)))
	if err != nil {
		return nil, err
	}
	if m.User == user {
		for _, s := range slices.Backward(m.Segments) {
			if s.Type == "image" {
				b, err := Image(ctx, s.Data.URL)
				return b.Data, err
			}
		}
	}
	return nil, fmt.Errorf("原消息里没有这张图")
}

func Image(ctx context.Context, url string) (Block, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return Block{}, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return Block{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return Block{}, fmt.Errorf("图片: %s", resp.Status)
	}
	const maxImage = 8 << 20
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxImage+1))
	if len(data) > maxImage {
		return Block{}, errors.New("图片超过 8 MiB")
	}
	return Block{Type: "image", MIME: http.DetectContentType(data), Data: data}, err
}
