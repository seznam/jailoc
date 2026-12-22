package config

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"
	"github.com/pelletier/go-toml/v2/unstable"
	"github.com/pelletier/go-toml/v2/unstable/edit"
	"github.com/seznam/jailoc/internal/agent"
)

func IsDefaultFile(path string) (bool, error) {
	raw, err := os.ReadFile(path) //nolint:gosec // G304: path is the jailoc config file
	if err != nil {
		if os.IsNotExist(err) {
			return true, nil
		}
		return false, fmt.Errorf("read config %q: %w", path, err)
	}
	normalize := func(s string) string {
		return strings.TrimSpace(strings.ReplaceAll(s, "\r\n", "\n"))
	}
	return normalize(string(raw)) == normalize(defaultConfigContent), nil
}

func ValidateWorkspaceName(name string) error {
	if !workspaceNameRe.MatchString(name) {
		return fmt.Errorf("workspace name %q is invalid: must match [a-z0-9-]+", name)
	}
	return nil
}

func SanitizeWorkspaceName(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	var b strings.Builder
	lastDash := false
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			lastDash = false
		} else if !lastDash && b.Len() > 0 {
			b.WriteByte('-')
			lastDash = true
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		return "default"
	}
	return out
}

func ValidateMemoryFormat(mem string) error {
	if !validMemory.MatchString(mem) {
		return fmt.Errorf("invalid memory format %q: must be a positive integer optionally followed by k, m, or g (e.g. \"4g\", \"512m\")", mem)
	}
	return nil
}

type FirstTimeOptions struct {
	Agent         string
	Providers     []string // model providers of a multi-provider agent; nil: all
	GitConfig     bool
	SSHAuthSock   bool
	GPGAgent      bool
	EnableDocker  bool
	CPU           float64
	Memory        string
	AllowInternet bool
	ExtraHosts    []string
	WorkspaceName string
	WorkspacePath string
}

type WorkspaceOptions struct {
	Name          string
	Paths         []string
	Agent         string
	Providers     []string // model providers of a multi-provider agent; nil: all
	EnableDocker  *bool
	AllowInternet bool
	ExtraHosts    []string
}

// templateWorkspaceHeader starts the workspace section of defaultConfigContent.
const templateWorkspaceHeader = "[workspaces.default]"

// Comments written next to the settings the wizard can change.
const (
	agentComment  = "opencode (OpenCode 2), opencode1, opencode2, claude, copilot, omo, pi, agy, vibe, freehand or an agent defined under agents"
	dockerComment = "run an isolated Docker daemon inside the VM"
)

// templateOption is a commented template setting to uncomment with a new value.
type templateOption struct {
	key   string
	value string
}

// splitTemplate divides defaultConfigContent into the lines before the workspace section and the workspace section.
func splitTemplate() (head, workspace []string) {
	lines := strings.Split(defaultConfigContent, "\n")
	for i, line := range lines {
		if line == templateWorkspaceHeader {
			return lines[:i:i], lines[i:]
		}
	}
	return lines, nil
}

// activateOption uncomments the template line of key, sets value and keeps the template's trailing comment.
func activateOption(lines []string, key, value string) error {
	prefix := "# " + key + " = "
	for i, line := range lines {
		if !strings.HasPrefix(line, prefix) {
			continue
		}
		_, comment, _ := strings.Cut(strings.TrimPrefix(line, prefix), "  #")
		lines[i] = key + " = " + value + "  #" + comment
		return nil
	}
	return fmt.Errorf("template has no %q option", key)
}

// replaceLine replaces the first line starting with prefix.
func replaceLine(lines []string, prefix, replacement string) error {
	for i, line := range lines {
		if strings.HasPrefix(line, prefix) {
			lines[i] = replacement
			return nil
		}
	}
	return fmt.Errorf("template has no line starting with %q", prefix)
}

func indexLine(lines []string, want string) int {
	for i, line := range lines {
		if line == want {
			return i
		}
	}
	return -1
}

// renameWorkspace points the template workspace section at the workspace called name.
func renameWorkspace(lines []string, name string) []string {
	out := make([]string, len(lines))
	for i, line := range lines {
		out[i] = strings.ReplaceAll(line, "[workspaces.default", "[workspaces."+name)
	}
	return out
}

