package capabilities

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
)

// 调用方只在 done 关闭后读 Status、Result 和开发现场。停止者可能持有 j.mu。
func (j *job) report() {
	r := j.run
	r.step.Store("正在保存结果")
	j.Status = "完成"
	if r.err != nil {
		j.Status = "失败"
	}
	var report *Report
	if errors.Is(r.err, context.Canceled) {
		j.Status, j.Result = "已停", ""
	} else if j.tool != nil {
		j.Result = j.tool.Text
		if r.err != nil {
			j.Result = "失败：" + r.err.Error()
			j.tool.Text = j.Result
		}
		report = &Report{ID: j.ID, Group: j.Group, Status: j.Status, Tool: j.tool}
	} else {
		report = j.receipt()
		j.Result = strings.Join(report.Nodes, "\n\n")
	}
	j.tool = nil
	if r.err != nil && report != nil {
		log.Printf("聊天 %d 的 %d 号活失败：%v", j.Group, j.ID, r.err)
	}
	j.archiveErr = j.save()
	if j.archiveErr != nil {
		log.Printf("%d 号活结单存档失败：%v", j.ID, j.archiveErr)
		j.Status = "存档失败"
		return
	}
	if report == nil || j.Core && !j.byOwner() && r.err != nil {
		return
	}
	if d := j.Dev; d != nil && r.err == nil && d.Commit != "" && d.Installed == d.Commit {
		report.InstalledTool = d.Tool
	}
	j.jobs.notify(report)
}

type Report struct {
	ID            int
	Group         int64
	Tool          *ToolResult
	Status        string
	Nodes         []string
	InstalledTool string
}

func (j *job) receipt() *Report {
	status, next := "完成了", "需要调整可以按原编号补充要求。"
	d := j.Dev
	words := strings.TrimSpace(strings.ReplaceAll(j.run.words, "[[split]]", "\n"))
	var parts []string
	switch {
	case j.run.err != nil:
		status = "没做成"
		parts = append(parts, "失败："+j.run.err.Error())
		if d != nil && d.Tree != "" && !d.Plan && !d.Hold {
			next = "请核对发布状态，确认后可按原编号续接安装。"
		}
	case j.candidate != nil:
		status, next = "试跑通过，待确认", "请在私聊单独发送下方的上线或放弃指令。"
		parts = j.candidate
	case j.Core:
		status, next = "方案已出", "确认后可按原编号开发，也可以补充要求。"
	case d != nil && d.Plan:
		status, next = "方案已出", "要开发请按原编号补充要求，取消只看方案。"
	case d != nil && d.Hold:
		status, next = "已验收，暂缓发布", "未提交、推送或安装。确认后可按原编号放行。"
	case d != nil:
		next = "已推送、安装并复验，下一条消息就能用。"
	}
	if d != nil {
		next = fmt.Sprintf("工具 %s（%s）。%s", d.Tool, d.Source, next)
		if d.Plan {
			parts = append(parts, words)
		} else if d.Summary != "" {
			parts = append(parts, d.Summary)
		}
		if d.Evidence != "" {
			parts = append(parts, "样例实跑\n"+d.Evidence)
		}
		if d.Review != "" {
			parts = append(parts, "审查与未验项\n"+d.Review)
		}
		if d.Commit != "" {
			detail := "验收提交 " + d.Commit
			if d.Pushed {
				detail += "（已推送）"
			}
			if d.Installed != "" {
				detail += "\n安装 " + d.Installed
			}
			if j.run.err == nil {
				detail += fmt.Sprintf("\ngit diff %s %s\n%s", d.Base, d.Commit, words)
			}
			parts = append(parts, detail)
		}
	} else if j.candidate == nil && words != "" {
		parts = append(parts, words)
	}
	report := &Report{ID: j.ID, Group: j.Group, Status: fmt.Sprintf("%d 号活%s", j.ID, status)}
	title := report.Status + "。" + next
	if j.Group != 0 {
		title = fmt.Sprintf("群 %d · %s", j.Group, title)
	}
	report.Nodes = append([]string{title}, parts...)
	return report
}
