package memory

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

type Notes struct {
	Home  string
	Group int64
	Room  *Room
	Seen  map[int64]int64
	Used  map[int64]bool
}

// 复述旧事时记下来源，以后忘记原话也能过滤这次复述。
func (n Notes) Cite(ids ...int64) {
	if n.Used != nil {
		for _, id := range ids {
			if id != 0 {
				n.Used[id] = true
			}
		}
	}
}

func (n Notes) scope() string {
	if n.Group == 0 {
		return "owner"
	}
	return strconv.FormatInt(n.Group, 10)
}

func ValidName(s string) bool {
	return filepath.IsLocal(s) && filepath.Base(s) == s && !strings.ContainsAny(s, "\r\n")
}

// 旧的群词条没有作者。不能凭一个标题替其他人删，也不能说已经忘干净。
func (n Notes) unattributed(title string) (bool, error) {
	_, err := os.Stat(filepath.Join(n.Home, "memory", n.scope(), title+".md"))
	if os.IsNotExist(err) {
		return false, nil
	}
	return err == nil, err
}

type Entry struct {
	Title, Summary, Note string
	Public               bool
}

// 私聊笔记保留可核对的来源，旧的无来源段落仍由本人维护。
const marker = " <!--qq:"

func unmark(line string) (string, []int64) {
	i := strings.LastIndex(line, marker)
	var ids []int64
	if i < 0 || !strings.HasSuffix(line, "-->") || json.Unmarshal([]byte(line[i+len(marker):len(line)-3]), &ids) != nil {
		return line, nil
	}
	return line[:i], ids
}

