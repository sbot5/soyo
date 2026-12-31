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
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

type QQ struct {
	requests[event]
	conn *websocket.Conn
}

type Message struct {
	ID      int64 `json:"message_id"`
	Group   int64 `json:"group_id"`
	User    int64 `json:"user_id"`
	Self    int64 `json:"self_id"`
	Sender  struct{ Nickname, Card string }
	Message []Segment
}

type Segment struct {
	Type string
	Data struct{ Text, QQ, ID, URL, Summary, Data string }
}

// 群聊等模型时，读桥的 goroutine 还要给别的聊天分发消息和发送回执。
type Inbox struct {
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
	Post   string `json:"post_type"`
	Kind   string `json:"message_type"`
	Echo   int64
	Status string
	Data   Message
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

func (q *QQ) action(ctx context.Context, name string, params object) (Message, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	e, err := q.call(ctx, func(id int64) error {
		return wsjson.Write(ctx, q.conn, object{"action": name, "params": params, "echo": id})
	})
	if err != nil {
		return Message{}, err
	}
	if e.Status != "ok" {
		return Message{}, fmt.Errorf("%s: %s", name, e.Status)
	}
	return e.Data, nil
}

func (q *QQ) Typing(ctx context.Context, owner int64) error {
	return wsjson.Write(ctx, q.conn, object{"action": "set_input_status", "params": object{"user_id": owner, "event_type": 1}})
}

func (q *QQ) Send(ctx context.Context, group, owner int64, text, kind string, data []byte) error {
	if q == nil {
		_, err := fmt.Println(text)
		return err
	}
	params := object{"message": text, "auto_escape": true}
	if kind != "" {
		payload := object{"file": "base64://" + base64.StdEncoding.EncodeToString(data)}
		if kind == "sticker" {
			kind, payload["sub_type"], payload["summary"] = "image", 1, "[动画表情]"
		}
		params["message"] = []object{{"type": kind, "data": payload}}
	}
	method := "send_private_msg"
	if group == 0 {
		params["user_id"] = owner
	} else {
		method = "send_group_msg"
		params["group_id"] = group
	}
	ack, err := q.action(ctx, method, params)
	if err == nil && ack.ID == 0 {
		return fmt.Errorf("发送回执缺少 message_id")
	}
	return err
}

type Content struct {
	Name, Text string
	Quote      string // 引用的那条，不算他这次说的
	Images     []string
	At         bool // @ 了她，或者回复她
}

var labels = map[string]string{
	"face": "[表情]", "record": "[语音]", "video": "[视频]", "file": "[文件]", "forward": "[聊天记录]",
}

func (m Message) content() (c Content, reply string) {
	c.Name = cmp.Or(m.Sender.Card, m.Sender.Nickname, strconv.FormatInt(m.User, 10))
	for _, s := range m.Message {
		switch s.Type {
		case "text":
			c.Text += s.Data.Text
		case "at":
			if s.Data.QQ == strconv.FormatInt(m.Self, 10) {
				c.At = true
				c.Text += "@你 "
			} else {
				c.Text += "@" + s.Data.QQ + " "
			}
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
		default:
			c.Text += cmp.Or(labels[s.Type], "["+s.Type+"]")
		}
	}
	return c, reply
}

// Read 把一条 QQ 消息读成文字和图，连同它引用的那条。
func (q *QQ) Read(ctx context.Context, m Message) Content {
	c, reply := m.content()
	if reply == "" {
		return c
	}
	quoted, err := q.action(ctx, "get_msg", object{"message_id": json.Number(reply)})
	if err != nil || quoted.Group != m.Group {
		log.Printf("引用的消息没取到: %v", err)
		c.Quote = "（引用了一条看不到的消息）"
		return c
	}
	ref, _ := quoted.content()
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
