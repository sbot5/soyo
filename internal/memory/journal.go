package memory

import (
	"bufio"
	"encoding/json"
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
	Images      []string `json:"-"` // 图的网址很快失效，不落盘
}

func (l Line) Append(dir string) error {
	f, err := os.OpenFile(filepath.Join(dir, l.Time.Format("2006-01-02")+".jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	return json.NewEncoder(f).Encode(l)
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
		if l.Time.Before(since) {
			continue
		}
		lines := append(history[l.Group], l)
		history[l.Group] = lines[max(0, len(lines)-limit):]
	}
	return s.Err()
}
