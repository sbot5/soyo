package infra

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

func (g *Agents) backupHome() string { return filepath.Join(g.Home, "agy-backup") }

// Route 每轮重新看主号是否恢复。刚报过额度的进程即使没有恢复时间，本轮也不再用。
func (g *Agents) Route(ctx context.Context, model string, access Profile, codex string, spent *ACP) (*ACP, string, error) {
	backup := false
	now := time.Now().UnixNano()
	if vendor(model) == "agy" && (spent != nil || now < g.primary.Load()) {
		if (spent == nil || !spent.Backup) && now >= g.backup.Load() {
			ok, err := g.available(ctx)
			if err != nil {
				return nil, "", err
			}
			backup = ok
		}
		if !backup {
			if vendor(codex) != "codex" {
				return nil, "", errors.New("AGY 主号额度耗尽，备用号已达上限")
			}
			model = codex
		}
	}
	a, err := g.get(model, access, backup)
	return a, model, err
}

// agy usage --json 把账号额度放在制表符分隔的 response 里，usage 字段只是 token 计数。
func (g *Agents) available(ctx context.Context) (bool, error) {
	cmd := exec.CommandContext(ctx, "agy", "usage", "--json")
	cmd.Env = append(os.Environ(), "HOME="+g.backupHome())
	data, err := cmd.Output()
	if err != nil {
		return false, fmt.Errorf("查询 AGY 备用号额度：%w", err)
	}
	var result struct{ Status, Response string }
	if err := json.Unmarshal(data, &result); err != nil {
		return false, err
	}
	if result.Status != "SUCCESS" {
		return false, errors.New("AGY 备用号额度查询失败")
	}
	weekly := false
	for line := range strings.Lines(result.Response) {
		row := strings.Split(strings.TrimSpace(line), "\t")
		if len(row) < 3 || row[0] != "Gemini Models" {
			continue
		}
		raw, percent := strings.CutSuffix(row[2], "%")
		left, err := strconv.Atoi(raw)
		if err != nil || !percent || left < 0 || left > 100 {
			return false, errors.New("AGY 备用号额度百分比无效")
		}
		week := row[1] == "Weekly Limit Remaining"
		weekly = weekly || week
		if (week && left < 50) || (row[1] == "Five Hour Limit Remaining" && left == 0) {
			// 等到这项额度重置再查，转到 Codex 后就不必每轮等 AGY。
			if len(row) >= 4 {
				reset, err := time.Parse(time.RFC3339, row[3])
				if err != nil {
					return false, fmt.Errorf("AGY 备用号额度恢复时间：%w", err)
				}
				g.backup.Store(reset.UnixNano())
			}
			return false, nil
		}
	}
	if !weekly {
		return false, errors.New("查不到 AGY 备用号的周额度")
	}
	return true, nil
}

var (
	quota   = regexp.MustCompile(`(?i)quota|hit your .*limit`)
	resetIn = regexp.MustCompile(`Resets in (\w+)`)
	resetAt = regexp.MustCompile(`(?:resets|try again at) ([^.({]+)`)
)

// SwitchAGY 只在额度耗尽且没动过工具时允许换号重开。
type SwitchAGY struct{ error }

func (s SwitchAGY) Unwrap() error { return s.error }

// spent 把额度用完的英文提示换成一句中文，原话只进日志。别的错照旧。
func (a *ACP) spent(err error, acted bool) error {
	raw := err.Error()
	if !quota.MatchString(raw) {
		return err
	}
	log.Print(raw)
	until := time.Unix(0, 0)
	text := "额度用完了"
	if m := resetIn.FindStringSubmatch(raw); m != nil {
		if d, err := time.ParseDuration(m[1]); err == nil {
			until = time.Now().Add(d)
			text += until.Format("，1月2日 15:04 恢复")
		}
	} else if m := resetAt.FindStringSubmatch(raw); m != nil {
		text += "，" + strings.TrimSpace(m[1]) + " 恢复"
	}
	if a.vendor != "agy" {
		return errors.New(text)
	}
	g := a.agents
	if _, err := os.Stat(g.backupHome()); os.IsNotExist(err) {
		return errors.New(text)
	} else if err != nil {
		return err
	}
	if a.Backup {
		g.backup.Store(until.UnixNano())
		text = "AGY 备用号" + text
	} else {
		g.primary.Store(until.UnixNano())
		text = "AGY 主号" + text
	}
	if !acted {
		return SwitchAGY{errors.New(text)}
	}
	return errors.New(text)
}
