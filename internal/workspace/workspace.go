package workspace

import (
	"cmp"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/seznam/jailoc/internal/agent"
	"github.com/seznam/jailoc/internal/agentstate"
	"github.com/seznam/jailoc/internal/config"
)

// ErrNoMatch is returned by ResolveFromCWD when no workspace has a path
// matching the given directory. Callers can use errors.Is to distinguish
// this from real configuration/resolution failures.
var ErrNoMatch = errors.New("no matching workspace")

// BasePort numbers the workspaces: PortForWorkspace returns BasePort plus the
// workspace's alphabetical index.
const BasePort = 4096

type Resolved struct {
	Name  string
	Paths []string
	// Agent is the harness the workspace runs.
	Agent agent.Harness
	// AgentInstall adds the built-in image layer that installs Agent.
	AgentInstall bool
	// AgentArgs are appended to every start of Agent.
	AgentArgs []string
	// AgentProfile is where Agent keeps its state: nil per workspace, see
	// config.Profile otherwise.
	AgentProfile    *config.Profile
	Mounts          []string
	Snapshots       []string // read-only snapshots (host:container:ro)
	Port            int
	AllowedHosts    []string
	AllowedNetworks []string
	BuildContext    string
	Dockerfile      string
	Image           string
	Env             []string
	SSHAuthSock     bool
	GPGAgent        bool
	GitConfig       bool
	// GitConfigKeys are the git_config_keys patterns of the Git variables
	// git_config copies: the workspace's list, else the defaults' list, else
	// config.DefaultGitConfigKeys.
	GitConfigKeys     []string
	ImportAgentConfig bool
	Secrets           []ResolvedSecret
	CPU               float64
	Memory            string
	DockerDisk        string
	StateDisk         string
	CacheDisk         string
	// TmpStorage is "ram" or "disk": what backs the guest /tmp.
	TmpStorage string
	// TmpSizeBytes is the capacity of /tmp.
	TmpSizeBytes int64
	// TmpTTL is the age after which /tmp entries are removed; 0 never cleans up.
	TmpTTL time.Duration
	// TimeZone is the time zone name for the VM; empty means the host's zone.
	TimeZone     string
	EnableDocker bool
	// Desktop is the desktop of the VM and its optional Chrome. Changing it
	// takes a restart.
	Desktop Desktop
	// Proxy are the HTTPS proxy routes of the workspace sorted by name, with
	// the "desktop" route (guest port 6080) added when Desktop.Enable is set.
	Proxy []ProxyRoute
	// ProxyPorts are the effective host ports of the proxy listeners from the
	// global [proxy] table; they are the same for every workspace.
	ProxyPorts config.ProxyPorts
	// Notifications is how attached sessions notify about the agent, one of
	// the config.Notifications* values.
	Notifications string
	// IsolatedBuild builds the image of a backend "vm" workspace in its own
	// builder VM instead of the builder shared by all workspaces.
	IsolatedBuild bool
	// ProtectGit makes .git/hooks and .git/config of the repositories in
	// a backend "vm" workspace read-only in the VM and disables sudo there.
	ProtectGit bool
	// Ports are guest ports published on host 127.0.0.1 (backend "vm").
	Ports []config.PortForward
	// HostPorts are host 127.0.0.1 ports or unix sockets relayed to the
	// guest on the gateway and guest loopback (backend "vm").
	HostPorts []config.HostPortTarget
	// Services are programs the workspace VM keeps running (backend "vm").
	Services []config.Service
	// Binaries are the https downloads installed into /usr/local/bin of the
	// guest, merged over the defaults, with Name set and Hash normalized.
	Binaries []config.Binary
	// IPv6 gives the guest IPv6 connectivity (network.ipv6).
	IPv6            bool
	FilteredDNS     bool
	DNSUpstream     string
	DNSBlockedZones []string
	// NetworkRules are the combined egress rules (defaults, workspace,
	// migrated legacy settings, and the agent rule from agent_endpoints).
	NetworkRules []config.NetworkRule
	// InternalZones are the DNS zones whose answers may point to private
	// addresses: [defaults.network] and workspace internal_zones and the names
	// of legacy allowed_hosts, normalized.
	InternalZones []string
	CABundle      config.CABundle
	// UpstreamProxy is the HTTP proxy the broker sends allowed egress through:
	// the workspace's network.upstream_proxy table, else the defaults' table.
	// Nil when none is configured or the chosen table is disabled. It is a
	// copy of the configuration and holds credential sources, never values.
	UpstreamProxy *config.UpstreamProxy
	// UpstreamDirectWarnings are warnings about upstream_proxy.direct entries
	// that no allow rule of NetworkRules can match.
	UpstreamDirectWarnings []string
}