// tomlArray renders values as a single-line TOML string array.
func tomlArray(values []string) (string, error) {
	if values == nil {
		values = []string{}
	}
	var encoded bytes.Buffer
	if err := toml.NewEncoder(&encoded).Encode(struct {
		Values []string `toml:"values"`
	}{Values: values}); err != nil {
		return "", fmt.Errorf("encode TOML string array: %w", err)
	}
	value, ok := strings.CutPrefix(strings.TrimSpace(encoded.String()), "values = ")
	if !ok {
		return "", errors.New("encode TOML string array: missing encoded value")
	}
	return value, nil
}

// formatCPU renders a float as TOML, keeping a fractional part so 4 becomes 4.0.
func formatCPU(cpu float64) string {
	s := strconv.FormatFloat(cpu, 'f', -1, 64)
	if !strings.Contains(s, ".") {
		s += ".0"
	}
	return s
}

func firstTimeDefaults(opts FirstTimeOptions) []templateOption {
	var overrides []templateOption
	if opts.Agent != "" {
		overrides = append(overrides, templateOption{"agent", strconv.Quote(opts.Agent)})
	}
	if opts.SSHAuthSock {
		overrides = append(overrides, templateOption{"ssh_auth_sock", "true"})
	}
	if opts.GPGAgent {
		overrides = append(overrides, templateOption{"gpg_agent", "true"})
	}
	if !opts.GitConfig {
		overrides = append(overrides, templateOption{"git_config", "false"})
	}
	if opts.EnableDocker {
		overrides = append(overrides, templateOption{"enable_docker", "true"})
	}
	if opts.CPU > 0 && opts.CPU != 2.0 {
		overrides = append(overrides, templateOption{"cpu", formatCPU(opts.CPU)})
	}
	if opts.Memory != "" && !strings.EqualFold(opts.Memory, "4g") {
		overrides = append(overrides, templateOption{"memory", strconv.Quote(opts.Memory)})
	}
	return overrides
}

// applyDefaultRules swaps the dev-deps rule for the internet preset, or appends a custom rule after it.
func applyDefaultRules(head []string, opts FirstTimeOptions) ([]string, error) {
	start := indexLine(head, "[[defaults.network.rules]]")
	if start < 0 {
		return nil, errors.New("template has no dev-deps rule")
	}
	end := start + 1
	for end < len(head) && head[end] != "]" {
		end++
	}
	if end == len(head) {
		return nil, errors.New("template dev-deps rule is not closed")
	}
	switch {
	case opts.AllowInternet:
		internet := []string{
			"[[defaults.network.rules]]",
			`name = "internet"`,
			`allow = ["*"]  # explicit opt-in to the whole public internet`,
		}
		return slices.Concat(head[:start:start], internet, head[end+1:]), nil
	case len(opts.ExtraHosts) > 0:
		allow, err := tomlArray(opts.ExtraHosts)
		if err != nil {
			return nil, err
		}
		custom := []string{
			"",
			"[[defaults.network.rules]]",
			`name = "custom"`,
			"allow = " + allow,
		}
		return slices.Concat(head[:end+1], custom, head[end+1:]), nil
	default:
		return head, nil
	}
}

// agentEndpoints returns the endpoints of the providers of the agent called
// name, or of agent.Default when name is empty, that belong in
// network.agent_endpoints; nil providers select all. It returns nil for
// agents with a fixed provider, whose endpoints are allowed without the list.
func agentEndpoints(name string, providers []string) ([]string, error) {
	h, ok := agent.Lookup(cmp.Or(name, agent.Default))
	if !ok {
		return nil, fmt.Errorf("unknown agent %q", name)
	}
	if !h.ExplicitEndpoints {
		return nil, nil
	}
	return h.ProviderEndpoints(providers)
}

// applyAgentEndpoints replaces the template's agent_endpoints list in
// [defaults.network] with the endpoints of the providers of the agent called
// name (nil providers: all). The list is kept for agents with a fixed
// provider.
func applyAgentEndpoints(head []string, name string, providers []string) ([]string, error) {
	endpoints, err := agentEndpoints(name, providers)
	if err != nil {
		return nil, err
	}
	if endpoints == nil {
		return head, nil
	}
	start := indexLine(head, "agent_endpoints = [")
	if start < 0 {
		return nil, errors.New("template has no agent_endpoints list")
	}
	end := start + 1
	for end < len(head) && head[end] != "]" {
		end++
	}
	if end == len(head) {
		return nil, errors.New("template agent_endpoints list is not closed")
	}
	list := make([]string, 0, len(endpoints))
	for _, e := range endpoints {
		list = append(list, "  "+strconv.Quote(e)+",")
	}
	return slices.Concat(head[:start+1:start+1], list, head[end:]), nil
}

