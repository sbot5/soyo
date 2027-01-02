package memory

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"time"
)

type Line struct {
	Time        time.Time
	Group, User int64
	Name, Text  string
	Called      bool     `json:",omitempty"` // 是对她说的
	Status      string   `json:",omitempty"`
	ID          int64    `json:",omitempty"` // QQ 的消息号，对方撤回时靠它找
	ImageFor    int64    `json:",omitempty"` // 直接附图的人，或这张返回图片的请求人。原图不落盘
	QuoteLen    int      `json:",omitempty"`
	Reply       int64    `json:",omitempty"`
	Sources     []int64  `json:",omitempty"`
	Indirect    bool     `json:",omitempty"`
	Images      []string `json:"-"` // 图的网址很快失效，不落盘
}

func (l Line) file(dir string) string {
	return filepath.Join(dir, l.Time.Format("2006-01-02")+".jsonl")
}

// 日志按天混写各聊天。覆盖时和追加、检索互斥，保留其他记录的偏移与文件身份。
var journal sync.RWMutex

func (n Notes) Append(l Line) error {
	journal.Lock()
	defer journal.Unlock()
	if n.Room.View().Recalled(l) {
		return nil
	}
	f, err := os.OpenFile(l.file(filepath.Join(n.Home, "journal")), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	return json.NewEncoder(f).Encode(l)
}

// Erase 不依赖近期窗口、日期或重新编码后的字节顺序。引用正文与回复分开处理。
func (n Notes) Erase(id int64) error {
	journal.Lock()
	defer journal.Unlock()
	files, err := filepath.Glob(filepath.Join(n.Home, "journal", "*.jsonl"))
	if err != nil {
		return err
	}
	for _, path := range files {
		if e := erase(path, n.Group, id); e != nil {
			err = errors.Join(err, e)
		}
	}
	if n.Group == 0 {
		err = errors.Join(err, n.removeSource(id))
	}
	return err
}

func erase(path string, group, id int64) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	reader := bufio.NewReader(f)
	var at int64
	needle := strconv.AppendInt(nil, id, 10)
	for {
		row, e := reader.ReadBytes('\n')
		if e != nil && e != io.EOF {
			return e
		}
		if len(row) == 0 {
			return err
		}
		if !bytes.Contains(row, needle) {
			at += int64(len(row))
			continue
		}
		raw := bytes.TrimSuffix(row, []byte("\n"))
		var l Line
		if u := json.Unmarshal(raw, &l); u != nil {
			err = errors.Join(err, u)
		} else if l.Group == group && (l.ID == id || l.Reply == id || (l.User <= 0 || l.QuoteLen > 0) && slices.Contains(l.Sources, id)) {
			clean := []byte("{}")
			if l.ID != id && l.User > 0 && l.QuoteLen > 0 {
				text := []rune(l.Text)
				l.Text = string(text[min(l.QuoteLen, len(text)):])
				l.Reply, l.QuoteLen, l.Indirect = 0, 0, true
				l.Sources = nil
				clean, e = json.Marshal(l)
				if e != nil {
					return e
				}
			}
			if len(clean) > len(raw) {
				return io.ErrShortBuffer
			}
			copy(raw, clean)
			for i := len(clean); i < len(raw); i++ {
				raw[i] = ' '
			}
			if _, e = f.WriteAt(raw, at); e != nil {
				return e
			}
		}
		at += int64(len(row))
	}
}

const referenceAge = 3 * time.Hour

func (l Line) Available() bool { return l.ID != 0 && time.Since(l.Time) <= referenceAge }

type History struct {
	Lines, Older []Line
}

// 超出原文窗口时，只为每人保留最近的原图和成图记录，不留链接。
func (h *History) Add(l Line, limit int) {
	h.Lines = append(h.Lines, l)
	if len(h.Lines) <= limit {
		return
	}
	old := h.Lines[0]
	h.Lines = h.Lines[1:]
	if old.ImageFor == 0 || !old.Available() {
		return
	}
	h.Older = slices.DeleteFunc(h.Older, func(x Line) bool {
		return time.Since(x.Time) > referenceAge || x.ImageFor == old.ImageFor && x.User == old.User
	})
	old.Images = nil
	h.Older = append(h.Older, old)
}

// 聊天里只认请求人自己的直接附图和给他返回的图。
func (h History) References(user int64) (original, result Line) {
	for _, rows := range [][]Line{h.Older, h.Lines} {
		for _, l := range rows {
			if l.ImageFor != user || !l.Available() {
				continue
			}
			if l.User == 0 {
				result = l
			} else {
				original = l
			}
		}
	}
	return
}

// Recent 取每个聊天最近 limit 条，只翻最近七个有记录的日子。
func Recent(dir string, limit int, since time.Time) (map[int64]History, error) {
	journal.RLock()
	defer journal.RUnlock()
	files, err := filepath.Glob(filepath.Join(dir, "*.jsonl"))
	if err != nil {
		return nil, err
	}
	history := map[int64]History{}
	for _, file := range files[max(0, len(files)-7):] {
		if err := read(file, history, limit, since); err != nil {
			return nil, err
		}
	}
	return history, nil
}

func read(file string, history map[int64]History, limit int, since time.Time) error {
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	s := bufio.NewScanner(f)
	s.Buffer(nil, 8<<20)
	for s.Scan() {
		var l Line
		if err := json.Unmarshal(s.Bytes(), &l); err != nil {
			return err
		}
		if l.Time.IsZero() || l.Time.Before(since) {
			continue
		}
		h := history[l.Group]
		h.Add(l, limit)
		history[l.Group] = h
	}
	return s.Err()
}