// ProxyRoute serves guest port Port at https://<Name>.<workspace>.jailoc.local.
// Auth gates the route behind a one-time login code and session cookie when true.
// Redirect makes the plain HTTP listener redirect the route to HTTPS when true.
type ProxyRoute struct {
	Name     string
	Port     int
	Auth     bool
	Redirect bool
}

type SecretKind int

const (
	SecretKindEnv SecretKind = iota
	SecretKindFile
)

// ResolvedSecret is a secret after the defaults+workspace merge. Exactly one
// From* field is set.
type ResolvedSecret struct {
	Name        string
	Kind        SecretKind
	FromEnv     string
	FromFile    string
	FromCommand string
	TTL         time.Duration
}

func Resolve(cfg *config.Config, name string) (*Resolved, error) {
	slog.Debug("resolving workspace", "name", name)

	if cfg == nil {
		return nil, fmt.Errorf("workspace %q not found", name)
	}

	ws, ok := cfg.Workspaces[name]
	if !ok {
		return nil, fmt.Errorf("workspace %q not found", name)
	}

	paths := make([]string, 0, len(ws.Paths))
	for _, p := range ws.Paths {
		expanded, err := expandPath(p)
		if err != nil {
			return nil, err
		}
		abs, err := filepath.Abs(expanded)
		if err != nil {
			return nil, fmt.Errorf("resolve absolute path %q: %w", expanded, err)
		}
		paths = append(paths, abs)
	}

	buildContext := ""
	contextSource := ws.BuildContext
	if contextSource == "" && strings.TrimSpace(ws.Dockerfile) != "" {
		contextSource = cfg.Defaults.BuildContext
	}
	if contextSource != "" {
		expanded, err := expandPath(contextSource)
		if err != nil {
			return nil, err
		}
		abs, err := filepath.Abs(expanded)
		if err != nil {
			return nil, fmt.Errorf("resolve absolute path %q: %w", expanded, err)
		}
		buildContext = abs
	}

	mergedEnv := make([]string, 0, len(cfg.Defaults.Env)+len(ws.Env))
	mergedEnv = append(mergedEnv, cfg.Defaults.Env...)

	allEnvFiles := make([]string, 0, len(cfg.Defaults.EnvFile)+len(ws.EnvFile))
	seenFiles := make(map[string]bool, len(cfg.Defaults.EnvFile)+len(ws.EnvFile))
	for _, f := range append(cfg.Defaults.EnvFile, ws.EnvFile...) {
		if !seenFiles[f] {
			seenFiles[f] = true
			allEnvFiles = append(allEnvFiles, f)
		}
	}
	for _, envFile := range allEnvFiles {
		entries, err := config.ParseEnvFile(envFile)
		if err != nil {
			return nil, fmt.Errorf("resolving env for workspace %s: %w", name, err)
		}
		mergedEnv = append(mergedEnv, entries...)
	}

	mergedEnv = append(mergedEnv, ws.Env...)
	mergedEnv = dedupEnvByKeyLastWins(mergedEnv)

	h, settings, err := resolveAgent(cfg, ws)
	if err != nil {
		return nil, fmt.Errorf("workspace %s: %w", name, err)
	}
	mergedMounts, err := config.MergeMounts(h.DefaultMounts(), settings.Mounts, cfg.Defaults.Mounts, ws.Mounts)
	if err != nil {
		return nil, fmt.Errorf("merge mounts for workspace %s: %w", name, err)
	}

	mergedSecrets := mergeSecrets(cfg.Defaults.Secrets, ws.Secrets)

	tmp, err := config.ResolveTmp(cfg.Defaults, ws)
	if err != nil {
		return nil, fmt.Errorf("workspace %s: %w", name, err)
	}

	binaries, err := config.ResolveBinaries(cfg.Defaults.Binaries, ws.Binaries)
	if err != nil {
		return nil, fmt.Errorf("workspace %s: %w", name, err)
	}

	r := &Resolved{
		Name:              name,
		Paths:             paths,
		Agent:             h,
		AgentInstall:      settings.Install == nil || *settings.Install,
		AgentArgs:         settings.Args,
		AgentProfile:      settings.Profile,
		Mounts:            mergedMounts,
		Port:              PortForWorkspace(cfg, name),
		AllowedHosts:      ws.AllowedHosts,
		AllowedNetworks:   ws.AllowedNetworks,
		BuildContext:      buildContext,
		Dockerfile:        ws.Dockerfile,
		Image:             ws.Image,
		Env:               mergedEnv,
		Secrets:           mergedSecrets,
		SSHAuthSock:       boolWithOverride(cfg.Defaults.SSHAuthSock, ws.SSHAuthSock),
		GPGAgent:          boolWithOverride(cfg.Defaults.GPGAgent, ws.GPGAgent),
		GitConfig:         boolPtrWithDefault(cfg.Defaults.GitConfig, ws.GitConfig, true),
		ImportAgentConfig: boolPtrWithDefault(cfg.Defaults.ImportAgentConfig, ws.ImportAgentConfig, true),
		CPU:               floatWithDefault(cfg.Defaults.CPU, ws.CPU, 2.0),
		Memory:            stringWithDefault(cfg.Defaults.Memory, ws.Memory, "4g"),
		DockerDisk:        stringWithDefault(cfg.Defaults.DockerDisk, ws.DockerDisk, "20g"),
		StateDisk:         stringWithDefault(cfg.Defaults.StateDisk, ws.StateDisk, "10g"),
		CacheDisk:         stringWithDefault(cfg.Defaults.CacheDisk, ws.CacheDisk, "20g"),
		TmpStorage:        tmp.Storage,
		TmpSizeBytes:      tmp.SizeBytes,
		TmpTTL:            tmp.TTL,
		TimeZone:          stringWithDefault(cfg.Defaults.TimeZone, ws.TimeZone, ""),
		Notifications:     cmp.Or(ws.Notifications, cfg.Defaults.Notifications, config.NotificationsAuto),
		EnableDocker:      boolPtrWithDefault(cfg.Defaults.EnableDocker, ws.EnableDocker, false),
		Desktop:           resolveDesktop(cfg.Defaults.DesktopSettings(), ws.DesktopSettings()),
		IsolatedBuild:     boolPtrWithDefault(cfg.Defaults.IsolatedBuild, ws.IsolatedBuild, false),
		ProtectGit:        boolPtrWithDefault(cfg.Defaults.ProtectGit, ws.ProtectGit, false),
		IPv6:              boolPtrWithDefault(cfg.Defaults.Network.Get().IPv6, ws.Network.Get().IPv6, false),
		FilteredDNS:       boolPtrWithDefault(cfg.Defaults.Network.Get().FilteredDNS, ws.Network.Get().FilteredDNS, false),
		DNSUpstream:       cmp.Or(ws.Network.Get().DNS, ws.Network.Get().DNSUpstream, cfg.Defaults.Network.Get().DNS, cfg.Defaults.Network.Get().DNSUpstream),
		DNSBlockedZones:   ws.Network.Get().DNSBlockedZones,
		CABundle:          caBundleWithDefault(cfg.Defaults.CABundle, ws.CABundle),
	}
	r.GitConfigKeys = config.DefaultGitConfigKeys
	for _, keys := range [][]string{ws.GitConfigKeys, cfg.Defaults.GitConfigKeys} {
		if keys != nil {
			r.GitConfigKeys = keys
			break
		}
	}
	if r.DNSBlockedZones == nil {
		r.DNSBlockedZones = cfg.Defaults.Network.Get().DNSBlockedZones
	}
	if r.ProtectGit {
		r.EnableDocker = false
	}
	r.Proxy = resolveProxy(cfg.Defaults.Proxy.Get(), ws.Proxy.Get(), r.Desktop.Enable)
	r.ProxyPorts = cfg.Proxy.Ports()
	r.Ports = config.MergePorts(cfg.Defaults.Ports, ws.Ports)
	r.HostPorts = config.MergeHostPorts(cfg.Defaults.HostPorts, ws.HostPorts)
	r.Services = slices.Clone(ws.Services)
	r.Binaries = binaries
	r.AllowedHosts = mergeUnique(cfg.Defaults.AllowedHosts, ws.AllowedHosts)
	r.AllowedNetworks = mergeUnique(cfg.Defaults.AllowedNetworks, ws.AllowedNetworks)
	r.NetworkRules = resolveNetworkRules(cfg, ws, r.AllowedHosts, r.AllowedNetworks, r.DNSBlockedZones, h)
	r.UpstreamProxy = resolveUpstreamProxy(cfg.Defaults.Network.Get().UpstreamProxy, ws.Network.Get().UpstreamProxy)
	if r.UpstreamProxy != nil {
		r.UpstreamDirectWarnings = upstreamDirectWarnings(name, r.UpstreamProxy, r.NetworkRules)
	}
	r.InternalZones = resolveInternalZones(cfg.Defaults.Network.Get().InternalZones, ws.Network.Get().InternalZones, r.AllowedHosts)
	snapshots, err := config.MergeSnapshots(cfg.Defaults.Snapshots, ws.Snapshots)
	if err != nil {
		return nil, fmt.Errorf("merge snapshots for workspace %s: %w", name, err)
	}
	r.Snapshots = snapshots

	slog.Debug("workspace resolved", "name", name, "port", r.Port, "paths", len(paths))

	return r, nil
}

