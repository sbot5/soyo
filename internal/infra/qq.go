package infra

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

type QQ struct {
	requests[event]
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
	ID      int64 `json:"message_id"`
	Group   int64 `json:"group_id"`
	User    int64 `json:"user_id"`
	Self    int64 `json:"self_id"`
	Sender  Member
	Message []Segment
}

type Segment struct {
	Type string
	Data struct{ Text, QQ, ID, URL, Summary, Data string }
}

// 群聊等模型时，读桥的 goroutine 还要给别的聊天分发消息和发送回执。
type Inbox struct {
	Gone   sync.Map // 对方撤回的消息号
	Ready  chan struct{}
	mu     sync.Mutex
	queue  []Message
	closed bool
}

func (in *Inbox) Close() {
	in.mu.Lock()
	defer in.mu.Unlock()
	in.closed = true
	close(in.Ready)
}

func (in *Inbox) Text(user int64, name, text string) {
	m := Message{User: user, Message: []Segment{{Type: "text"}}}
	m.Sender.Nickname = name
	m.Message[0].Data.Text = text
	in.Push(m)
}

func (in *Inbox) Push(m Message) {
	in.mu.Lock()
	defer in.mu.Unlock()
	if in.closed {
		return
	}
	in.queue = append(in.queue, m)
	if len(in.queue) == 1 {
		in.Ready <- struct{}{}
	}
}

func (in *Inbox) Has(user int64) bool {
	in.mu.Lock()
	defer in.mu.Unlock()
	return slices.ContainsFunc(in.queue, func(m Message) bool { return m.User == user })
}

func (in *Inbox) Take() []Message {
	in.mu.Lock()
	defer in.mu.Unlock()
	batch := in.queue
	in.queue = nil
	return batch
}

type event struct {
	Message
	Notice          string `json:"notice_type"`
	Post            string `json:"post_type"`
	Kind            string `json:"message_type"`
	Echo            int64
	Status, Wording string
	Data            json.RawMessage
}

func Connect(url, token string) (*QQ, error) {
	conn, _, err := websocket.Dial(context.Background(), url, &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + token}}})
	if err != nil {
		return nil, err
	}
	conn.SetReadLimit(8 << 20)
	q := &QQ{conn: conn}
	q.closed = make(chan struct{})
	return q, nil
}

func (q *QQ) Listen(owner int64, in map[int64]*Inbox) error {
	defer close(q.closed)
	defer q.conn.CloseNow()
	for {
		_, data, err := q.conn.Read(context.Background())
		if err != nil {
			return err
		}
		var e event
		if err = json.Unmarshal(data, &e); err != nil {
			log.Print(err)
			continue
		}
		if e.Echo != 0 {
			q.answer(e.Echo, e)
			continue
		}
		if ch := in[e.Group]; ch != nil && e.ID != 0 && (e.Notice == "group_recall" || e.Notice == "friend_recall") {
			ch.Gone.Store(e.ID, true)
		}
		if e.Post != "message" || e.User == e.Self || e.User == 0 || e.Self == 0 {
			continue
		}
		if e.Group == 0 && (e.Kind != "private" || e.User != owner) {
			continue
		}
		if e.Group != 0 && e.Kind != "group" {
			continue
		}
		if ch := in[e.Group]; ch != nil {
			ch.Push(e.Message)
		}
	}
}

func (q *QQ) action(ctx context.Context, name string, params object, out any) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	e, err := q.call(ctx, func(id int64) error {
		return wsjson.Write(ctx, q.conn, object{"action": name, "params": params, "echo": id})
	})
	if err != nil {
		return err
	}
	if e.Status != "ok" {
		return fmt.Errorf("%s: %s %s", name, e.Status, e.Wording)
	}
	return json.Unmarshal(e.Data, out)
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

func (q *QQ) Typing(ctx context.Context, owner int64) error {
	return wsjson.Write(ctx, q.conn, object{"action": "set_input_status", "params": object{"user_id": owner, "event_type": 1}})
}

// Part 是要发出去的一段。
type Part struct {
	Type string `json:"type"`
	Data object `json:"data"`
}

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

func (q *QQ) Send(ctx context.Context, group, owner int64, text string, parts ...Part) error {
	if q == nil {
		_, err := fmt.Println(text)
		return err
	}
	if group == 0 {
		return q.deliver(ctx, "send_private_msg", object{"user_id": owner, "message": parts})
	}
	return q.deliver(ctx, "send_group_msg", object{"group_id": group, "message": parts})
}

// Fold 把几段长话折成一张聊天记录发到群里。
func (q *QQ) Fold(ctx context.Context, group, self int64, name string, texts []string) error {
	var nodes []Part
	for _, text := range texts {
		nodes = append(nodes, Part{"node", object{"user_id": self, "nickname": name, "content": []Part{Text(text)}}})
	}
	return q.deliver(ctx, "send_group_forward_msg", object{"group_id": group, "messages": nodes})
}

func (q *QQ) deliver(ctx context.Context, method string, params object) error {
	var ack Message
	err := q.action(ctx, method, params, &ack)
	if err == nil && ack.ID == 0 {
		return fmt.Errorf("发送回执缺少 message_id")
	}
	return err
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
	Name, Text string
	Quote      string // 引用的那条，不算他这次说的
	Images     []string
	At         bool // @ 了她，或者回复她
}

var labels = map[string]string{"video": "[视频]", "file": "[文件]"}

// 一份聊天记录最多念这么多条。
const foldLimit = 50

// content 把一条消息读成文字和图。转发和语音要再问桥，转发里还能套转发，left 是还能打开几份。
func (q *QQ) content(ctx context.Context, m Message, people map[int64]Member, left *int) (c Content, reply string) {
	m.Sender.ID = m.User
	c.Name = m.Sender.Name()
	for _, s := range m.Message {
		switch s.Type {
		case "text":
			c.Text += s.Data.Text
		case "at":
			name := s.Data.QQ
			if id, err := strconv.ParseInt(name, 10, 64); err != nil {
				name = "全体成员"
			} else if id == m.Self {
				name, c.At = "你", true
			} else if p, ok := people[id]; ok {
				name = p.Name()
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
	var quoted Message
	if err := q.action(ctx, "get_msg", object{"message_id": json.Number(reply)}, &quoted); err != nil || quoted.Group != m.Group {
		log.Printf("引用的消息没取到: %v", err)
		c.Quote = "（引用了一条看不到的消息）"
		return c
	}
	quoted.Self = m.Self
	ref, _ := q.content(ctx, quoted, people, &left)
	if quoted.User == m.Self {
		ref.Name = "你"
		c.At = true
	}
	c.Quote = fmt.Sprintf("（引用%s：%s）", ref.Name, ref.Text)
	c.Images = append(ref.Images, c.Images...)
	return c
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
	data, err := io.ReadAll(resp.Body)
	return Block{Type: "image", MIME: http.DetectContentType(data), Data: data}, err
}
