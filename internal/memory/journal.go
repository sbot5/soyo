package memory

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

type Line struct {
	Time        time.Time
	Group, User int64
	Name, Text  string
	Called      bool     `json:",omitempty"` // 是对她说的
	Status      string   `json:",omitempty"`
	ID          int64    `json:",omitempty"` // QQ 的消息号，对方撤回时靠它找
	Images      []string `json:"-"`          // 图的网址很快失效，不落盘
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

// Recent 取每个聊天最近 limit 条，只翻最近七个有记录的日子。
func Recent(dir string, limit int, since time.Time) (map[int64][]Line, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*.jsonl"))
	if err != nil {
		return nil, err
	}
	history := map[int64][]Line{}
	for _, file := range files[max(0, len(files)-7):] {
		if err := read(file, history, limit, since); err != nil {
			return nil, err
		}
	}
	return history, nil
}

func read(file string, history map[int64][]Line, limit int, since time.Time) error {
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
		lines := append(history[l.Group], l)
		history[l.Group] = lines[max(0, len(lines)-limit):]
	}
	return s.Err()
}