// resolveAgent returns the harness of ws, its own agent, the default one or
// agent.Default, and its settings. A custom agent is the built-in agent it
// is derived from under its own name. Each setting comes from the first
// agents table that sets it: the workspace's and the defaults' table of the
// agent, then those of the built-in agent a custom agent is derived from.
// The harness installs the version the settings select. Mounts are the
// tables' mounts in merge order: the built-in agent's defaults and
// workspace tables, then a custom agent's own. Profile is only taken from
// the agent's own tables.
func resolveAgent(cfg *config.Config, ws config.Workspace) (agent.Harness, config.AgentSettings, error) {
	name := cmp.Or(ws.Agent, cfg.Defaults.Agent, agent.Default)
	tables := []config.AgentSettings{ws.Agents[name], cfg.Defaults.Agents[name]}
	h, ok := agent.Lookup(name)
	if !ok {
		from := cmp.Or(tables[0].From, tables[1].From)
		if h, ok = agent.Lookup(from); !ok {
			return agent.Harness{}, config.AgentSettings{}, fmt.Errorf("unknown agent %q: must be one of %s or a custom agent defined under agents", name, strings.Join(agent.Names(), ", "))
		}
		h.Name = name
		tables = append(tables, ws.Agents[from], cfg.Defaults.Agents[from])
	}
	var settings config.AgentSettings
	for _, t := range tables {
		if settings.Install == nil {
			settings.Install = t.Install
		}
		if settings.Args == nil {
			settings.Args = t.Args
		}
		if settings.ImportConfig == nil {
			settings.ImportConfig = t.ImportConfig
		}
		if settings.ImportConfigExtra == nil {
			settings.ImportConfigExtra = t.ImportConfigExtra
		}
		if settings.DefaultArgs == nil {
			settings.DefaultArgs = t.DefaultArgs
		}
		settings.Version = cmp.Or(settings.Version, t.Version)
	}
	for _, t := range slices.Backward(tables) {
		settings.Mounts = append(settings.Mounts, t.Mounts...)
	}
	settings.Profile = cmp.Or(tables[0].Profile, tables[1].Profile)
	h.Version = cmp.Or(settings.Version, h.Version)
	if settings.DefaultArgs != nil {
		h.DefaultArgs = slices.Clone(settings.DefaultArgs)
	}
	if h.ClaudeBypass() {
		h.Env = append(slices.Clone(h.Env), agent.ClaudeBypassEnv)
		// Background sessions skip the bypass prompt only when the user
		// settings say so; set it unless they already do.
		h.StateDefaults = append(slices.Clone(h.StateDefaults), agent.StateDefault{File: agentstate.ClaudeUserSettings, Key: "skipDangerousModePermissionPrompt", Value: "true"})
	}
	h, err := h.WithImportConfig(settings.ImportConfig, settings.ImportConfigExtra)
	if err != nil {
		return agent.Harness{}, config.AgentSettings{}, fmt.Errorf("agents.%s: %w", name, err)
	}
	return h, settings, nil
}

