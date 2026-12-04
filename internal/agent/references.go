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
	// OpenCodeInstructions: the instructions entries of an OpenCode
	// configuration file, paths or globs written ~/..., absolute or
	// relative to the configuration directory, and the {file:...}
	// substitutions in prompt and template values.
	OpenCodeInstructions ReferenceKind = iota + 1
	// OmOPromptFiles: file:// URIs in the prompt and prompt_append values of
	// an OmO configuration file, written ~/..., absolute or relative to its
	// directory.
	OmOPromptFiles
	// ClaudeImports: @path imports in Claude Code memory files outside code
	// spans and blocks, written ~/..., absolute or relative to the
	// importing file, followed up to four hops deep.
	ClaudeImports
	// GeminiImports: @path imports in GEMINI.md outside code spans and
	// blocks, relative to the importing file or absolute, within the
	// directory of the first file, followed up to five hops deep.
	GeminiImports
	// ClaudeCommands: the paths in the hook and file suggestion commands of
	// Claude Code settings.
	ClaudeCommands
	// CopilotHookCommands: the paths in the bash, powershell and command
	// values of GitHub Copilot CLI hook files.
	CopilotHookCommands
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
