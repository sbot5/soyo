package memory

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
)

// 账号只用来认人。模型按消息号选来源，名片只拿来称呼。
func (l Line) Speaker() string {
	return fmt.Sprintf("%x", sha256.Sum256(fmt.Appendf(nil, "%d/%d", l.Group, l.User)))[:8]
}

type Card struct {
	User        int64
	Title, Kind string
	Sources     []int64
	Noticed     int64  `json:",omitempty"`
	Invite      int64  `json:",omitempty"`
	Tool        string `json:",omitempty"`
	Text        string `json:"-"`
}

type Book struct {
	PublicRevision int64 `json:",omitempty"` // 只在私聊来源从公共笔记中移除时更新。
	Hidden         map[int64]bool
	Withdrawn      map[int64]bool `json:",omitempty"`
	Quiet          map[int64]bool
	Cards          []Card `json:"-"`
}

func (b Book) Hides(l Line) bool {
	return b.Hidden[l.ID] || b.Hidden[l.Reply] || slices.ContainsFunc(l.Sources, func(id int64) bool { return b.Hidden[id] })
}

func (b Book) Recalled(l Line) bool {
	return (Book{Hidden: b.Withdrawn}).Hides(l)
}

// 只有同群的主会话、分流和夜间整理共享这一份。快照发布后不再修改。
type Room struct {
	mu   sync.Mutex
	file string
	book Book
}

func OpenRoom(home string, group int64) (*Room, error) {
	r := &Room{file: filepath.Join(home, "memory", fmt.Sprint(group), "people", "notes.md")}
	r.book.Hidden, r.book.Quiet = map[int64]bool{}, map[int64]bool{}
	data, err := os.ReadFile(r.file)
	if os.IsNotExist(err) {
		return r, nil
	}
	if err != nil {
		return nil, err
	}
	// 每段上方的 Markdown 注释保留出处，正文是一行可编辑的短记。
	for i, part := range bytes.Split(data, []byte("\n\n")) {
		head, body, _ := bytes.Cut(part, []byte("\n"))
		meta := bytes.TrimSuffix(bytes.TrimPrefix(head, []byte("<!--")), []byte("-->"))
		if i == 0 {
			if err := json.Unmarshal(meta, &r.book); err != nil {
				return nil, err
			}
			continue
		}
		var c Card
		if err := json.Unmarshal(meta, &c); err != nil {
			return nil, err
		}
		if len(c.Sources) == 0 || c.User <= 0 {
			return nil, fmt.Errorf("群内记录缺少本人出处")
		}
		c.Text = strings.TrimSpace(strings.TrimPrefix(string(body), "- "))
		r.book.Cards = append(r.book.Cards, c)
	}
	return r, nil
}

func (r *Room) View() Book {
	if r == nil {
		return Book{}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.book
}

func (r *Room) edit(change func(*Book) error) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	b := Book{PublicRevision: r.book.PublicRevision, Hidden: maps.Clone(r.book.Hidden), Withdrawn: maps.Clone(r.book.Withdrawn), Quiet: maps.Clone(r.book.Quiet), Cards: slices.Clone(r.book.Cards)}
	if err := change(&b); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(r.file), 0700); err != nil {
		return err
	}
	var out bytes.Buffer
	head, err := json.Marshal(b)
	if err != nil {
		return err
	}
	fmt.Fprintf(&out, "<!--%s-->\n# 本群的相处记录\n", head)
	for _, c := range b.Cards {
		meta, err := json.Marshal(c)
		if err != nil {
			return err
		}
		fmt.Fprintf(&out, "\n<!--%s-->\n- %s\n", meta, c.Text)
	}
	if err := os.WriteFile(r.file+".tmp", out.Bytes(), 0600); err != nil {
		return err
	}
	if err := os.Rename(r.file+".tmp", r.file); err != nil {
		return err
	}
	r.book = b
	return nil
}

// 退群或禁言时结束约定。重新入群或解除禁言不会补发。
func (r *Room) Stop(user int64) error {
	if !slices.ContainsFunc(r.View().Cards, func(c Card) bool {
		return c.Invite != 0 && (user == 0 || user == c.User)
	}) {
		return nil
	}
	return r.edit(func(b *Book) error {
		b.stop(user)
		return nil
	})
}

func (b *Book) stop(user int64) {
	for i, c := range b.Cards {
		if user == 0 || c.User == user {
			b.Cards[i].Invite = 0
		}
	}
}

// 选择回访时用的是旧快照。只有原约定仍在，才允许发送一次。
func (r *Room) ConsumeInvite(x Card) (bool, error) {
	var send bool
	err := r.edit(func(b *Book) error {
		for i, v := range b.Cards {
			if v.User == x.User && v.Title == x.Title && v.Invite == x.Invite {
				b.Cards[i].Invite, b.Cards[i].Kind = 0, "done"
				send = !b.Quiet[x.User]
				break
			}
		}
		return nil
	})
	return send, err
}

func (r *Room) Withdraw(id int64) error {
	if r.View().Withdrawn[id] {
		return nil
	}
	return r.edit(func(b *Book) error {
		if b.Withdrawn == nil {
			b.Withdrawn = map[int64]bool{}
		}
		b.Withdrawn[id] = true
		b.Hidden[id] = true
		b.prune()
		return nil
	})
}

// 一本记录可以修订多次。撤回旧依据只影响旧版本，不让它以后继续污染新回复。
func (b *Book) prune() {
	b.Cards = slices.DeleteFunc(b.Cards, func(x Card) bool { return b.Hidden[x.Sources[len(x.Sources)-1]] })
	for i, c := range b.Cards {
		if b.Hidden[c.Invite] {
			b.Cards[i].Invite = 0
		}
		gone := func(id int64) bool { return b.Hidden[id] }
		if slices.ContainsFunc(c.Sources, gone) {
			b.Cards[i].Sources = slices.DeleteFunc(slices.Clone(c.Sources), gone)
		}
	}
}