func (n Notes) removeSource(id int64) error {
	for _, scope := range []string{"owner", "public"} {
		paths, err := filepath.Glob(filepath.Join(n.Home, "memory", scope, "*.md"))
		if err != nil {
			return err
		}
		for _, path := range paths {
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			lines := strings.Split(string(data), "\n")
			left := slices.DeleteFunc(lines, func(line string) bool {
				_, ids := unmark(line)
				return slices.Contains(ids, id)
			})
			if len(left) != len(lines) {
				if scope == "public" && n.Room.View().PublicRevision != id {
					if err = n.Room.edit(func(b *Book) error { b.PublicRevision = id; return nil }); err != nil {
						return err
					}
				}
				if err = os.WriteFile(path, []byte(strings.Join(left, "\n")), 0600); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (n Notes) Remember(a Entry) error {
	journal.Lock()
	defer journal.Unlock()
	suffix := ""
	if len(n.Used) > 0 {
		sources := slices.Sorted(maps.Keys(n.Used))
		if n.Room.View().Hides(Line{Sources: sources}) {
			return fmt.Errorf("消息已撤回")
		}
		data, _ := json.Marshal(sources)
		suffix = marker + string(data) + "-->"
	}
	scope := n.scope()
	if n.Group == 0 && a.Public {
		scope = "public"
	}
	return a.write(filepath.Join(n.Home, "memory", scope), "", suffix)
}

// 自己的笔记永远留在原处。只有本次明确公开的标题和首行可以带进聊天。
const shared = "<!--public-->"

// 退版后的私聊会搜 memory/*/*.md。经历再放一层，避免旧版读到私人正文。
const selfTopics = "memory/self/topics"

func (a Entry) RememberSelf(home string) error {
	journal.Lock()
	defer journal.Unlock()
	prefix := "<!--private-->"
	if a.Public {
		prefix = shared
	}
	return a.write(filepath.Join(home, selfTopics), prefix, "")
}

func (a Entry) write(dir, prefix, suffix string) error {
	if !ValidName(a.Title) || strings.ContainsAny(a.Summary, "\r\n") || strings.TrimSpace(a.Summary) == "" {
		return fmt.Errorf("标题不能带路径，概括只写一行")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	path := filepath.Join(dir, a.Title+".md")
	data, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	_, body, _ := strings.Cut(string(data), "\n")
	if a.Note != "" {
		body = strings.TrimRight(body, "\n") + "\n" + time.Now().Format("2006-01-02") + " " + strings.ReplaceAll(a.Note, "\n", suffix+"\n") + suffix + "\n"
	}
	return os.WriteFile(path, []byte(prefix+a.Summary+suffix+"\n"+body), 0600)
}

// Experiences 不接触 journal。平时只带最近五条现状，主动回忆时再查细节。
func Experiences(home, query string, own bool) (string, error) {
	journal.RLock()
	defer journal.RUnlock()
	dir, err := os.Open(filepath.Join(home, selfTopics))
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	defer dir.Close()
	entries, err := dir.Readdir(-1)
	if err != nil {
		return "", err
	}
	slices.SortFunc(entries, func(a, b os.FileInfo) int { return b.ModTime().Compare(a.ModTime()) })
	var matches []string
	words := strings.Fields(strings.ToLower(query))
	for _, info := range entries {
		if !info.Mode().IsRegular() || filepath.Ext(info.Name()) != ".md" {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir.Name(), info.Name()))
		if err != nil {
			return "", err
		}
		summary, body, _ := strings.Cut(string(data), "\n")
		summary, public := strings.CutPrefix(summary, shared)
		if !own && !public {
			continue
		}
		text := strings.TrimSuffix(info.Name(), ".md") + "：" + strings.TrimPrefix(summary, "<!--private-->")
		if own && len(words) > 0 {
			text += "\n" + body
		}
		lower := strings.ToLower(text)
		if len(words) > 0 && !slices.ContainsFunc(words, func(w string) bool { return strings.Contains(lower, w) }) {
			continue
		}
		matches = append(matches, text+"\n")
		if len(matches) == 5 {
			break
		}
	}
	return strings.Join(matches, ""), nil
}

type note struct {
	Scope, Title, Text string
	Sources            []int64 `json:",omitempty"`
}

func (n Notes) entries(all bool) ([]note, error) {
	journal.RLock()
	defer journal.RUnlock()
	scopes := []string{"public", n.scope()}
	if all && n.Group == 0 {
		scopes = []string{"*"}
	}
	var notes []note
	for _, scope := range scopes {
		files, err := filepath.Glob(filepath.Join(n.Home, "memory", scope, "*.md"))
		if err != nil {
			return nil, err
		}
		for _, path := range files {
			data, err := os.ReadFile(path)
			if err != nil {
				return nil, err
			}
			lines := strings.Split(string(data), "\n")
			for i, line := range lines {
				plain, ids := unmark(line)
				if n.Group == 0 && n.Room.View().Recalled(Line{Sources: ids}) {
					plain = ""
				}
				lines[i] = plain
			}
			if text := strings.TrimSpace(strings.Join(lines, "\n")); text != "" {
				notes = append(notes, note{filepath.Base(filepath.Dir(path)), strings.TrimSuffix(filepath.Base(path), ".md"), text, nil})
			}
		}
	}
	add := func(group int64, b Book) {
		for _, c := range b.Cards {
			if c.Kind == "lore" || all && c.public() {
				text := c.Text
				if all {
					text = fmt.Sprintf("%s（本群 %s，出处 #%d）", text, Line{Group: group, User: c.User}.Speaker(), c.Sources[len(c.Sources)-1])
				}
				notes = append(notes, note{fmt.Sprint(group), c.Title, text, c.Sources})
			}
		}
	}
	if all && n.Group == 0 {
		paths, err := filepath.Glob(filepath.Join(n.Home, "memory", "*", "people", "notes.md"))
		if err != nil {
			return nil, err
		}
		for _, path := range paths {
			group, err := strconv.ParseInt(filepath.Base(filepath.Dir(filepath.Dir(path))), 10, 64)
			if err != nil {
				return nil, err
			}
			room, err := OpenRoom(n.Home, group)
			if err != nil {
				return nil, err
			}
			add(group, room.View())
		}
	} else {
		add(n.Group, n.Room.View())
	}
	return notes, nil
}

func (n Notes) Index() (string, error) {
	notes, err := n.entries(false)
	if err != nil || len(notes) == 0 {
		return "", err
	}
	var b strings.Builder
	b.WriteString("这些是你记得的，细节用 recall 查：\n")
	for _, e := range notes {
		if e.Scope == n.scope() {
			n.Cite(e.Sources...)
		}
		summary, _, _ := strings.Cut(e.Text, "\n")
		fmt.Fprintf(&b, "%s：%s\n", e.Title, summary)
	}
	return b.String(), nil
}

func (n Notes) Recall(ctx context.Context, query string) (string, error) {
	words := strings.Fields(query)
	var source int64
	if number, ok := strings.CutPrefix(query, "#"); ok {
		if id, err := strconv.ParseInt(number, 10, 64); err == nil && id != 0 {
			source = id
			words = []string{number}
		}
	}
	if len(words) == 0 {
		return "", fmt.Errorf("缺少关键词")
	}
	notes, err := n.entries(true)
	if err != nil {
		return "", err
	}
	// 词条连标题一起交给 rg，一行一个，命中就能取回全文。
	var input bytes.Buffer
	for _, e := range notes {
		if err := json.NewEncoder(&input).Encode(e); err != nil {
			return "", err
		}
	}
	data, err := n.search(ctx, words, &input)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString("以下为可核实的记录，最多列最近十五条。不要据此断言谁最早说过，区分原话与转述。\n")
	var lines []Line
	books := map[int64]Book{n.Group: n.Room.View()}
	for raw := range bytes.Lines(data) {
		var l struct {
			Line
			Scope, Title string
		}
		if err := json.Unmarshal(raw, &l); err != nil {
			return "", err
		}
		if source != 0 && l.ID != source {
			continue
		}
		if l.Title != "" {
			if l.Scope == n.scope() {
				n.Cite(l.Sources...)
			}
			fmt.Fprintf(&b, "[%s] %s：%s\n", l.Scope, l.Title, l.Text)
			continue
		}
		if n.Group != 0 && l.Group != n.Group {
			continue
		}
		if l.Group == 0 && n.Room.View().Hides(l.Line) {
			continue
		}
		if l.Group != 0 {
			b, ok := books[l.Group]
			if !ok {
				r, err := OpenRoom(n.Home, l.Group)
				if err != nil {
					return "", err
				}
				b = r.View()
				books[l.Group] = b
			}
			if b.Hides(l.Line) {
				continue
			}

		}
		lines = append(lines, l.Line)
	}
	for _, l := range lines[max(0, len(lines)-15):] {
		group := ""
		if l.Group == n.Group {
			n.Cite(l.ID, l.Reply)
			n.Cite(l.Sources...)
		}
		if l.Group != 0 {
			if l.User > 0 {
				if n.Seen != nil && n.Group == l.Group && l.ID != 0 {
					n.Seen[l.ID] = l.User
				}
				group = fmt.Sprintf("〔%s #%d〕", l.Speaker(), l.ID)
			}
		}
		if n.Group == 0 && l.Group != 0 {
			group = fmt.Sprintf("[群%d] ", l.Group) + group
		}
		fmt.Fprintf(&b, "%s%s %s：%s\n", group, l.Time.Format("2006-01-02 15:04"), strings.ReplaceAll(l.Name, "\n", " "), strings.ReplaceAll(l.Text, "\n", "\n  "))
	}
	return b.String(), nil
}

func (n Notes) search(ctx context.Context, words []string, input *bytes.Buffer) ([]byte, error) {
	journal.RLock()
	defer journal.RUnlock()
	flags := []string{"--sort", "path", "--no-filename", "-iF"}
	for _, word := range words {
		flags = append(flags, "-e", word)
	}
	cmd := exec.CommandContext(ctx, "rg", append(flags, "-", filepath.Join(n.Home, "journal"))...)
	cmd.Stdin = input
	data, err := cmd.Output()
	if err != nil && (cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 1) {
		return nil, err
	}

	return data, nil
}

// 旧回复被再次引用时沿用它的出处，忘记原话后也能过滤二次引用。
func (n Notes) Citations(ctx context.Context, id int64) ([]int64, error) {
	data, err := n.search(ctx, []string{fmt.Sprintf(`"ID":%d`, id)}, new(bytes.Buffer))
	if err != nil {
		return nil, err
	}
	for raw := range bytes.Lines(data) {
		var l Line
		if err := json.Unmarshal(raw, &l); err != nil {
			return nil, err
		}
		if l.Group == n.Group && l.ID == id {
			if l.Reply != 0 {
				l.Sources = append(l.Sources, l.Reply)
			}
			return l.Sources, nil
		}
	}
	return nil, nil
}
