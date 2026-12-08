package agent

import (
	"slices"
	"strings"
)

// Reference is a configuration file of the agent, or a directory of them,
// that names other files: import_agent_config copies the named files that
// lie in the home directory too.
type Reference struct {
	// Path is relative to the home directory. A directory stands for every
	// file below it.
	Path string
	// Kind is how the file names other files.
	Kind ReferenceKind
}

// ReferenceKind is the syntax in which a configuration file names other
// files.
type ReferenceKind int

const (
	// OpenCode1Config and OpenCode2Config: OpenCode configuration files of
	// version 1 and 2. Their instructions entries written ~/... (paths or
	// globs; version 1 matches wildcards only in the file name), and the
	// {file:...} substitutions in agent prompts and command templates,
	// written ~/... or relative to the configuration directory. Relative
	// instructions entries name files in the project, which the workspace
	// shares.
	OpenCode1Config ReferenceKind = iota + 1
	OpenCode2Config
	// OmOPromptFiles: file:// URIs in the agent prompt and prompt_append and
	// category prompt_append values of an OmO configuration file, written
	// ~/... or relative to its directory, within the directories from which
	// OmO reads them.
	OmOPromptFiles
	// ClaudeImports: @path imports in Claude Code memory and rule files
	// (Markdown files of a directory) outside code spans and blocks,
	// written ~/... or relative to the importing file, followed up to four
	// hops deep.
	ClaudeImports
	// AntigravityIncludes: @[label](path) includes in Antigravity rule files
	// outside code spans and blocks, written ~/... or relative to the
	// including file.
	AntigravityIncludes
	// ClaudeCommands: hook and file suggestion commands of Claude Code
	// settings that are a script written ~/... alone.
	ClaudeCommands
	// CopilotHookCommands: bash or command hook commands of the GitHub
	// Copilot CLI hook files directly in a directory that are a script
	// written ~/... alone.
	CopilotHookCommands
	// VibeHookCommands: commands of the [[hooks]] entries of a Mistral Vibe
	// hooks.toml that are a script written ~/... alone.
	VibeHookCommands
)

// Copies reports whether import_agent_config copies rel, a file relative to
// the home directory, with the ConfigFiles of h.
func (h Harness) Copies(rel string) bool {
	return slices.ContainsFunc(h.ConfigFiles, func(cf ConfigFile) bool {
		if rel == cf.Path {
			return cf.Include == nil
		}
		sub, ok := strings.CutPrefix(rel, cf.Path+"/")
		if !ok {
			return false
		}
		for _, e := range cf.Exclude {
			if sub == e || strings.HasPrefix(sub, e+"/") {
				return false
			}
		}
		return cf.Includes(sub)
	})
}