// resolveNetworkRules combines [defaults.network.rules],
// [workspaces.<ws>.network.rules], migrated legacy settings, and the "agent"
// rule. The rule allows the built-in endpoints of a single-provider agent
// h; a multi-provider agent gets agent_endpoints, the workspace's list, else
// the defaults' list, and no agent rule without a non-empty list.
func resolveNetworkRules(cfg *config.Config, ws config.Workspace, allowedHosts, allowedNetworks, blockedZones []string, h agent.Harness) []config.NetworkRule {
	dn, wn := cfg.Defaults.Network.Get(), ws.Network.Get()
	var rules []config.NetworkRule
	rules = append(rules, cloneNetworkRules(dn.Rules)...)
	rules = append(rules, cloneNetworkRules(wn.Rules)...)
	if len(allowedHosts) > 0 {
		rules = append(rules, config.NetworkRule{Name: "legacy", Allow: slices.Clone(allowedHosts), Proto: config.RuleProtoAny})
	}
	if len(allowedNetworks) > 0 {
		rules = append(rules, config.NetworkRule{Name: "legacy", Allow: slices.Clone(allowedNetworks), Proto: config.RuleProtoAny})
	}
	if len(blockedZones) > 0 {
		deny := make([]string, 0, len(blockedZones)*2)
		for _, z := range blockedZones {
			z = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(z)), ".")
			if z != "" {
				deny = append(deny, z, "*."+z)
			}
		}
		if len(deny) > 0 {
			rules = append(rules, config.NetworkRule{Name: "legacy", Deny: deny, Proto: config.RuleProtoAny})
		}
	}
	endpoints := h.Endpoints
	if h.ExplicitEndpoints {
		endpoints = dn.AgentEndpoints
		if wn.AgentEndpoints != nil {
			endpoints = wn.AgentEndpoints
		}
	}
	if len(endpoints) > 0 {
		rules = append(rules, config.NetworkRule{
			Name:  "agent",
			Allow: slices.Clone(endpoints),
			Proto: config.RuleProtoTCP,
			Ports: []config.RulePort{"443"},
		})
	}
	return rules
}