func RenderFirstTime(opts FirstTimeOptions) ([]byte, error) {
	head, workspace := splitTemplate()
	for _, o := range firstTimeDefaults(opts) {
		if err := activateOption(head, o.key, o.value); err != nil {
			return nil, fmt.Errorf("set defaults.%s: %w", o.key, err)
		}
	}
	head, err := applyAgentEndpoints(head, opts.Agent, opts.Providers)
	if err != nil {
		return nil, fmt.Errorf("set defaults.network.agent_endpoints: %w", err)
	}
	head, err = applyDefaultRules(head, opts)
	if err != nil {
		return nil, fmt.Errorf("set defaults.network.rules: %w", err)
	}

	wsName := opts.WorkspaceName
	if wsName == "" {
		wsName = "default"
	}
	var paths []string
	if opts.WorkspacePath != "" {
		paths = []string{opts.WorkspacePath}
	}
	pathsValue, err := tomlArray(paths)
	if err != nil {
		return nil, fmt.Errorf("set workspaces.%s.paths: %w", wsName, err)
	}
	workspace = renameWorkspace(workspace, wsName)
	if err := replaceLine(workspace, "paths = ", "paths = "+pathsValue); err != nil {
		return nil, fmt.Errorf("set workspaces.%s.paths: %w", wsName, err)
	}

	out := strings.Join(slices.Concat(head, workspace), "\n")
	if err := validateBytes([]byte(out)); err != nil {
		return nil, err
	}
	return []byte(out), nil
}

// applyWorkspaceRules adds the active network rules of a new workspace and keeps the commented internet example when it is not used.
func applyWorkspaceRules(lines []string, opts WorkspaceOptions) ([]string, error) {
	header := "[[workspaces." + opts.Name + ".network.rules]]"
	var rules []string
	if opts.AllowInternet {
		rules = append(rules, header, `name = "internet"`, `allow = ["*"]  # explicit opt-in to the whole public internet`)
	}
	if len(opts.ExtraHosts) > 0 {
		allow, err := tomlArray(opts.ExtraHosts)
		if err != nil {
			return nil, err
		}
		rules = append(rules, header, `name = "custom"`, "allow = "+allow)
	}
	if len(rules) == 0 {
		return lines, nil
	}
	at := indexLine(lines, "# "+header)
	if at < 0 {
		return nil, errors.New("template has no workspace network rule")
	}
	if opts.AllowInternet {
		return slices.Concat(lines[:at:at], rules, lines[at+3:]), nil
	}
	return slices.Concat(lines[:at:at], rules, lines[at:]), nil
}

// newWorkspaceSection renders a complete [workspaces.<name>] section from the template.
// A non-nil seed becomes the workspace's agent_endpoints, commented with seedAgent.
func newWorkspaceSection(opts WorkspaceOptions, seedAgent string, seed []string) (string, error) {
	_, template := splitTemplate()
	lines := renameWorkspace(template, opts.Name)
	paths, err := tomlArray(opts.Paths)
	if err != nil {
		return "", err
	}
	if err := replaceLine(lines, "paths = ", "paths = "+paths); err != nil {
		return "", err
	}
	var overrides []templateOption
	if opts.Agent != "" {
		overrides = append(overrides, templateOption{"agent", strconv.Quote(opts.Agent)})
	}
	if opts.EnableDocker != nil {
		overrides = append(overrides, templateOption{"enable_docker", strconv.FormatBool(*opts.EnableDocker)})
	}
	for _, o := range overrides {
		if err := activateOption(lines, o.key, o.value); err != nil {
			return "", err
		}
	}
	if seed != nil {
		list, err := tomlArray(seed)
		if err != nil {
			return "", err
		}
		network := "[workspaces." + opts.Name + ".network]"
		if err := replaceLine(lines, "# "+network, network); err != nil {
			return "", err
		}
		if err := replaceLine(lines, "# agent_endpoints = ", "agent_endpoints = "+list+"  # endpoints of agent "+strconv.Quote(seedAgent)); err != nil {
			return "", err
		}
	}
	lines, err = applyWorkspaceRules(lines, opts)
	if err != nil {
		return "", err
	}
	return strings.Join(lines, "\n"), nil
}

func appendWorkspace(raw []byte, opts WorkspaceOptions, seedAgent string, seed []string) ([]byte, error) {
	section, err := newWorkspaceSection(opts, seedAgent, seed)
	if err != nil {
		return nil, fmt.Errorf("add workspace %q: %w", opts.Name, err)
	}
	text := string(raw)
	if text != "" && !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	return []byte(text + "\n" + section), nil
}

