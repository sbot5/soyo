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
	Called      bool   `json:",omitempty"` // 是对她说的
	Status      string `json:",omitempty"`
}

func (l Line) Append(dir string) error {
	f, err := os.OpenFile(filepath.Join(dir, l.Time.Format("2006-01-02")+".jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	return json.NewEncoder(f).Encode(l)
}

// Recent 取每个聊天最近 30 条，只翻最近七个有记录的日子。
func Recent(dir string) (map[int64][]Line, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*.jsonl"))
	if err != nil {
		return nil, err
	}
	history := map[int64][]Line{}
	for _, file := range files[max(0, len(files)-7):] {
		if err := read(file, history); err != nil {
			return nil, err
		}
	}
	return history, nil
}

func read(file string, history map[int64][]Line) error {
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
		lines := append(history[l.Group], l)
		history[l.Group] = lines[max(0, len(lines)-30):]
	}
	return s.Err()
}