// cloneNetworkRules copies rules including their http tables, so a resolved
// workspace never aliases the loaded config.
func cloneNetworkRules(rules []config.NetworkRule) []config.NetworkRule {
	out := slices.Clone(rules)
	for i := range out {
		if h := out[i].HTTP; h != nil {
			out[i].HTTP = &config.HTTPMatch{Methods: slices.Clone(h.Methods), Paths: slices.Clone(h.Paths)}
		}
		if l := out[i].Log; l != nil {
			out[i].Log = new(bool)
			*out[i].Log = *l
		}
	}
	return out
}

// InspectsHTTP reports whether any network rule has an http table, which
// makes the broker decrypt matching TLS traffic with the workspace inspection
// CA.
func (r *Resolved) InspectsHTTP() bool {
	return slices.ContainsFunc(r.NetworkRules, func(rule config.NetworkRule) bool { return rule.HTTP != nil })
}

// HasQuietRules reports whether any network rule sets log = false, which
// makes the broker mark the events the rule decides.
func (r *Resolved) HasQuietRules() bool {
	return slices.ContainsFunc(r.NetworkRules, func(rule config.NetworkRule) bool { return rule.Quiet() })
}

// resolveInternalZones merges the [defaults.network] and workspace
// internal_zones with the names of legacy allowed_hosts (see
// config.LegacyHostZones).
func resolveInternalZones(defaults, workspace, allowedHosts []string) []string {
	var zones []string
	for _, z := range slices.Concat(defaults, workspace) {
		zones = append(zones, config.NormalizeInternalZone(z))
	}
	legacy, _ := config.LegacyHostZones(allowedHosts) // skipped names only lose private answers
	return mergeUnique(zones, legacy)
}

