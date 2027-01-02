package infra

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// 各适配器把同一份权限翻译成各自的工具列表和沙箱配置。
type FileAccess int

const (
	NoFiles FileAccess = iota
	ReadOnly
	WorkspaceWrite
	IsolatedHome
	FullAccess
)

type Profile struct {
	Name               string
	Files              FileAccess
	Shell, Search, MCP bool
	CodexOnly          bool
	Instructions       string
}

func (a *ACP) permissions(dir string) error {
	home := filepath.Dir(dir)
	var profile string
	switch a.access.Files {
	case WorkspaceWrite:
		profile = fmt.Sprintf(`default_permissions = "soyo-core"
approval_policy = "never"
[permissions.soyo-core.filesystem]
":minimal" = "read"
"/opt/homebrew" = "read"
%q = "deny"
[permissions.soyo-core.filesystem.":workspace_roots"]
"." = "write"
".git" = "deny"
`, home)
	case IsolatedHome:
		profile = fmt.Sprintf(`default_permissions = "soyo-life"
approval_policy = "never"
[permissions.soyo-life.filesystem]
":minimal" = "read"
"/opt/homebrew" = "read"
"/Library/Developer/CommandLineTools" = "read"
"~/.config/gh" = "read"
%q = "deny"
%q = "write"
[permissions.soyo-life.network]
enabled = true
`, home, filepath.Join(home, "life"))
	default:
		return nil
	}
	return os.WriteFile(filepath.Join(dir, "config.toml"), []byte(profile), 0600)
}

// codex 给 Codex 单独一个家，只借本人的登录，不带进本人的钩子、MCP 和全局说明。
func (a *ACP) codex(dir string) ([]byte, error) {
	user, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	if err = os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	for _, name := range []string{"auth.json", "auth.lock"} {
		if err = os.Symlink(filepath.Join(user, ".codex", name), filepath.Join(dir, name)); err != nil && !os.IsExist(err) {
			return nil, err
		}
	}
	if err := a.permissions(dir); err != nil {
		return nil, err
	}
	config := object{"web_search": "live", "project_doc_fallback_filenames": []string{"CLAUDE.md"}}
	if !a.access.Search {
		config["web_search"] = "disabled"
	}
	if a.access.Instructions != "" {
		base := filepath.Join(dir, "instructions.md")
		if err = os.WriteFile(base, []byte(a.access.Instructions), 0600); err != nil {
			return nil, err
		}
		config["model_instructions_file"] = base
	}
	if !a.access.Shell || a.access.Files == IsolatedHome {
		off := object{}
		for name := range strings.FieldsSeq("apps plugins browser_use computer_use multi_agent hooks goals sleep_tool model_catalog_lookup") {
			off[name] = false
		}
		if !a.access.Shell {
			off["shell_tool"], off["unified_exec"], off["image_generation"], off["view_image"] = false, false, false, false
		}
		config["features"] = off
		if !a.access.Shell && a.access.Files != WorkspaceWrite {
			config["sandbox_mode"], config["approval_policy"] = "read-only", "never"
		}
	}
	if a.access.MCP {
		// 不然每次用她自己的工具都要先审一遍，群里干脆用不了。没有工具服务的会话带上这条会起不来。
		config["mcp_servers"] = object{"soyo": object{"default_tools_approval_mode": "approve"}}
	}
	return json.Marshal(config)
}

// claude 是给 Claude 的工具名单。不加载本人的设置，也不带 claude.ai 账号上连着的服务。
func (a *ACP) claude() object {
	tools := []string{}
	if a.access.Search {
		tools = append(tools, "WebSearch")
	}
	if a.access.Files == FullAccess {
		tools = append(tools, "WebFetch", "Bash", "Read", "Write", "Edit")
	}
	allowed := tools
	if a.access.MCP {
		allowed = append(allowed, "mcp__soyo")
	}
	return object{"claudeCode": object{"options": object{
		"settingSources": []string{}, "strictMcpConfig": true, "tools": tools, "allowedTools": allowed,
	}}}
}

// profile 写 AGY 的档案。工具权限和人格都在这个文件里，正文就是系统提示。
func (a *ACP) profile(persona []byte) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	if a.Backup {
		home = a.agents.backupHome()
	}
	dir := filepath.Join(home, ".gemini/config/agents/soyo-"+a.access.Name)
	if err = os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	tools := "[read_file, write_file, edit_file, run_command, search_web]"
	if a.access.Files == NoFiles {
		tools = "[search_web]\ncommandExecutionPolicy: \"off\""
		if !a.access.Search {
			tools = "[]\ncommandExecutionPolicy: \"off\""
		}
	} else if a.access.Files == ReadOnly {
		tools = "[read_file, list_dir, grep_search]\ncommandExecutionPolicy: \"off\""
	}
	head := fmt.Sprintf("---\nname: soyo-%s\ndescription: soyo\nmainAgent: true\nsubagent: false\ntools: %s\n---\n", a.access.Name, tools)
	return os.WriteFile(filepath.Join(dir, "agent.md"), append([]byte(head), persona...), 0600)
}