func hasRootInlineWorkspaces(raw []byte) (bool, error) {
	var parser unstable.Parser
	parser.Reset(raw)
	for parser.NextExpression() {
		expression := parser.Expression()
		if expression.Kind == unstable.Table || expression.Kind == unstable.ArrayTable {
			break
		}
		if expression.Kind != unstable.KeyValue || expression.Value().Kind != unstable.InlineTable {
			continue
		}
		key := expression.Key()
		if key.Next() && key.IsLast() && string(key.Node().Data) == "workspaces" {
			return true, nil
		}
	}
	if err := parser.Error(); err != nil {
		return false, fmt.Errorf("inspect root workspaces: %w", err)
	}
	return false, nil
}

func normalizeInlineWorkspaces(doc *edit.Document) error {
	inline, err := hasRootInlineWorkspaces(doc.Bytes())
	if err != nil {
		return err
	}
	if !inline {
		return nil
	}
	value, ok := doc.Get([]string{"workspaces"})
	if !ok {
		return errors.New("inline workspaces table is missing")
	}
	workspaces, ok := value.(map[string]any)
	if !ok {
		return fmt.Errorf("inline workspaces has type %T, want table", value)
	}

	comment, hasComment := doc.Comment([]string{"workspaces"})
	trailingComment, hasTrailingComment := doc.TrailingComment([]string{"workspaces"})
	doc.Delete([]string{"workspaces"})

	names := make([]string, 0, len(workspaces))
	for name := range workspaces {
		names = append(names, name)
	}
	sort.Strings(names)
	if len(names) == 0 {
		const placeholder = "__jailoc_placeholder"
		if err := doc.Set([]string{"workspaces", placeholder}, true); err != nil {
			return fmt.Errorf("create workspaces table: %w", err)
		}
		doc.Delete([]string{"workspaces", placeholder})
	} else {
		for _, name := range names {
			if err := doc.Set([]string{"workspaces", name}, workspaces[name]); err != nil {
				return fmt.Errorf("preserve workspace %q: %w", name, err)
			}
		}
	}
	if hasComment {
		if err := doc.SetComment([]string{"workspaces"}, comment); err != nil {
			return fmt.Errorf("preserve workspaces comment: %w", err)
		}
	}
	if hasTrailingComment {
		if err := doc.SetTrailingComment([]string{"workspaces"}, trailingComment); err != nil {
			return fmt.Errorf("preserve workspaces trailing comment: %w", err)
		}
	}
	return nil
}

// updateWorkspace rewrites an existing workspace, keeping unrelated settings, and comments the agent and enable_docker lines.
// An existing network.agent_endpoints list is kept.
func updateWorkspace(doc *edit.Document, opts WorkspaceOptions, seed []string) ([]byte, error) {
	wsKey := []string{"workspaces", opts.Name}
	if err := doc.Set(append(wsKey, "paths"), opts.Paths); err != nil {
		return nil, fmt.Errorf("set workspace %q paths: %w", opts.Name, err)
	}
	if opts.Agent != "" {
		if err := doc.Set(append(wsKey, "agent"), opts.Agent); err != nil {
			return nil, fmt.Errorf("set workspace %q agent: %w", opts.Name, err)
		}
		if err := doc.SetTrailingComment(append(wsKey, "agent"), agentComment); err != nil {
			return nil, fmt.Errorf("comment workspace %q agent: %w", opts.Name, err)
		}
	} else {
		doc.Delete(append(wsKey, "agent"))
	}
	if seed != nil {
		if err := doc.Set(append(wsKey, "network", "agent_endpoints"), seed); err != nil {
			return nil, fmt.Errorf("set workspace %q network.agent_endpoints: %w", opts.Name, err)
		}
	}
	if opts.EnableDocker != nil {
		if err := doc.Set(append(wsKey, "enable_docker"), *opts.EnableDocker); err != nil {
			return nil, fmt.Errorf("set workspace %q enable_docker: %w", opts.Name, err)
		}
		if err := doc.SetTrailingComment(append(wsKey, "enable_docker"), dockerComment); err != nil {
			return nil, fmt.Errorf("comment workspace %q enable_docker: %w", opts.Name, err)
		}
	} else {
		doc.Delete(append(wsKey, "enable_docker"))
	}
	doc.Delete(append(wsKey, "network", "rules"))
	if opts.AllowInternet || len(opts.ExtraHosts) > 0 {
		var rules []map[string]any
		if opts.AllowInternet {
			rules = append(rules, map[string]any{"name": "internet", "allow": []string{"*"}})
		}
		if len(opts.ExtraHosts) > 0 {
			rules = append(rules, map[string]any{"name": "custom", "allow": opts.ExtraHosts})
		}
		if err := doc.Set(append(wsKey, "network", "rules"), rules); err != nil {
			return nil, fmt.Errorf("set workspace %q network.rules: %w", opts.Name, err)
		}
	}
	return doc.Bytes(), nil
}