// mergeUnique returns a followed by the entries of b not already present.
func mergeUnique(a, b []string) []string {
	out := make([]string, 0, len(a)+len(b))
	seen := make(map[string]bool, len(a)+len(b))
	for _, v := range append(append([]string{}, a...), b...) {
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}

// FlattenSecrets converts a single [<scope>.secrets] block into the ordering
// Resolve produces. Callers that display one scope in isolation (jailoc config)
// share that ordering, so the codebase has exactly one definition of secret
// order.
func FlattenSecrets(secrets config.Secrets) []ResolvedSecret {
	collected := make(map[string]ResolvedSecret, len(secrets.Env)+len(secrets.File))
	collectSecrets(collected, secrets)

	return sortedSecrets(collected)
}

func mergeSecrets(defaults, overrides config.Secrets) []ResolvedSecret {
	merged := make(map[string]ResolvedSecret, len(defaults.Env)+len(defaults.File)+len(overrides.Env)+len(overrides.File))
	collectSecrets(merged, defaults)
	collectSecrets(merged, overrides)

	return sortedSecrets(merged)
}

// collectSecrets folds one scope's secrets into dst, keyed by name. A later
// call overwrites an earlier one: that is how a workspace entry replaces the
// default of the same name, including when the two use different destination
// sub-tables. Within a single scope a name cannot appear in both sub-tables
// and non-empty TTL strings are valid durations — config.validateSecretsBlock
// enforces both before Resolve runs.
func collectSecrets(dst map[string]ResolvedSecret, secrets config.Secrets) {
	for name, secret := range secrets.Env {
		var ttl time.Duration
		if secret.TTL != "" {
			ttl, _ = time.ParseDuration(secret.TTL)
		}
		dst[name] = ResolvedSecret{Name: name, Kind: SecretKindEnv, FromEnv: secret.FromEnv, FromFile: secret.FromFile, FromCommand: secret.FromCommand, TTL: ttl}
	}
	for name, secret := range secrets.File {
		var ttl time.Duration
		if secret.TTL != "" {
			ttl, _ = time.ParseDuration(secret.TTL)
		}
		dst[name] = ResolvedSecret{Name: name, Kind: SecretKindFile, FromEnv: secret.FromEnv, FromFile: secret.FromFile, FromCommand: secret.FromCommand, TTL: ttl}
	}
}

// sortedSecrets sorts by Name across both destination sub-tables, so callers
// can use Resolved.Secrets without re-sorting.
func sortedSecrets(secrets map[string]ResolvedSecret) []ResolvedSecret {
	if len(secrets) == 0 {
		return nil
	}

	names := make([]string, 0, len(secrets))
	for name := range secrets {
		names = append(names, name)
	}
	sort.Strings(names)

	resolved := make([]ResolvedSecret, 0, len(names))
	for _, name := range names {
		resolved = append(resolved, secrets[name])
	}

	return resolved
}

func dedupEnvByKeyLastWins(entries []string) []string {
	if len(entries) == 0 {
		return nil
	}

	orderedKeys := make([]string, 0, len(entries))
	seenKeys := make(map[string]bool, len(entries))
	latestByKey := make(map[string]string, len(entries))

	for _, entry := range entries {
		key, _, _ := strings.Cut(entry, "=")
		if !seenKeys[key] {
			orderedKeys = append(orderedKeys, key)
			seenKeys[key] = true
		}
		latestByKey[key] = entry
	}

	result := make([]string, 0, len(orderedKeys))
	for _, key := range orderedKeys {
		result = append(result, latestByKey[key])
	}

	return result
}

func ResolveFromCWD(cfg *config.Config, cwd string) (*Resolved, string, error) {
	// best are the workspaces whose matching path is the deepest.
	var best []string
	var bestMatchedPath string
	var bestSegments int

	for _, name := range workspaceNames(cfg) {
		ws := cfg.Workspaces[name]
		for _, raw := range ws.Paths {
			expanded, err := expandPath(raw)
			if err != nil {
				continue
			}
			p, err := filepath.Abs(expanded)
			if err != nil || !pathMatchesCWD(p, cwd) {
				continue
			}
			switch segments := pathSegments(p); {
			case len(best) == 0 || segments > bestSegments:
				best, bestMatchedPath, bestSegments = []string{name}, p, segments
			case segments == bestSegments && !slices.Contains(best, name):
				best = append(best, name)
			}
		}
	}

	switch {
	case len(best) == 0:
		return nil, "", fmt.Errorf("%w: directory %q", ErrNoMatch, cwd)
	case len(best) > 1:
		return nil, "", fmt.Errorf("directory %s matches workspaces %s; choose one with -w", cwd, strings.Join(best, ", "))
	}

	resolved, err := Resolve(cfg, best[0])
	if err != nil {
		return nil, "", fmt.Errorf("resolve workspace %q: %w", best[0], err)
	}

	return resolved, bestMatchedPath, nil
}

func PortForWorkspace(cfg *config.Config, name string) int {
	names := workspaceNames(cfg)
	for i, wsName := range names {
		if wsName == name {
			return BasePort + i
		}
	}
	return -1
}

func MatchesCWD(ws *Resolved, cwd string) bool {
	if ws == nil {
		return false
	}
	for _, p := range ws.Paths {
		if pathMatchesCWD(p, cwd) {
			return true
		}
	}
	return false
}

// pathSegments returns the number of non-empty segments in a filepath.
// For example, "/a/b/c" returns 3, "/a/bb" returns 2, "/" returns 0.
func pathSegments(p string) int {
	trimmed := strings.Trim(p, string(filepath.Separator))
	if trimmed == "" {
		return 0
	}
	return len(strings.Split(trimmed, string(filepath.Separator)))
}

func pathMatchesCWD(base, cwd string) bool {
	if base == "" {
		return false
	}
	sep := string(filepath.Separator)
	p := base
	if !strings.HasSuffix(p, sep) {
		p += sep
	}
	return strings.HasPrefix(cwd+sep, p) || cwd == strings.TrimSuffix(p, sep)
}

func workspaceNames(cfg *config.Config) []string {
	if cfg == nil {
		return nil
	}
	names := make([]string, 0, len(cfg.Workspaces))
	for name := range cfg.Workspaces {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func expandPath(path string) (string, error) {
	if !strings.HasPrefix(path, "~") {
		return path, nil
	}

	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("expand home dir: %w", err)
	}

	return filepath.Join(home, path[1:]), nil
}

func boolWithOverride(defaultVal bool, override *bool) bool {
	if override != nil {
		return *override
	}
	return defaultVal
}

func boolPtrWithDefault(defaultVal *bool, override *bool, fallback bool) bool {
	if override != nil {
		return *override
	}
	if defaultVal != nil {
		return *defaultVal
	}
	return fallback
}

func caBundleWithDefault(defaultVal, override *config.CABundle) config.CABundle {
	if override != nil {
		return *override
	}
	if defaultVal != nil {
		return *defaultVal
	}
	return config.AutomaticCABundle()
}

func floatWithDefault(defaultVal *float64, override *float64, fallback float64) float64 {
	if override != nil {
		return *override
	}
	if defaultVal != nil {
		return *defaultVal
	}
	return fallback
}

func stringWithDefault(defaultVal *string, override *string, fallback string) string {
	if override != nil {
		return *override
	}
	if defaultVal != nil {
		return *defaultVal
	}
	return fallback
}

// Desktop is the resolved [desktop] table of a workspace.
type Desktop struct {
	// Enable runs the desktop in the VM.
	Enable bool
	// Chrome adds Google Chrome to the desktop; it implies Enable.
	Chrome bool
	// ChromeVersion is the exact Chrome version of the image layer: the
	// configured one or config.DefaultChromeVersion. Empty without Chrome.
	ChromeVersion string
}

// resolveDesktop merges the workspace desktop table over the defaults one.
func resolveDesktop(defaults, ws config.Desktop) Desktop {
	enable, chrome := config.ResolveDesktop(defaults, ws)
	d := Desktop{Enable: enable, Chrome: chrome}
	if chrome {
		d.ChromeVersion = cmp.Or(ws.ChromeVersion, defaults.ChromeVersion, config.DefaultChromeVersion)
	}
	return d
}

// resolveProxy returns the proxy routes sorted by name, resolving each route's
// Auth from the route override, the workspace proxy.auth, [defaults.proxy].auth,
// or false, and its Redirect (https_redirect) the same way with true as the final default.
// The desktop route is reserved: it exists only when the desktop is enabled and
// always targets the desktop web port, inheriting the effective default auth and redirect.
func resolveProxy(def config.ProxyDefaults, tbl config.ProxyTable, desktop bool) []ProxyRoute {
	desktopRoute := desktopProxyRoute(def, tbl)
	defaultAuth, defaultRedirect := desktopRoute.Auth, desktopRoute.Redirect
	routes := make([]ProxyRoute, 0, len(tbl.Routes)+1)
	for name, r := range tbl.Routes {
		if name == config.DesktopRouteName {
			continue
		}
		auth := defaultAuth
		if r.Auth != nil {
			auth = *r.Auth
		}
		redirect := defaultRedirect
		if r.Redirect != nil {
			redirect = *r.Redirect
		}
		routes = append(routes, ProxyRoute{Name: name, Port: r.Port, Auth: auth, Redirect: redirect})
	}
	if desktop {
		routes = append(routes, desktopRoute)
	}
	slices.SortFunc(routes, func(a, b ProxyRoute) int { return cmp.Compare(a.Name, b.Name) })
	return routes
}

// DesktopProxyRoute resolves the built-in route for a running desktop, even
// when the workspace's next boot has it disabled.
func DesktopProxyRoute(cfg *config.Config, name string) ProxyRoute {
	return desktopProxyRoute(cfg.Defaults.Proxy.Get(), cfg.Workspaces[name].Proxy.Get())
}

func desktopProxyRoute(def config.ProxyDefaults, tbl config.ProxyTable) ProxyRoute {
	return ProxyRoute{Name: config.DesktopRouteName, Port: config.DesktopWebPort,
		Auth: boolPtrWithDefault(def.Auth, tbl.Auth, false), Redirect: boolPtrWithDefault(def.Redirect, tbl.Redirect, true)}
}
