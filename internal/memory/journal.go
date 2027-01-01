package memory

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"
)

type Line struct {
	Time        time.Time
	Group, User int64
	Name, Text  string
	Called      bool     `json:",omitempty"` // 是对她说的
	Status      string   `json:",omitempty"`
	ID          int64    `json:",omitempty"` // QQ 的消息号，对方撤回时靠它找
	ImageFor    int64    `json:",omitempty"` // 直接附图的人，或这张绘图的请求人。原图不落盘
	Reply       int64    `json:",omitempty"`
	Sources     []int64  `json:",omitempty"`
	Indirect    bool     `json:",omitempty"`
	Images      []string `json:"-"` // 图的网址很快失效，不落盘
}

func (l Line) file(dir string) string {
	return filepath.Join(dir, l.Time.Format("2006-01-02")+".jsonl")
}

func (l Line) Append(dir string) error {
	f, err := os.OpenFile(l.file(dir), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	return json.NewEncoder(f).Encode(l)
}

// Erase 抹掉这一行。别的聊天正在往后追加，所以只在原处盖成空的，不重写文件。
func (l Line) Erase(dir string) error {
	line, err := json.Marshal(l)
	if err != nil {
		return err
	}
	all, err := os.ReadFile(l.file(dir))
	if err != nil {
		return err
	}
	at := bytes.Index(all, line)
	if at < 0 {
		return fmt.Errorf("记录里找不到消息 %d", l.ID)
	}
	f, err := os.OpenFile(l.file(dir), os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.WriteAt(append([]byte("{}"), bytes.Repeat([]byte(" "), len(line)-2)...), int64(at))
	return err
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

// 聊天里只认请求人自己的直接附图和给他画的图。
func (h History) Drawings(user int64) (original, result Line) {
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