// seedHarness returns the effective agent of workspace opts.Name, including
// an agent inherited from [defaults], whose endpoints RenderWorkspace writes
// into the workspace's network.agent_endpoints. ok is false unless the agent
// is a multi-provider agent and neither the workspace nor [defaults.network]
// sets a list, so a configured list, including [], is never replaced or
// removed.
func seedHarness(raw []byte, opts WorkspaceOptions) (string, agent.Harness, bool, error) {
	var cfg Config
	if _, err := toml.NewDecoder(bytes.NewReader(raw)).Decode(&cfg); err != nil {
		return "", agent.Harness{}, false, fmt.Errorf("decode config: %w", err)
	}
	ws := cfg.Workspaces[opts.Name]
	if ws.Network.Get().AgentEndpoints != nil || cfg.Defaults.Network.Get().AgentEndpoints != nil {
		return "", agent.Harness{}, false, nil
	}
	ws.Agent = opts.Agent
	h, ok := workspaceHarness(&cfg, ws)
	if !ok || !h.ExplicitEndpoints {
		return "", agent.Harness{}, false, nil
	}
	return cmp.Or(opts.Agent, cfg.Defaults.Agent, agent.Default), h, true, nil
}

// SeedAgent returns the multi-provider agent whose endpoints RenderWorkspace
// writes into workspace opts.Name, so the wizard can ask which of its
// providers to allow. ok is false when RenderWorkspace writes no list.
func SeedAgent(raw []byte, opts WorkspaceOptions) (agent.Harness, bool, error) {
	_, h, ok, err := seedHarness(raw, opts)
	return h, ok, err
}

// seedEndpoints returns the agent name and the endpoints of the providers in
// opts.Providers that RenderWorkspace writes into the workspace, or nil.
func seedEndpoints(raw []byte, opts WorkspaceOptions) (string, []string, error) {
	name, h, ok, err := seedHarness(raw, opts)
	if err != nil || !ok {
		return "", nil, err
	}
	endpoints, err := h.ProviderEndpoints(opts.Providers)
	if err != nil {
		return "", nil, fmt.Errorf("agent %q: %w", name, err)
	}
	return name, endpoints, nil
}

func RenderWorkspace(raw []byte, opts WorkspaceOptions) ([]byte, error) {
	if err := ValidateWorkspaceName(opts.Name); err != nil {
		return nil, err
	}
	doc, err := edit.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}

	seedAgent, seed, err := seedEndpoints(raw, opts)
	if err != nil {
		return nil, err
	}
	var out []byte
	if doc.Has([]string{"workspaces", opts.Name}) {
		out, err = updateWorkspace(doc, opts, seed)
	} else {
		if err := normalizeInlineWorkspaces(doc); err != nil {
			return nil, fmt.Errorf("normalize workspaces: %w", err)
		}
		out, err = appendWorkspace(doc.Bytes(), opts, seedAgent, seed)
	}
	if err != nil {
		return nil, err
	}
	if err := validateBytes(out); err != nil {
		return nil, err
	}
	return out, nil
}

func WriteBytes(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return fmt.Errorf("create config directory for %q: %w", path, err)
	}
	targetPath := path
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		targetPath = resolved
	}
	tmp, err := os.CreateTemp(filepath.Dir(targetPath), ".config-*.toml")
	if err != nil {
		return fmt.Errorf("create temporary config: %w", err)
	}
	defer func() { _ = os.Remove(tmp.Name()) }()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temporary config: %w", err)
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temporary config: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temporary config: %w", err)
	}
	if err := os.Rename(tmp.Name(), targetPath); err != nil {
		return fmt.Errorf("replace config: %w", err)
	}
	return nil
}

func validateBytes(data []byte) error {
	var cfg Config
	if _, err := toml.NewDecoder(bytes.NewReader(data)).Decode(&cfg); err != nil {
		return fmt.Errorf("decode generated config: %w", err)
	}
	if cfg.Workspaces == nil {
		cfg.Workspaces = map[string]Workspace{}
	}
	return Validate(&cfg)
}
