package config

import (
	"bytes"
	"cmp"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/compose-spec/compose-go/v2/format"
	"github.com/pelletier/go-toml/v2/unstable/edit"
	"github.com/seznam/jailoc/internal/agent"
)

const (
	defaultConfigContent = `# jailoc configuration
# See: https://github.com/seznam/jailoc

# Keys that detach from an agent session, like tmux: Ctrl-b, then d.
# detach_keys = "ctrl-b,d"

[base]
# dockerfile = ""
# ubuntu_mirror = "http://cz.archive.ubuntu.com/ubuntu"  # Ubuntu archive of the embedded images

[defaults]
# agent = "opencode"  # opencode (OpenCode 2), opencode1, opencode2, claude, copilot, omo, pi, agy, vibe, freehand or an agent defined under agents
# image = ""
# env = ["KEY=VALUE"]
# env_file = ["/path/to/.env"]
# mounts = ["~/.config/opencode:/home/agent/.config/opencode:rw"]
# ssh_auth_sock = false  # forward host $SSH_AUTH_SOCK into the VM
# gpg_agent = false  # forward host GPG agent into the VM
# git_config = true  # copy host Git configuration read-only
# git_config_keys = ["user.*", "alias.*"]  # Git variables git_config copies (default: identity, signing, aliases, common settings)
# import_agent_config = true  # read-only copy of the agent's host configuration (CLAUDE.md, ~/.config/opencode, ...)
# enable_docker = false  # run an isolated Docker daemon inside the VM
# ca_bundle = true  # true: auto-detect SSL_CERT_FILE/NIX_SSL_CERT_FILE; false: disabled; string: custom bundle path
# cpu = 2.0  # virtual CPU cores per workspace VM
# memory = "4g"  # RAM limit per workspace VM
# docker_disk = "20g"  # Docker data disk (enable_docker), can only grow
# state_disk = "10g"  # agent state disk (state.img), can only grow
# cache_disk = "20g"  # persistent ~/.cache disk (cache.img), can only grow
# tmp_storage = "ram"  # /tmp backing: ram or disk
# tmp_size = "1g"  # /tmp size (disk: at least 16m)
# tmp_ttl = "8h"  # remove /tmp entries unused for this long; "0" never cleans up
# timezone = "UTC"  # time zone in the VM; omitted: the host's zone
# notifications = "auto"  # attached OpenCode sessions: auto, native, osc or off

# [defaults.desktop]  # restart to apply
# enable = false  # run a desktop in the VM, served at https://desktop.<workspace>.jailoc.local
# chrome = false  # add Google Chrome to the desktop; agents reach it over CDP at $JAILOC_CHROME_CDP (needs enable)
# chrome_version = "158.0.8127.107"  # exact Chrome version instead of the pinned one (needs chrome)

[defaults.network]
# ipv6 = false  # true: give the VM IPv6 connectivity (public destinations only)
# dns = "9.9.9.9"
# internal_zones = ["internal.example.com"]  # DNS zones whose names may resolve to private addresses
# Model and auth endpoints OpenCode, OmO and pi may reach (rule=agent, TCP 443);
# keep only the providers you use. Claude Code, Copilot CLI and Antigravity
# always reach their own endpoints.
agent_endpoints = [
  "api.anthropic.com",
  "api.openai.com",
  "auth.openai.com",
  "chatgpt.com",
  "generativelanguage.googleapis.com",
  "oauth2.googleapis.com",
  "api.githubcopilot.com",
  "*.githubcopilot.com",
  "openrouter.ai",
  "opencode.ai",
  "*.opencode.ai",
]

[[defaults.network.rules]]
name = "dev-deps"
allow = [
  # GitHub & GitLab
  "github.com",
  "api.github.com",
  "codeload.github.com",
  "*.githubusercontent.com",
  "ghcr.io",
  "gitlab.com",
  # Node.js / Bun
  "registry.npmjs.org",
  "registry.yarnpkg.com",
  "nodejs.org",
  "bun.sh",
  # Python
  "pypi.org",
  "files.pythonhosted.org",
  "astral.sh",
  # Go
  "proxy.golang.org",
  "sum.golang.org",
  "storage.googleapis.com",
  "go.dev",
  "dl.google.com",
  # Rust
  "crates.io",
  "*.crates.io",
  "static.rust-lang.org",
  # Container registries
  "*.docker.io",
  "*.docker.com",
  "quay.io",
  "gcr.io",
  "*.gcr.io",
  "mcr.microsoft.com",
  "*.data.mcr.microsoft.com",
  # Linux package mirrors (Ubuntu / Debian / Alpine) and Nix
  "*.ubuntu.com",
  "ppa.launchpadcontent.net",
  "deb.debian.org",
  "security.debian.org",
  "dl-cdn.alpinelinux.org",
  "cache.nixos.org",
  "channels.nixos.org",
  "releases.nixos.org",
]

# [[defaults.network.rules]]
# name = "no-paste"
# deny = ["pastebin.com", "gist.github.com", "*.ngrok.io"]

# An http table narrows a rule to matching requests. The broker then decrypts
# TLS to these hosts with a per-workspace CA that the VM trusts (agents that
# pin certificates or bring their own CA store break; leave those hosts out).
# [[defaults.network.rules]]
# name = "github-readonly"
# allow = ["api.github.com"]
# http.methods = ["GET", "HEAD"]   # "*" or omitted = any method
# http.paths = ["/repos/seznam/*"]   # "*" = one segment, "**" = the rest; omitted = any path

# [defaults.secrets.env.MY_TOKEN]
#   from_env = "HOST_ENV_VAR"   # exported in the VM as env var MY_TOKEN
# [defaults.secrets.file.MY_FILE]
#   from_file = "/path/to/secret"  # written to /run/secrets/MY_FILE
# [defaults.agents.claude]
#   install = true      # false: the image provides the agent binary
#   version = "2.1.318" # npm version installed instead of the pinned one
#   args = []           # appended to every agent start
#   mounts = [":/home/agent/.agents"]  # merged over the agent's built-in mounts; ":/path" removes one
#   profile = "work"    # state shared across workspaces, one running VM at a time; false: emptied on every start
# [defaults.agents.claude-opus]  # a custom agent: agent = "claude-opus"
#   from = "claude"     # built-in agent it is derived from
#   args = ["--model", "opus"]

[workspaces.default]
paths = []
# agent = "opencode"  # opencode (OpenCode 2), opencode1, opencode2, claude, copilot, omo, pi, agy, vibe, freehand or an agent defined under agents
# image = ""
# env = ["KEY=VALUE"]
# env_file = ["/path/to/.env"]
# mounts = ["~/.config/opencode:/home/agent/.config/opencode:rw"]
# build_context = ""
# dockerfile = ""
# ssh_auth_sock = false  # forward host $SSH_AUTH_SOCK into the VM
# gpg_agent = false  # forward host GPG agent into the VM
# git_config = true  # copy host Git configuration read-only
# git_config_keys = ["user.*", "alias.*"]  # Git variables git_config copies (default: identity, signing, aliases, common settings)
# import_agent_config = true  # read-only copy of the agent's host configuration (CLAUDE.md, ~/.config/opencode, ...)
# enable_docker = false  # run an isolated Docker daemon inside the VM
# ca_bundle = true  # omitted: inherit defaults; true/false/string: override
# cpu = 2.0  # virtual CPU cores per workspace VM
# memory = "4g"  # RAM limit per workspace VM
# docker_disk = "20g"  # Docker data disk (enable_docker), can only grow
# state_disk = "10g"  # agent state disk (state.img), can only grow
# cache_disk = "20g"  # persistent ~/.cache disk (cache.img), can only grow
# tmp_storage = "ram"  # /tmp backing: ram or disk
# tmp_size = "1g"  # /tmp size (disk: at least 16m)
# tmp_ttl = "8h"  # remove /tmp entries unused for this long; "0" never cleans up
# timezone = "UTC"  # time zone in the VM; omitted: the host's zone
# notifications = "auto"  # attached OpenCode sessions: auto, native, osc or off

# [workspaces.default.desktop]  # omitted fields inherit [defaults.desktop] (restart to apply)
# enable = false
# chrome = false
# chrome_version = "158.0.8127.107"

# [workspaces.default.proxy]  # guest web services served at https://<name>.<workspace>.jailoc.local ("desktop" is reserved)
# app = 3000
# admin = { port = 8080, auth = true }

# [workspaces.default.network]
# ipv6 = false
# dns = "9.9.9.9"
# agent_endpoints = ["api.anthropic.com"]  # OpenCode/OmO/pi; replaces [defaults.network] agent_endpoints
# [[workspaces.default.network.rules]]
# name = "internet"
# allow = ["*"]  # explicit opt-in to the whole public internet
# [workspaces.default.secrets.env.MY_TOKEN]
#   from_env = "HOST_ENV_VAR"   # exported in the VM as env var MY_TOKEN
# [workspaces.default.secrets.env.GH_TOKEN]
#   from_command = "gh auth token"  # run on the host; its output becomes GH_TOKEN
# [workspaces.default.secrets.file.MY_FILE]
#   from_file = "/path/to/secret"  # written to /run/secrets/MY_FILE
`
)

// Workspace backends. BackendVM boots the workspace image as a per-workspace
// virtual machine behind the jailoc network broker and runs the agent directly
// in it; it is the only backend. BackendDocker is the jailoc v1 Docker Compose
// backend: configurations naming it are rejected with a pointer to
// `jailoc migrate`.
const (
	BackendDocker = "docker"
	BackendVM     = "vm"
)

var workspaceNameRe = regexp.MustCompile(`^[a-z0-9-]+$`)

var validMemory = regexp.MustCompile(`^[1-9][0-9]*[kmgKMG]?$`)

// validTimeZone matches an IANA time zone name such as UTC or Europe/Prague.
var validTimeZone = regexp.MustCompile(`^[A-Za-z0-9_+-]+(/[A-Za-z0-9_+-]+)*$`)

// secretNameRe excludes dots so a secret name can never be confused with a path
// segment when it becomes /run/secrets/<name> in the guest.
var secretNameRe = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

// envVarNameRe is the exact POSIX shell identifier grammar. It is stricter than
// validateEnvEntries (which only guards the KEY=VALUE shape) because env
// secret names are exported verbatim into the session environment in the VM.
var envVarNameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// reservedEnvKeys are the session variables jailoc sets itself. The
// variables of the agent harnesses are reserved too, see reservedEnvKey.
var reservedEnvKeys = map[string]bool{
	"NODE_USE_SYSTEM_CA": true,
	"SSH_AUTH_SOCK":      true,
	"JAILOC":             true,
	"JAILOC_WORKSPACE":   true,
	"JAILOC_CHROME_CDP":  true,
}

// reservedEnvKey reports whether jailoc or an agent harness sets key.
func reservedEnvKey(key string) bool {
	if reservedEnvKeys[key] {
		return true
	}
	for _, h := range agent.All() {
		if key == h.TUIPlugin.Env() {
			return true
		}
		for _, kv := range h.Env {
			if k, _, _ := strings.Cut(kv, "="); k == key {
				return true
			}
		}
	}
	return false
}

var forbiddenMountPrefixes = []string{
	"/home/agent",
	"/usr",
	"/etc",
	"/var",
	"/bin",
	"/sbin",
	"/lib",
	"/lib64",
	"/opt",
	"/root",
	"/proc",
	"/sys",
	"/dev",
	"/run",
	"/tmp",
	"/certs",
}

// forbiddenMountContainerPrefixes lists container-side mount destinations that must not be overridden.
// Unlike forbiddenMountPrefixes (used for workspace paths), this does NOT include /home/agent,
// because mounts intentionally target /home/agent/... subpaths (e.g. the default OC mounts).
var forbiddenMountContainerPrefixes = []string{
	"/",
	"/usr",
	"/etc",
	"/var",
	"/bin",
	"/sbin",
	"/lib",
	"/lib64",
	"/opt",
	"/root",
	"/proc",
	"/sys",
	"/dev",
	"/run",
	"/tmp",
	"/certs",
}

// forbiddenMountHostPath is a host path that mounts and snapshots must not
// share, with why it is protected and a hint on what to do instead.
type forbiddenMountHostPath struct {
	path   string
	reason string
	hint   string
}

var forbiddenMountHostPaths = []forbiddenMountHostPath{
	{path: "/", reason: "is the host root filesystem"},
	{path: "/boot", reason: "is a host system directory"},
	{path: "/dev", reason: "is a host system directory"},
	{path: "/etc", reason: "is a host system directory"},
	{path: "/private", reason: "is a host system directory"},
	{path: "/proc", reason: "is a host system directory"},
	{path: "/sys", reason: "is a host system directory"},
	{path: "/run", reason: "is a host system directory"},
	{path: "/var", reason: "is a host system directory"},
	{path: "~/.ssh", reason: "holds credentials", hint: "set ssh_auth_sock = true to forward the SSH agent; the keys stay on the host"},
	{path: "~/.gnupg", reason: "holds credentials", hint: "set gpg_agent = true to forward the GPG agent; the keys stay on the host"},
	{path: "~/.aws", reason: "holds credentials", hint: fileSecretHint("aws-credentials", "~/.aws/credentials", "AWS_SHARED_CREDENTIALS_FILE")},
	{path: "~/.azure", reason: "holds credentials", hint: fileSecretHint("<NAME>", "<file the tool needs>", "")},
	{path: "~/.config/gcloud", reason: "holds credentials", hint: fileSecretHint("gcloud-credentials", "~/.config/gcloud/application_default_credentials.json", "GOOGLE_APPLICATION_CREDENTIALS")},
	{path: "~/.config/gh", reason: "holds credentials", hint: "deliver a token as an env secret instead:\n\n" +
		"  [workspaces.<name>.secrets.env.GH_TOKEN]\n" +
		"  from_command = \"gh auth token\""},
	{path: "~/.docker", reason: "holds credentials", hint: fileSecretHint("docker-config", "~/.docker/config.json", "") +
		"\n\nDocker reads config.json from a directory, so copy it in the VM after every VM start: mkdir -p ~/.docker && cp -f /run/secrets/docker-config ~/.docker/config.json"},
	{path: "~/.kube", reason: "holds credentials", hint: fileSecretHint("kubeconfig", "~/.kube/config", "KUBECONFIG")},
	{path: "~/.netrc", reason: "holds credentials", hint: fileSecretHint("netrc", "~/.netrc", "NETRC")},
	{path: "~/.config/jailoc", reason: "holds the jailoc configuration", hint: "keep directories shared with a workspace outside ~/.config/jailoc (for example ~/.config/<name>), or set profile on the agent to share its state across workspaces"},
	{path: "~/.cache/jailoc-vm", reason: "holds jailoc VM state and keys", hint: "keep directories shared with a workspace outside ~/.cache/jailoc-vm"},
	{path: "~/.local/share/jailoc", reason: "holds the jailoc proxy CA key", hint: "keep directories shared with a workspace outside ~/.local/share/jailoc"},
}

// fileSecretHint describes the file secret that delivers one credential file
// instead of mounting its directory, and the env entry that points tools at
// it when envVar is set.
func fileSecretHint(name, from, envVar string) string {
	hint := "deliver only the file the agent needs as a file secret:\n\n" +
		"  [workspaces.<name>.secrets.file." + name + "]\n" +
		"  from_file = \"" + from + "\"\n\n" +
		"The guest reads it from /run/secrets/" + name + " (tmpfs, never written to disk)."
	if envVar != "" {
		hint += "\nPoint tools at it with env = [\"" + envVar + "=/run/secrets/" + name + "\"]."
	}
	return hint
}

// AgentSettings is an [<scope>.agents.<name>] table: settings of the agent
// harness name, used when the workspace runs it. A name that is not a
// built-in agent defines a custom agent derived from the built-in From.
type AgentSettings struct {
	// From is the built-in agent a custom agent is derived from.
	From string `toml:"from,omitempty"`
	// Install adds the built-in image layer that installs the harness;
	// false leaves it to the workspace image. Unset means true.
	Install *bool `toml:"install,omitempty"`
	// Version is the npm or release version of the harness the image layer
	// installs instead of the version pinned by jailoc.
	Version string `toml:"version,omitempty"`
	// Args are appended to every start of the agent. An empty list is kept
	// when the configuration is written back: it clears the defaults' args,
	// which an omitted list inherits.
	Args []string `toml:"args"`
	// DefaultArgs replace the harness's built-in default flags (for example
	// the ones that skip permission prompts); flags jailoc requires stay.
	// An empty list is kept when the configuration is written back: it
	// removes the built-in defaults, which an omitted list keeps.
	DefaultArgs []string `toml:"default_args"`
	// Mounts are merged by guest path over the harness mounts, before the
	// [defaults] and workspace mounts.
	Mounts []string `toml:"mounts,omitempty"`
	// ImportConfig are the host configuration files and directories of the
	// agent that import_agent_config copies into the guest: ~/ paths whose
	// elements may be path.Match patterns, each naming or lying inside the
	// harness's configuration files. Unset copies the built-in list; an empty
	// list, kept when the configuration is written back, copies nothing.
	ImportConfig []string `toml:"import_config"`
	// ImportConfigExtra are entries in the form of ImportConfig that
	// import_agent_config copies in addition to ImportConfig, or to the
	// built-in list when ImportConfig is unset. An empty list, kept when the
	// configuration is written back, overrides the list of a broader table.
	ImportConfigExtra []string `toml:"import_config_extra"`
	// Profile selects where the harness keeps its state. Unset keeps it per
	// workspace; a custom agent does not inherit it from its From.
	Profile *Profile `toml:"profile,omitempty"`
}

type Mount struct {
	Host      string
	Container string
	Mode      string
}

// Secret is one [<scope>.secrets.<env|file>.<NAME>] entry. The sub-table it
// lives in decides the destination; exactly one From* field decides the
// source. FromEnv names the host env var the value is read from, FromFile the
// absolute host path, FromCommand a command run on the host with /bin/sh -c
// whose standard output is the value. TTL caches FromCommand output in the
// host keychain for that duration. The tags carry omitempty so a whole-config
// TOML re-encode never injects empty source keys into a user's config.
type Secret struct {
	FromEnv     string `toml:"from_env,omitempty"`
	FromFile    string `toml:"from_file,omitempty"`
	FromCommand string `toml:"from_command,omitempty"`
	TTL         string `toml:"ttl,omitempty"`
}

// Secrets is a whole [<scope>.secrets] block. The sub-table a secret lives in
// decides its destination, so env-vs-file is structural, not a validated XOR.
type Secrets struct {
	Env  map[string]Secret `toml:"env,omitempty"`
	File map[string]Secret `toml:"file,omitempty"`
}

type Config struct {
	Mode         string               `toml:"mode,omitempty"`
	PasswordMode string               `toml:"password_mode,omitempty"`
	DetachKeys   string               `toml:"detach_keys,omitempty"`
	Base         BaseConfig           `toml:"base,omitempty"`
	VM           VMConfig             `toml:"vm,omitempty"`
	Proxy        ProxyConfig          `toml:"proxy,omitempty"`
	Defaults     Defaults             `toml:"defaults,omitempty"`
	Workspaces   map[string]Workspace `toml:"workspaces"`

	// unknown holds the keys of the file jailoc does not know; they are
	// ignored.
	unknown []string
}

// UnknownKeys returns the keys in the configuration file that jailoc does not
// know and ignores, without the keys nested under them.
func (c *Config) UnknownKeys() []string {
	return c.unknown
}

// VMConfig locates the host runtime of the vm backend. Empty fields use
// platform defaults.
type VMConfig struct {
	Runner string `toml:"runner,omitempty"`
	LibDir string `toml:"lib_dir,omitempty"`
	// Builder selects where workspace images are built: BuilderAuto (host
	// Docker when usable, otherwise a builder VM), BuilderDocker or
	// BuilderVM. Empty means BuilderAuto.
	Builder string `toml:"builder,omitempty"`
	// BuilderDisk is the size of the Docker data disk of the shared builder
	// VM, like docker_disk. Empty means "20g". Workspaces with isolated_build
	// size their own builder with docker_disk instead.
	BuilderDisk string `toml:"builder_disk,omitempty"`
}

// Image builders of the VM backend.
const (
	BuilderAuto   = "auto"
	BuilderDocker = "docker"
	BuilderVM     = "vm"
)

type BaseConfig struct {
	Dockerfile string `toml:"dockerfile,omitempty"`
	// UbuntuMirror replaces the Ubuntu archive in the apt sources of the
	// embedded images, for example "http://archive.ubuntu.com/ubuntu".
	UbuntuMirror string `toml:"ubuntu_mirror,omitempty"`
}

type Defaults struct {
	Backend           string                   `toml:"backend,omitempty"`
	Agent             string                   `toml:"agent,omitempty"`
	Agents            map[string]AgentSettings `toml:"agents,omitempty"`
	Env               []string                 `toml:"env,omitempty"`
	EnvFile           []string                 `toml:"env_file,omitempty"`
	Mounts            []string                 `toml:"mounts,omitempty"`
	Snapshots         []string                 `toml:"snapshots,omitempty"`
	AllowedHosts      []string                 `toml:"allowed_hosts,omitempty"`
	AllowedNetworks   []string                 `toml:"allowed_networks,omitempty"`
	Secrets           Secrets                  `toml:"secrets,omitempty"`
	Image             string                   `toml:"image,omitempty"`
	BuildContext      string                   `toml:"build_context,omitempty"`
	SSHAuthSock       bool                     `toml:"ssh_auth_sock,omitempty"`
	GPGAgent          bool                     `toml:"gpg_agent,omitempty"`
	GitConfig         *bool                    `toml:"git_config,omitempty"`
	GitConfigKeys     []string                 `toml:"git_config_keys"`
	ImportAgentConfig *bool                    `toml:"import_agent_config,omitempty"`
	CPU               *float64                 `toml:"cpu,omitempty"`
	Memory            *string                  `toml:"memory,omitempty"`
	DockerDisk        *string                  `toml:"docker_disk,omitempty"`
	StateDisk         *string                  `toml:"state_disk,omitempty"`
	CacheDisk         *string                  `toml:"cache_disk,omitempty"`
	TmpStorage        *string                  `toml:"tmp_storage,omitempty"`
	TmpSize           *string                  `toml:"tmp_size,omitempty"`
	TmpTTL            *string                  `toml:"tmp_ttl,omitempty"`
	TimeZone          *string                  `toml:"timezone,omitempty"`
	// Notifications is how attached sessions notify about the agent: one of
	// the Notifications* values; empty means NotificationsAuto.
	Notifications string         `toml:"notifications,omitempty"`
	ExposePort    *bool          `toml:"expose_port,omitempty"`
	EnableDocker  *bool          `toml:"enable_docker,omitempty"`
	Desktop       *Desktop       `toml:"desktop,omitempty"`
	Proxy         *ProxyDefaults `toml:"proxy,omitempty"`
	Network       *Network       `toml:"network,omitempty"`
	// LegacyEnableDesktop is the deprecated enable_desktop: it stands in for an
	// unset desktop.enable, and `jailoc migrate` moves it to [defaults.desktop].
	LegacyEnableDesktop *bool `toml:"enable_desktop,omitempty"`
	// Legacy network settings, moved to Network; `jailoc migrate` moves them.
	LegacyFilteredDNS     *bool      `toml:"filtered_dns,omitempty"`
	LegacyDNSUpstream     string     `toml:"dns_upstream,omitempty"`
	LegacyDNSBlockedZones []string   `toml:"dns_blocked_zones,omitempty"`
	CABundle              *CABundle  `toml:"ca_bundle,omitempty"`
	IsolatedBuild         *bool      `toml:"isolated_build,omitempty"`
	ProtectGit            *bool      `toml:"protect_git,omitempty"`
	Ports                 []Port     `toml:"ports,omitempty"`
	HostPorts             []HostPort `toml:"host_ports,omitempty"`
	// Binaries are https downloads installed into /usr/local/bin of the guest.
	// A workspace list merges over the defaults list by binary name.
	Binaries []Binary `toml:"binaries,omitempty"`
}

type Workspace struct {
	Backend           string                   `toml:"backend,omitempty"`
	Agent             string                   `toml:"agent,omitempty"`
	Agents            map[string]AgentSettings `toml:"agents,omitempty"`
	Paths             []string                 `toml:"paths,omitempty"`
	Mounts            []string                 `toml:"mounts,omitempty"`
	Snapshots         []string                 `toml:"snapshots,omitempty"`
	AllowedHosts      []string                 `toml:"allowed_hosts,omitempty"`
	AllowedNetworks   []string                 `toml:"allowed_networks,omitempty"`
	Env               []string                 `toml:"env,omitempty"`
	EnvFile           []string                 `toml:"env_file,omitempty"`
	Secrets           Secrets                  `toml:"secrets,omitempty"`
	BuildContext      string                   `toml:"build_context,omitempty"`
	Dockerfile        string                   `toml:"dockerfile,omitempty"`
	Image             string                   `toml:"image,omitempty"`
	SSHAuthSock       *bool                    `toml:"ssh_auth_sock,omitempty"`
	GPGAgent          *bool                    `toml:"gpg_agent,omitempty"`
	GitConfig         *bool                    `toml:"git_config,omitempty"`
	GitConfigKeys     []string                 `toml:"git_config_keys"`
	ImportAgentConfig *bool                    `toml:"import_agent_config,omitempty"`
	CPU               *float64                 `toml:"cpu,omitempty"`
	Memory            *string                  `toml:"memory,omitempty"`
	DockerDisk        *string                  `toml:"docker_disk,omitempty"`
	StateDisk         *string                  `toml:"state_disk,omitempty"`
	CacheDisk         *string                  `toml:"cache_disk,omitempty"`
	TmpStorage        *string                  `toml:"tmp_storage,omitempty"`
	TmpSize           *string                  `toml:"tmp_size,omitempty"`
	TmpTTL            *string                  `toml:"tmp_ttl,omitempty"`
	TimeZone          *string                  `toml:"timezone,omitempty"`
	// Notifications overrides the [defaults] notifications when set.
	Notifications string   `toml:"notifications,omitempty"`
	ExposePort    *bool    `toml:"expose_port,omitempty"`
	EnableDocker  *bool    `toml:"enable_docker,omitempty"`
	Desktop       *Desktop `toml:"desktop,omitempty"`
	Network       *Network `toml:"network,omitempty"`
	// LegacyEnableDesktop is the deprecated enable_desktop: it stands in for an
	// unset desktop.enable, and `jailoc migrate` moves it to
	// [workspaces.<name>.desktop].
	LegacyEnableDesktop *bool `toml:"enable_desktop,omitempty"`
	// Legacy network settings, moved to Network; `jailoc migrate` moves them.
	LegacyFilteredDNS     *bool      `toml:"filtered_dns,omitempty"`
	LegacyDNSUpstream     string     `toml:"dns_upstream,omitempty"`
	LegacyDNSBlockedZones []string   `toml:"dns_blocked_zones,omitempty"`
	CABundle              *CABundle  `toml:"ca_bundle,omitempty"`
	IsolatedBuild         *bool      `toml:"isolated_build,omitempty"`
	ProtectGit            *bool      `toml:"protect_git,omitempty"`
	Ports                 []Port     `toml:"ports,omitempty"`
	HostPorts             []HostPort `toml:"host_ports,omitempty"`
	// Binaries are https downloads installed into /usr/local/bin of the guest.
	// A workspace list merges over the defaults list by binary name.
	Binaries []Binary `toml:"binaries,omitempty"`
	// Proxy maps a proxy route name to the guest port (and optional auth)
	// it serves, reachable at https://<name>.<workspace>.jailoc.local.
	Proxy *ProxyTable `toml:"proxy,omitempty"`
	// Services are programs the workspace VM keeps running.
	Services []Service `toml:"services,omitempty"`
}

// Network is a [<scope>.network] table: the guest network of a workspace.
// Unset workspace fields inherit the [defaults.network] values.
type Network struct {
	// IPv6 gives the guest IPv6 connectivity; unset means IPv4 only.
	IPv6 *bool `toml:"ipv6,omitempty"`
	// DNS is the optional upstream DNS resolver IPv4 address.
	DNS string `toml:"dns,omitempty"`
	// InternalZones are the DNS zones trusted to answer with private
	// addresses. The broker drops a private address from any other answer, so
	// DNS for an allowed name cannot open the user's network (rebinding).
	InternalZones []string `toml:"internal_zones,omitempty"`
	// Rules are the allow/deny egress rules of the scope.
	Rules []NetworkRule `toml:"rules,omitempty"`
	// AgentEndpoints are the host names of the "agent" rule that allows a
	// multi-provider agent (OpenCode, OmO, pi) to reach its model and auth
	// endpoints on TCP port 443. A workspace list replaces the defaults list.
	// Unset or empty means no agent rule. Single-provider agents ignore it and
	// get their built-in endpoints. No omitempty, so an empty list is written
	// back.
	AgentEndpoints []string `toml:"agent_endpoints"`
	// UpstreamProxy sends allowed egress through an HTTP proxy. A workspace
	// table replaces the whole defaults table.
	UpstreamProxy *UpstreamProxy `toml:"upstream_proxy,omitempty"`
	// Legacy fields migrated in memory with a deprecation warning.
	FilteredDNS     *bool    `toml:"filtered_dns,omitempty"`
	DNSUpstream     string   `toml:"dns_upstream,omitempty"`
	DNSBlockedZones []string `toml:"dns_blocked_zones"`
}

// Get returns the settings of a network table, or no settings when the table
// is absent. The table is a pointer so that a table holding only an empty
// list is still written back.
func (n *Network) Get() Network {
	if n == nil {
		return Network{}
	}
	return *n
}

// LegacyNetwork lists the network settings set outside the network table.
func LegacyNetwork(filteredDNS *bool, dnsUpstream string, dnsBlockedZones []string) []string {
	var out []string
	if filteredDNS != nil {
		out = append(out, "filtered_dns")
	}
	if dnsUpstream != "" {
		out = append(out, "dns_upstream")
	}
	if dnsBlockedZones != nil {
		out = append(out, "dns_blocked_zones")
	}
	return out
}

// PathEnv names the environment variable that sets the configuration file.
const PathEnv = "JAILOC_CONFIG"

// pathOverride is the configuration file set with --config; it wins over
// PathEnv.
var pathOverride string

// SetPath makes path the configuration file instead of PathEnv or the
// default ~/.config/jailoc/config.toml.
func SetPath(path string) {
	pathOverride = path
}

// customPath returns the absolute configuration file set with --config or
// PathEnv, or "" for the default one.
func customPath() string {
	p := cmp.Or(pathOverride, os.Getenv(PathEnv))
	if p == "" {
		return ""
	}
	// Both fail only without a home or working directory; the path is then
	// used as given and loading it reports the problem.
	if expanded, err := ExpandPath(p); err == nil {
		p = expanded
	}
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	return p
}

// ConfigDir is the directory of the configuration file, which also holds
// the per-workspace files under workspaces/<name>/.
func ConfigDir() string {
	return filepath.Dir(ConfigPath())
}

func ConfigPath() string {
	if p := customPath(); p != "" {
		return p
	}
	return defaultConfigPath()
}

func defaultConfigPath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return "~/.config/jailoc/config.toml"
	}

	return filepath.Join(home, ".config", "jailoc", "config.toml")
}

func Load() (*Config, error) {
	configPath := ConfigPath()
	slog.Debug("loading config", "path", configPath)

	// Only the default file is created when missing: a missing file set
	// explicitly is more likely a typo than a new configuration.
	if customPath() != "" {
		if _, err := os.Stat(configPath); os.IsNotExist(err) {
			return nil, fmt.Errorf("config file %q (from --config or %s) does not exist", configPath, PathEnv)
		}
	}

	cfg, err := loadFrom(configPath, true)
	if err != nil {
		return nil, err
	}

	slog.Debug("config loaded", "workspaces", len(cfg.Workspaces))

	return cfg, nil
}

func LoadFrom(path string) (*Config, error) {
	return loadFrom(path, false)
}

func loadFrom(path string, defaultPath bool) (*Config, error) {
	if _, err := os.Stat(path); err != nil {
		if os.IsNotExist(err) {
			if defaultPath {
				if err := CreateDefault(); err != nil {
					return nil, fmt.Errorf("create default config: %w", err)
				}
			} else {
				if err := createDefaultAt(path); err != nil {
					return nil, fmt.Errorf("create default config at %q: %w", path, err)
				}
			}

			cfg, err := decode(path)
			if err != nil {
				return nil, fmt.Errorf("decode auto-created config at %q: %w", path, err)
			}

			return cfg, nil
		}

		return nil, fmt.Errorf("stat config %q: %w", path, err)
	}

	cfg, err := decode(path)
	if err != nil {
		return nil, fmt.Errorf("decode config at %q: %w", path, err)
	}

	if err := validate(cfg, path); err != nil {
		return nil, fmt.Errorf("validate config at %q: %w", path, err)
	}
	return cfg, nil
}

func decode(path string) (*Config, error) {
	var cfg Config
	md, err := toml.DecodeFile(path, &cfg)
	if err != nil {
		return nil, fmt.Errorf("parse TOML %q: %w", path, err)
	}
	cfg.unknown = unknownKeys(md.Undecoded())
	if cfg.Workspaces == nil {
		cfg.Workspaces = map[string]Workspace{}
	}

	return &cfg, nil
}

// unknownKeys returns the keys of undecoded that no other undecoded key
// contains.
func unknownKeys(undecoded []toml.Key) []string {
	var out []string
	for _, k := range undecoded {
		nested := slices.ContainsFunc(undecoded, func(p toml.Key) bool {
			return len(p) < len(k) && slices.Equal(p, k[:len(p)])
		})
		if !nested {
			out = append(out, k.String())
		}
	}
	return out
}

// ReadRaw decodes path without validation or path expansion, for tools
// that rewrite the configuration.
func ReadRaw(path string) (*Config, error) {
	return decode(path)
}

// Encode returns cfg as TOML.
func Encode(cfg *Config) ([]byte, error) {
	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(cfg); err != nil {
		return nil, fmt.Errorf("encode config: %w", err)
	}
	return buf.Bytes(), nil
}

// WriteRaw encodes cfg to path atomically. Comments in the previous file are
// not preserved.
func WriteRaw(path string, cfg *Config) error {
	data, err := Encode(cfg)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".config-*.toml")
	if err != nil {
		return fmt.Errorf("create temporary config: %w", err)
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write config: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("write config: %w", err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("replace config: %w", err)
	}
	return nil
}

// ValidateCopy checks that cfg survives an encode/decode round trip and
// passes validation, without modifying cfg.
func ValidateCopy(cfg *Config) error {
	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(cfg); err != nil {
		return fmt.Errorf("encode config: %w", err)
	}
	var copied Config
	if _, err := toml.Decode(buf.String(), &copied); err != nil {
		return fmt.Errorf("decode config: %w", err)
	}
	if copied.Workspaces == nil {
		copied.Workspaces = map[string]Workspace{}
	}
	return Validate(&copied)
}

func CreateDefault() error {
	return createDefaultAt(ConfigPath())
}

func createDefaultAt(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return fmt.Errorf("create config directory for %q: %w", path, err)
	}

	if err := os.WriteFile(path, []byte(defaultConfigContent), 0o600); err != nil {
		return fmt.Errorf("write default config to %q: %w", path, err)
	}

	return nil
}

func validateDockerfileSource(value, fieldName string) error {
	// Empty string is allowed (optional field)
	if value == "" {
		return nil
	}

	// Absolute local paths are allowed
	if filepath.IsAbs(value) {
		return nil
	}

	// Tilde paths (home directory) are allowed
	if strings.HasPrefix(value, "~") {
		return nil
	}

	// HTTP and HTTPS URLs are allowed
	if strings.HasPrefix(value, "http://") || strings.HasPrefix(value, "https://") {
		u, err := url.Parse(value)
		if err != nil || u.Host == "" {
			scheme := ""
			if err == nil {
				scheme = u.Scheme
			}
			return fmt.Errorf("%s: invalid URL %q, scheme must be http or https (got %q)", fieldName, value, scheme)
		}
		return nil
	}

	// Anything else is invalid
	return fmt.Errorf("%s: must be an absolute path, ~ home path, or HTTP(S) URL, got %q", fieldName, value)
}

// validateUbuntuMirror checks that value, when set, is an HTTP URL of an
// Ubuntu archive without a query or fragment. HTTPS fails in the embedded
// images: their first apt-get update runs before ca-certificates is
// installed, and apt verifies the archive with its GPG signatures anyway. The
// embedded Dockerfiles put it
// into a sed replacement, so the characters sed treats specially there are
// rejected too.
func validateUbuntuMirror(value string) error {
	if value == "" {
		return nil
	}
	u, err := url.Parse(value)
	if err == nil && u.Scheme == "https" {
		return fmt.Errorf("base: invalid ubuntu_mirror %q: must use http, the embedded images have no CA certificates before their first apt-get install (apt verifies packages with the archive's GPG signatures)", value)
	}
	if err != nil || u.Scheme != "http" || u.Host == "" {
		return fmt.Errorf("base: invalid ubuntu_mirror %q: must be an http URL with a host", value)
	}
	if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.ContainsAny(value, "?#&\\ \t\n\"'") {
		return fmt.Errorf("base: invalid ubuntu_mirror %q: must not contain a query, fragment, whitespace, quotes, '&' or '\\'", value)
	}
	return nil
}

func validateEnvEntries(entries []string, context string) error {
	for _, entry := range entries {
		key, _, hasEq := strings.Cut(entry, "=")
		if !hasEq {
			return fmt.Errorf("%s: invalid env entry %q: must be in KEY=VALUE format", context, entry)
		}
		if key == "" {
			return fmt.Errorf("%s: invalid env entry %q: key must not be empty", context, entry)
		}
		if reservedEnvKey(key) {
			return fmt.Errorf("%s: env key %q is reserved and cannot be overridden", context, key)
		}
	}
	return nil
}

func validateEnvFiles(paths []string, context string) error {
	for _, p := range paths {
		if !filepath.IsAbs(p) {
			return fmt.Errorf("%s: env_file path %q must be absolute", context, p)
		}
		if _, err := os.Stat(p); err != nil {
			if os.IsNotExist(err) {
				return fmt.Errorf("%s: env_file %q does not exist", context, p)
			}
			return fmt.Errorf("%s: env_file %q: %w", context, p, err)
		}
		entries, err := ParseEnvFile(p)
		if err != nil {
			return fmt.Errorf("%s: %w", context, err)
		}
		if err := validateEnvEntries(entries, fmt.Sprintf("%s: env_file %q", context, p)); err != nil {
			return err
		}
	}
	return nil
}

func validateEnvVarName(name string) error {
	if !envVarNameRe.MatchString(name) {
		return fmt.Errorf("invalid environment variable name %q: must match ^[A-Za-z_][A-Za-z0-9_]*$", name)
	}
	return nil
}

func validateSecretFile(path string) error {
	if !filepath.IsAbs(path) {
		return fmt.Errorf("file path %q must be absolute", path)
	}
	return nil
}

// reservedSecretEnvName reports env var names an env secret must never claim:
// jailoc sets them itself, and HOME or PATH secrets would break every session.
func reservedSecretEnvName(name string) bool {
	return reservedEnvKey(name) || name == "HOME" || name == "PATH"
}

type secretDest int

const (
	destEnv secretDest = iota
	destFile
)

func validateSecret(name string, secret Secret, dest secretDest, context string) error {
	destLabel := "file"
	if dest == destEnv {
		destLabel = "env"
		if err := validateEnvVarName(name); err != nil {
			return fmt.Errorf("%s: env secret %q: %w", context, name, err)
		}
		if reservedSecretEnvName(name) {
			return fmt.Errorf("%s: env secret %q: name is reserved and cannot be overridden", context, name)
		}
	} else if !secretNameRe.MatchString(name) {
		return fmt.Errorf("%s: file secret %q: invalid name: must match [a-zA-Z0-9_-]+", context, name)
	}

	sources := 0
	for _, s := range []string{secret.FromEnv, secret.FromFile, secret.FromCommand} {
		if s != "" {
			sources++
		}
	}
	if sources != 1 {
		return fmt.Errorf("%s: %s secret %q: exactly one of \"from_env\", \"from_file\" or \"from_command\" must be set", context, destLabel, name)
	}
	if secret.FromCommand != "" && strings.TrimSpace(secret.FromCommand) == "" {
		return fmt.Errorf("%s: %s secret %q: \"from_command\" must not be blank", context, destLabel, name)
	}
	if secret.FromEnv != "" {
		if err := validateEnvVarName(secret.FromEnv); err != nil {
			return fmt.Errorf("%s: %s secret %q: \"from_env\": %w", context, destLabel, name, err)
		}
	}
	if secret.FromFile != "" {
		if err := validateSecretFile(secret.FromFile); err != nil {
			return fmt.Errorf("%s: %s secret %q: %w", context, destLabel, name, err)
		}
	}
	if secret.TTL != "" {
		if secret.FromCommand == "" {
			return fmt.Errorf("%s: %s secret %q: \"ttl\" is only valid with \"from_command\"", context, destLabel, name)
		}
		d, err := time.ParseDuration(secret.TTL)
		if err != nil || d <= 0 {
			return fmt.Errorf("%s: %s secret %q: invalid ttl %q: must be a positive duration such as \"15m\" or \"1h\"", context, destLabel, name, secret.TTL)
		}
	}
	return nil
}

func validateSecretsBlock(secrets Secrets, context string) error {
	for _, name := range slices.Sorted(maps.Keys(secrets.Env)) {
		if _, ok := secrets.File[name]; ok {
			return fmt.Errorf("%s: secret %q: declared in both \"secrets.env\" and \"secrets.file\": a name may live in only one", context, name)
		}
	}

	for _, name := range slices.Sorted(maps.Keys(secrets.Env)) {
		if err := validateSecret(name, secrets.Env[name], destEnv, context); err != nil {
			return err
		}
	}

	for _, name := range slices.Sorted(maps.Keys(secrets.File)) {
		if err := validateSecret(name, secrets.File[name], destFile, context); err != nil {
			return err
		}
	}

	return nil
}

func expandSecretsBlockFiles(secrets *Secrets) error {
	if secrets == nil {
		return nil
	}

	for _, secretMap := range []map[string]Secret{secrets.Env, secrets.File} {
		for _, name := range slices.Sorted(maps.Keys(secretMap)) {
			secret := secretMap[name]
			if secret.FromFile == "" {
				continue
			}
			expanded, err := ExpandPath(secret.FromFile)
			if err != nil {
				return fmt.Errorf("expand secret file %q: %w", secret.FromFile, err)
			}
			secret.FromFile = expanded
			secretMap[name] = secret
		}
	}

	return nil
}

func ParseMount(spec string) (Mount, error) {
	// Handle removal specs (e.g. ":/container" or ":/container:ro").
	// format.ParseVolume rejects empty source sections.
	if strings.HasPrefix(spec, ":") {
		return parseRemovalMount(spec)
	}

	vol, err := format.ParseVolume(spec)
	if err != nil {
		return Mount{}, fmt.Errorf("invalid mount spec %q: %w", spec, err)
	}

	// ParseVolume accepts single-component specs as anonymous volumes;
	// jailoc requires both host and container.
	if vol.Source == "" || vol.Target == "" {
		return Mount{}, fmt.Errorf("invalid mount spec %q: expected host:container[:mode]", spec)
	}

	host := vol.Source
	container := vol.Target

	// ParseVolume silently drops unknown mode options. Re-validate from the
	// raw spec to reject anything other than ro/rw.
	mode := rawMode(spec, host, container)
	if mode == "" {
		mode = "rw"
	}
	if mode != "ro" && mode != "rw" {
		return Mount{}, fmt.Errorf("invalid mount spec %q: mode must be ro or rw", spec)
	}

	if host != "" {
		expandedHost, err := ExpandPath(host)
		if err != nil {
			return Mount{}, fmt.Errorf("expand mount host path %q: %w", host, err)
		}
		if !filepath.IsAbs(expandedHost) {
			return Mount{}, fmt.Errorf("invalid mount spec %q: host path %q must be an absolute path or ~ home path", spec, host)
		}
	}

	container = expandGuestPath(container)
	if !strings.HasPrefix(container, "/") {
		return Mount{}, fmt.Errorf("invalid mount spec %q: container path %q must be absolute (start with /)", spec, container)
	}

	return Mount{Host: host, Container: container, Mode: mode}, nil
}

// parseRemovalMount handles mount specs with empty host (e.g. ":/container")
// that override an inherited mount by removing it.
func parseRemovalMount(spec string) (Mount, error) {
	rest := spec[1:]
	parts := strings.SplitN(rest, ":", 2)
	container := parts[0]
	mode := "rw"
	if len(parts) == 2 {
		mode = parts[1]
	}

	if mode != "ro" && mode != "rw" {
		return Mount{}, fmt.Errorf("invalid mount spec %q: mode must be ro or rw", spec)
	}

	container = expandGuestPath(container)
	if !strings.HasPrefix(container, "/") {
		return Mount{}, fmt.Errorf("invalid mount spec %q: container path %q must be absolute (start with /)", spec, container)
	}

	return Mount{Host: "", Container: container, Mode: mode}, nil
}

// rawMode extracts the raw mode string from a mount spec, given the source and
// target parsed by format.ParseVolume. Returns "" if no mode was specified.
func rawMode(spec, source, target string) string {
	prefix := source + ":" + target
	if !strings.HasPrefix(spec, prefix) {
		return ""
	}
	rest := spec[len(prefix):]
	if len(rest) > 0 && rest[0] == ':' {
		return rest[1:]
	}
	return ""
}

// ValidateWorkspacePath rejects an expanded workspace path that is a
// guest-internal directory or a protected host path (see
// forbiddenMountHostPaths), including the home directory and the host root.
func ValidateWorkspacePath(p string) error {
	return validateWorkspacePathWithConfig(p, "")
}

func validateWorkspacePathWithConfig(p string, extraCfgPaths ...string) error {
	// Relative paths resolve against the working directory, as
	// workspace.Resolve does, so they can't bypass the checks below.
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	for _, prefix := range forbiddenMountPrefixes {
		if p == prefix || strings.HasPrefix(p, prefix+"/") {
			return fmt.Errorf("path %q conflicts with container-internal directory %q", p, prefix)
		}
	}
	return validateSharedHostPath(p, "", "path", extraCfgPaths...)
}

func validateMountHostPath(host, context string, extraCfgPaths ...string) error {
	return validateSharedHostPath(host, context, "mount host path", extraCfgPaths...)
}

// validateSharedHostPath rejects a host directory shared with the VM (a mount
// source or a workspace path) that is, contains or links to a protected path.
func validateSharedHostPath(host, context, kind string, extraCfgPaths ...string) error {
	if host == "" {
		return nil
	}

	expandedHost, err := ExpandPath(host)
	if err != nil {
		return withContext(context, fmt.Errorf("expand %s %q: %w", kind, host, err))
	}
	// Relative paths resolve against the working directory, as
	// workspace.Resolve does.
	cleanHost, err := filepath.Abs(expandedHost)
	if err != nil {
		return withContext(context, fmt.Errorf("resolve absolute %s %q: %w", kind, expandedHost, err))
	}
	// A missing path has nothing to resolve: only the literal check applies.
	realHost, _ := filepath.EvalSymlinks(cleanHost)

	for _, forbidden := range forbiddenMountHostPaths {
		expandedForbidden, err := ExpandPath(forbidden.path)
		if err != nil {
			return withContext(context, fmt.Errorf("expand forbidden mount host path %q: %w", forbidden.path, err))
		}

		cleanForbidden := filepath.Clean(expandedForbidden)
		// Sharing a parent of a home-directory entry (~/.config, ~/.cache, ~)
		// would expose it as well. System paths are exempt: every host path
		// is under /.
		home := strings.HasPrefix(forbidden.path, "~")
		shown := fmt.Sprintf("%q", cleanHost)
		inside, contains := mountOverlap(cleanHost, cleanForbidden, home)
		// Home entries are also compared after resolving symlinks, so a
		// symlink to ~/.ssh or a dotfiles directory that ~/.ssh links into is
		// caught. System paths are not: on macOS /tmp, /var and /etc resolve
		// into the forbidden /private.
		if home && !inside && !contains && realHost != "" {
			if realForbidden, err := filepath.EvalSymlinks(cleanForbidden); err == nil {
				inside, contains = mountOverlap(realHost, realForbidden, true)
				shown = fmt.Sprintf("%q (resolves to %q)", cleanHost, realHost)
			}
		}

		var why string
		switch {
		case inside:
			why = fmt.Sprintf("%s %s", forbidden.path, forbidden.reason)
		case contains:
			why = fmt.Sprintf("it contains %s, which %s", forbidden.path, forbidden.reason)
		default:
			continue
		}
		if forbidden.hint != "" {
			why += "; " + forbidden.hint
		}
		return withContext(context, fmt.Errorf("%s %s is forbidden because %s", kind, shown, why))
	}
	cfgFiles := append([]string{customPath(), defaultConfigPath()}, extraCfgPaths...)
	for _, cfgFile := range cfgFiles {
		if cfgFile == "" {
			continue
		}
		if expandedCfg, err := ExpandPath(cfgFile); err == nil {
			cfgFile = expandedCfg
		}
		if absCfg, err := filepath.Abs(cfgFile); err == nil {
			cfgFile = absCfg
		}
		cleanCfg := filepath.Clean(cfgFile)
		shown := fmt.Sprintf("%q", cleanHost)
		inside, contains := mountOverlap(cleanHost, cleanCfg, true)
		if !inside && !contains {
			if realCfg, err := filepath.EvalSymlinks(cleanCfg); err == nil {
				targetHost := cleanHost
				if realHost != "" {
					targetHost = realHost
					shown = fmt.Sprintf("%q (resolves to %q)", cleanHost, realHost)
				}
				inside, contains = mountOverlap(targetHost, realCfg, true)
			} else if info, lerr := os.Lstat(cleanCfg); lerr == nil && info.Mode()&os.ModeSymlink != 0 {
				return withContext(context, fmt.Errorf("configuration file %q is a symbolic link that cannot be resolved: %w", cleanCfg, err))
			}
		}
		if inside || contains {
			return withContext(context, fmt.Errorf("%s %s is forbidden because it contains %s, which holds the jailoc configuration; keep directories shared with a workspace outside the configuration directory", kind, shown, cleanCfg))
		}
	}

	return nil
}

func withContext(context string, err error) error {
	if context == "" {
		return err
	}
	return fmt.Errorf("%s: %w", context, err)
}

// mountOverlap reports whether host equals or lies inside forbidden, and,
// when parents count, whether host contains forbidden.
func mountOverlap(host, forbidden string, parents bool) (inside, contains bool) {
	sep := string(os.PathSeparator)
	inside = host == forbidden || strings.HasPrefix(host, forbidden+sep)
	// host+sep is "//" for the root, which prefixes no clean path.
	contains = parents && host != forbidden && (host == sep || strings.HasPrefix(forbidden, host+sep))
	return inside, contains
}

func formatMount(m Mount) string {
	return fmt.Sprintf("%s:%s:%s", m.Host, m.Container, m.Mode)
}

func MergeMounts(layers ...[]string) ([]string, error) {
	return mergeMounts(false, layers...)
}

// MergeSnapshots merges snapshot layers like MergeMounts, but keeps removal
// entries (empty host path) so they can remove built-in default snapshots
// when the VM snapshots are assembled.
func MergeSnapshots(layers ...[]string) ([]string, error) {
	return mergeMounts(true, layers...)
}

func mergeMounts(keepRemovals bool, layers ...[]string) ([]string, error) {
	if len(layers) == 0 {
		return nil, nil
	}

	orderedContainers := make([]string, 0)
	seenContainers := make(map[string]bool)
	byContainer := make(map[string]Mount)

	for _, layer := range layers {
		for _, spec := range layer {
			m, err := ParseMount(spec)
			if err != nil {
				return nil, fmt.Errorf("parse mount spec %q: %w", spec, err)
			}

			expandedHost := m.Host
			if m.Host != "" {
				expanded, err := ExpandPath(m.Host)
				if err != nil {
					return nil, fmt.Errorf("expand mount host path %q: %w", m.Host, err)
				}
				expandedHost = expanded
			}

			if !seenContainers[m.Container] {
				seenContainers[m.Container] = true
				orderedContainers = append(orderedContainers, m.Container)
			}

			if m.Host == "" {
				if keepRemovals {
					byContainer[m.Container] = Mount{
						Container: m.Container,
						Mode:      "ro",
					}
				} else {
					delete(byContainer, m.Container)
				}
				continue
			}

			byContainer[m.Container] = Mount{
				Host:      expandedHost,
				Container: m.Container,
				Mode:      m.Mode,
			}
		}
	}

	merged := make([]string, 0, len(byContainer))
	for _, container := range orderedContainers {
		m, ok := byContainer[container]
		if !ok {
			continue
		}
		merged = append(merged, formatMount(m))
	}

	return merged, nil
}

func Validate(cfg *Config) error {
	return validate(cfg)
}

func validate(cfg *Config, extraCfgPaths ...string) error {
	if cfg == nil {
		return fmt.Errorf("config is nil")
	}

	if cfg.Workspaces == nil {
		cfg.Workspaces = map[string]Workspace{}
	}

	switch {
	case cfg.Mode != "":
		return v1Setting("mode")
	case cfg.PasswordMode != "":
		return v1Setting("password_mode")
	case cfg.Defaults.ExposePort != nil:
		return v1Setting("defaults: expose_port")
	}
	if cfg.DetachKeys != "" {
		if _, err := ParseDetachKeys(cfg.DetachKeys); err != nil {
			return err
		}
	}

	if err := validateAgent(cfg.Defaults.Agent, cfg.Defaults.Agents, nil, extraCfgPaths...); err != nil {
		return fmt.Errorf("defaults: %w", err)
	}
	if err := validateGitConfigKeys(cfg.Defaults.GitConfigKeys); err != nil {
		return fmt.Errorf("defaults: %w", err)
	}
	if err := validateBackend(cfg.Defaults.Backend); err != nil {
		return fmt.Errorf("defaults: %w", err)
	}
	switch cfg.VM.Builder {
	case "", BuilderAuto, BuilderDocker, BuilderVM:
	default:
		return fmt.Errorf("vm: invalid builder %q: must be %q, %q, %q, or empty (%s)", cfg.VM.Builder, BuilderAuto, BuilderDocker, BuilderVM, BuilderAuto)
	}
	if cfg.VM.BuilderDisk != "" && !validMemory.MatchString(cfg.VM.BuilderDisk) {
		return fmt.Errorf("vm: invalid builder_disk format %q: must be a positive integer optionally followed by k, m, or g (e.g. \"20g\", \"51200m\")", cfg.VM.BuilderDisk)
	}
	for _, p := range []*string{&cfg.VM.Runner, &cfg.VM.LibDir} {
		if *p == "" {
			continue
		}
		expanded, err := ExpandPath(*p)
		if err != nil {
			return fmt.Errorf("vm: expand path %q: %w", *p, err)
		}
		if !filepath.IsAbs(expanded) {
			return fmt.Errorf("vm: path %q must be absolute", *p)
		}
		*p = expanded
	}

	if err := cfg.Proxy.validate(); err != nil {
		return err
	}

	if err := validateDockerfileSource(cfg.Base.Dockerfile, "base dockerfile"); err != nil {
		return err
	}
	if err := validateUbuntuMirror(cfg.Base.UbuntuMirror); err != nil {
		return err
	}

	if strings.HasPrefix(cfg.Base.Dockerfile, "~") {
		expanded, err := ExpandPath(cfg.Base.Dockerfile)
		if err != nil {
			return fmt.Errorf("expand base dockerfile %q: %w", cfg.Base.Dockerfile, err)
		}
		cfg.Base.Dockerfile = expanded
	}

	if err := validateEnvEntries(cfg.Defaults.Env, "defaults"); err != nil {
		return err
	}

	for i, p := range cfg.Defaults.EnvFile {
		expanded, err := ExpandPath(p)
		if err != nil {
			return fmt.Errorf("defaults: expand env_file path %q: %w", p, err)
		}
		cfg.Defaults.EnvFile[i] = expanded
	}

	if err := validateEnvFiles(cfg.Defaults.EnvFile, "defaults"); err != nil {
		return err
	}

	if err := expandSecretsBlockFiles(&cfg.Defaults.Secrets); err != nil {
		return fmt.Errorf("defaults: %w", err)
	}

	if err := validateSecretsBlock(cfg.Defaults.Secrets, "defaults"); err != nil {
		return err
	}

	if err := expandUpstreamProxyPaths(cfg.Defaults.Network.Get().UpstreamProxy); err != nil {
		return fmt.Errorf("defaults: %w", err)
	}

	for i, spec := range cfg.Defaults.Mounts {
		m, err := ParseMount(spec)
		if err != nil {
			return fmt.Errorf("defaults: %w", err)
		}

		expandedHost, err := ExpandPath(m.Host)
		if err != nil {
			return fmt.Errorf("defaults: expand mount host path %q: %w", m.Host, err)
		}

		m.Host = expandedHost
		m.Container = filepath.Clean(m.Container)
		if !strings.HasPrefix(m.Container, "/") {
			return fmt.Errorf("defaults: mount container path %q must be absolute (start with /)", m.Container)
		}

		for _, prefix := range forbiddenMountContainerPrefixes {
			if m.Container == prefix || strings.HasPrefix(m.Container, prefix+"/") {
				return fmt.Errorf("defaults: mount container path %q is not allowed (conflicts with container-internal directory %q)", m.Container, prefix)
			}
		}

		if err := validateMountHostPath(m.Host, "defaults", extraCfgPaths...); err != nil {
			return err
		}

		cfg.Defaults.Mounts[i] = formatMount(m)
	}

	for i, spec := range cfg.Defaults.Snapshots {
		normalized, err := normalizeSnapshot(spec, "defaults", extraCfgPaths...)
		if err != nil {
			return err
		}
		cfg.Defaults.Snapshots[i] = normalized
	}
	if err := validatePorts(cfg.Defaults.Ports); err != nil {
		return fmt.Errorf("defaults: %w", err)
	}
	if err := validateHostPorts(cfg.Defaults.HostPorts); err != nil {
		return fmt.Errorf("defaults: %w", err)
	}
	if _, err := validateBinaries(cfg.Defaults.Binaries, false); err != nil {
		return fmt.Errorf("defaults: %w", err)
	}

	if cfg.Defaults.CPU != nil && (*cfg.Defaults.CPU <= 0 || math.IsNaN(*cfg.Defaults.CPU) || math.IsInf(*cfg.Defaults.CPU, 0)) {
		return fmt.Errorf("defaults: cpu must be a finite number greater than 0")
	}
	if cfg.Defaults.Memory != nil && !validMemory.MatchString(*cfg.Defaults.Memory) {
		return fmt.Errorf("defaults: invalid memory format %q: must be a positive integer optionally followed by k, m, or g (e.g. \"4g\", \"512m\")", *cfg.Defaults.Memory)
	}
	if cfg.Defaults.DockerDisk != nil && !validMemory.MatchString(*cfg.Defaults.DockerDisk) {
		return fmt.Errorf("defaults: invalid docker_disk format %q: must be a positive integer optionally followed by k, m, or g (e.g. \"20g\", \"51200m\")", *cfg.Defaults.DockerDisk)
	}
	if cfg.Defaults.StateDisk != nil && !validMemory.MatchString(*cfg.Defaults.StateDisk) {
		return fmt.Errorf("defaults: invalid state_disk format %q: must be a positive integer optionally followed by k, m, or g (e.g. \"10g\", \"10240m\")", *cfg.Defaults.StateDisk)
	}
	if cfg.Defaults.CacheDisk != nil && !validMemory.MatchString(*cfg.Defaults.CacheDisk) {
		return fmt.Errorf("defaults: invalid cache_disk format %q: must be a positive integer optionally followed by k, m, or g (e.g. \"20g\", \"20480m\")", *cfg.Defaults.CacheDisk)
	}
	if _, err := ResolveTmp(cfg.Defaults, Workspace{}); err != nil {
		return fmt.Errorf("defaults: %w", err)
	}
	if cfg.Defaults.TimeZone != nil && !validTimeZone.MatchString(*cfg.Defaults.TimeZone) {
		return fmt.Errorf("defaults: invalid timezone %q: must be a time zone name such as \"UTC\" or \"Europe/Prague\"", *cfg.Defaults.TimeZone)
	}
	if err := validateNotifications(cfg.Defaults.Notifications); err != nil {
		return fmt.Errorf("defaults: %w", err)
	}
	if err := movedToNetwork("[defaults]", cfg.Defaults.LegacyFilteredDNS, cfg.Defaults.LegacyDNSUpstream, cfg.Defaults.LegacyDNSBlockedZones); err != nil {
		return err
	}
	if err := legacyEnableDesktop("defaults.desktop", cfg.Defaults.Desktop, cfg.Defaults.LegacyEnableDesktop); err != nil {
		return err
	}
	dd := cfg.Defaults.DesktopSettings()
	if err := validateDesktop("defaults", dd, explicitTrue(nil, dd.Enable), explicitTrue(nil, dd.Chrome)); err != nil {
		return err
	}
	for _, cidr := range cfg.Defaults.AllowedNetworks {
		if _, _, err := net.ParseCIDR(cidr); err != nil {
			return fmt.Errorf("defaults: invalid CIDR %q: %w", cidr, err)
		}
	}
	dn := cfg.Defaults.Network.Get()
	if err := validateDNS(cmp.Or(dn.DNS, dn.DNSUpstream), dn.DNSBlockedZones); err != nil {
		return fmt.Errorf("defaults: %w", err)
	}
	if err := validateNetworkRules(dn.Rules, "defaults"); err != nil {
		return err
	}
	if err := validateAgentEndpoints(dn.AgentEndpoints, "defaults"); err != nil {
		return err
	}
	if err := validateInternalZones(dn.InternalZones, "defaults"); err != nil {
		return err
	}
	if err := validateUpstreamProxyScope(dn.UpstreamProxy, "defaults"); err != nil {
		return err
	}
	names := make([]string, 0, len(cfg.Workspaces))
	for name := range cfg.Workspaces {
		names = append(names, name)
	}
	sort.Strings(names)

	for _, name := range names {
		if !workspaceNameRe.MatchString(name) {
			return fmt.Errorf("workspace name %q is invalid: must match [a-z0-9-]+", name)
		}

		ws := cfg.Workspaces[name]
		if err := expandPaths(&ws); err != nil {
			return fmt.Errorf("workspace %q: expand paths: %w", name, err)
		}

		for _, p := range ws.Paths {
			if strings.TrimSpace(p) == "" {
				return fmt.Errorf("workspace %q has empty path value %q", name, p)
			}

			if err := validateWorkspacePathWithConfig(p, extraCfgPaths...); err != nil {
				return fmt.Errorf("workspace %q: %w", name, err)
			}
		}

		for _, spec := range ws.Mounts {
			m, err := ParseMount(spec)
			if err != nil {
				return fmt.Errorf("workspace %q: %w", name, err)
			}

			if err := validateMountHostPath(m.Host, fmt.Sprintf("workspace %q", name), extraCfgPaths...); err != nil {
				return err
			}
			cleanedContainer := filepath.Clean(m.Container)
			if !strings.HasPrefix(cleanedContainer, "/") {
				return fmt.Errorf("workspace %q: mount container path %q must be absolute (start with /)", name, cleanedContainer)
			}

			for _, prefix := range forbiddenMountContainerPrefixes {
				if cleanedContainer == prefix || strings.HasPrefix(cleanedContainer, prefix+"/") {
					return fmt.Errorf("workspace %q: mount container path %q is not allowed (conflicts with container-internal directory %q)", name, cleanedContainer, prefix)
				}
			}
		}

		for _, cidr := range ws.AllowedNetworks {
			if _, _, err := net.ParseCIDR(cidr); err != nil {
				return fmt.Errorf("workspace %q: invalid CIDR %q: %w", name, cidr, err)
			}
		}

		if err := validateDockerfileSource(ws.Dockerfile, fmt.Sprintf("workspace %q dockerfile", name)); err != nil {
			return err
		}

		if ws.Image != "" && strings.TrimSpace(ws.Image) == "" {
			return fmt.Errorf("workspace %q: \"image\" must not be empty or whitespace-only", name)
		}

		if ws.Image != "" && ws.Dockerfile != "" {
			return fmt.Errorf("workspace %q: cannot set both \"image\" and \"dockerfile\"", name)
		}
		if ws.Image != "" && ws.BuildContext != "" {
			return fmt.Errorf("workspace %q: cannot set both \"image\" and \"build_context\"", name)
		}

		wsContext := fmt.Sprintf("workspace %q", name)
		if err := validateEnvEntries(ws.Env, wsContext); err != nil {
			return err
		}
		if err := validateEnvFiles(ws.EnvFile, wsContext); err != nil {
			return err
		}
		if err := validateSecretsBlock(ws.Secrets, wsContext); err != nil {
			return err
		}

		if ws.CPU != nil && (*ws.CPU <= 0 || math.IsNaN(*ws.CPU) || math.IsInf(*ws.CPU, 0)) {
			return fmt.Errorf("workspace %q: cpu must be a finite number greater than 0", name)
		}
		if ws.Memory != nil && !validMemory.MatchString(*ws.Memory) {
			return fmt.Errorf("workspace %q: invalid memory format %q: must be a positive integer optionally followed by k, m, or g (e.g. \"4g\", \"512m\")", name, *ws.Memory)
		}
		if ws.DockerDisk != nil && !validMemory.MatchString(*ws.DockerDisk) {
			return fmt.Errorf("workspace %q: invalid docker_disk format %q: must be a positive integer optionally followed by k, m, or g (e.g. \"20g\", \"51200m\")", name, *ws.DockerDisk)
		}
		if ws.StateDisk != nil && !validMemory.MatchString(*ws.StateDisk) {
			return fmt.Errorf("workspace %q: invalid state_disk format %q: must be a positive integer optionally followed by k, m, or g (e.g. \"10g\", \"10240m\")", name, *ws.StateDisk)
		}
		if ws.CacheDisk != nil && !validMemory.MatchString(*ws.CacheDisk) {
			return fmt.Errorf("workspace %q: invalid cache_disk format %q: must be a positive integer optionally followed by k, m, or g (e.g. \"20g\", \"20480m\")", name, *ws.CacheDisk)
		}
		if _, err := ResolveTmp(cfg.Defaults, ws); err != nil {
			return fmt.Errorf("workspace %q: %w", name, err)
		}
		if ws.TimeZone != nil && !validTimeZone.MatchString(*ws.TimeZone) {
			return fmt.Errorf("workspace %q: invalid timezone %q: must be a time zone name such as \"UTC\" or \"Europe/Prague\"", name, *ws.TimeZone)
		}
		if err := validateNotifications(ws.Notifications); err != nil {
			return fmt.Errorf("workspace %q: %w", name, err)
		}
		if err := movedToNetwork(fmt.Sprintf("[workspaces.%s]", name), ws.LegacyFilteredDNS, ws.LegacyDNSUpstream, ws.LegacyDNSBlockedZones); err != nil {
			return err
		}
		if err := legacyEnableDesktop(fmt.Sprintf("workspaces.%s.desktop", name), ws.Desktop, ws.LegacyEnableDesktop); err != nil {
			return err
		}
		wd := ws.DesktopSettings()
		if err := validateDesktop(wsContext, wd, explicitTrue(dd.Enable, wd.Enable), explicitTrue(dd.Chrome, wd.Chrome)); err != nil {
			return err
		}
		wn := ws.Network.Get()
		if err := validateDNS(cmp.Or(wn.DNS, wn.DNSUpstream), wn.DNSBlockedZones); err != nil {
			return fmt.Errorf("workspace %q: %w", name, err)
		}
		if err := validateNetworkRules(wn.Rules, wsContext); err != nil {
			return err
		}
		if err := validateAgentEndpoints(wn.AgentEndpoints, wsContext); err != nil {
			return err
		}
		if err := validateInternalZones(wn.InternalZones, wsContext); err != nil {
			return err
		}
		if err := validateUpstreamProxyScope(wn.UpstreamProxy, wsContext); err != nil {
			return err
		}
		if ws.ExposePort != nil {
			return fmt.Errorf("workspace %q: %w", name, v1Setting("expose_port"))
		}
		if err := validateAgent(ws.Agent, ws.Agents, cfg.Defaults.Agents, extraCfgPaths...); err != nil {
			return fmt.Errorf("workspace %q: %w", name, err)
		}
		if err := validateGitConfigKeys(ws.GitConfigKeys); err != nil {
			return fmt.Errorf("workspace %q: %w", name, err)
		}
		if err := validateBackend(ws.Backend); err != nil {
			return fmt.Errorf("workspace %q: %w", name, err)
		}
		for i, spec := range ws.Snapshots {
			normalized, err := normalizeSnapshot(spec, fmt.Sprintf("workspace %q", name), extraCfgPaths...)
			if err != nil {
				return err
			}
			ws.Snapshots[i] = normalized
		}
		if err := validatePorts(ws.Ports); err != nil {
			return fmt.Errorf("workspace %q: %w", name, err)
		}
		if err := validateHostPorts(ws.HostPorts); err != nil {
			return fmt.Errorf("workspace %q: %w", name, err)
		}
		if err := validateServices(ws.Services); err != nil {
			return fmt.Errorf("workspace %q: %w", name, err)
		}
		if _, err := validateBinaries(ws.Binaries, true); err != nil {
			return fmt.Errorf("workspace %q: %w", name, err)
		}
		if err := validateProxy(cfg, name, ws); err != nil {
			return err
		}
		if explicitTrue(cfg.Defaults.EnableDocker, ws.EnableDocker) && explicitTrue(cfg.Defaults.ProtectGit, ws.ProtectGit) {
			return fmt.Errorf("workspace %q: enable_docker cannot be combined with protect_git: Docker access is root access in the VM", name)
		}

		cfg.Workspaces[name] = ws
	}

	return nil
}

// normalizeSnapshot validates a snapshots entry "host:container" (":ro"
// accepted, ":rw" rejected because snapshots are read-only) or a removal entry
// ":container", and returns it as "host:container:ro" with expanded paths.
func normalizeSnapshot(spec, context string, extraCfgPaths ...string) (string, error) {
	if strings.HasSuffix(spec, ":rw") {
		return "", fmt.Errorf("%s: snapshot %q: snapshots are read-only; remove \":rw\" or use mounts", context, spec)
	}
	m, err := ParseMount(spec)
	if err != nil {
		return "", fmt.Errorf("%s: snapshot %q: %w", context, spec, err)
	}
	if err := validateMountHostPath(m.Host, context, extraCfgPaths...); err != nil {
		return "", err
	}
	host, err := ExpandPath(m.Host)
	if err != nil {
		return "", fmt.Errorf("%s: expand snapshot host path %q: %w", context, m.Host, err)
	}
	container := filepath.Clean(m.Container)
	for _, prefix := range forbiddenMountContainerPrefixes {
		if container == prefix || strings.HasPrefix(container, prefix+"/") {
			return "", fmt.Errorf("%s: snapshot destination %q is not allowed (conflicts with system directory %q)", context, container, prefix)
		}
	}
	return formatMount(Mount{Host: host, Container: container, Mode: "ro"}), nil
}

func validateBackend(backend string) error {
	switch backend {
	case "", BackendVM:
		return nil
	case BackendDocker:
		return v1Setting(`backend = "docker"`)
	}
	return fmt.Errorf("invalid backend %q: must be %q or empty", backend, BackendVM)
}

var (
	agentNameRe = regexp.MustCompile(`^[a-z0-9-]+$`)
	// agentVersionRe matches exact versions. Dist-tags such as latest
	// are rejected: the image layer is rebuilt only when its Dockerfile,
	// which holds the version, changes.
	agentVersionRe = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z.-]+)?(?:\+[0-9A-Za-z.-]+)?$`)
	// pypiVersionRe matches exact public PEP 440 versions in normalized
	// form, the versions of a Python package agent.
	pypiVersionRe = regexp.MustCompile(`^(?:[0-9]+!)?[0-9]+(?:\.[0-9]+)*(?:(?:a|b|rc)[0-9]+)?(?:\.post[0-9]+)?(?:\.dev[0-9]+)?$`)
)

// validateAgent checks the agent of a scope and its agents tables. A key
// that is not a built-in agent defines a custom agent: its from, set in
// agents or in inherited (the defaults' tables of a workspace), names a
// built-in agent. name must be a built-in agent or a custom agent defined
// in either.
func validateAgent(name string, agents, inherited map[string]AgentSettings, extraCfgPaths ...string) error {
	builtins := strings.Join(agent.Names(), ", ")
	for _, key := range slices.Sorted(maps.Keys(agents)) {
		s := agents[key]
		h, ok := agent.Lookup(key)
		if ok {
			if s.From != "" {
				return fmt.Errorf("agents.%s: from is only for custom agents; %s is a built-in agent", key, key)
			}
		} else {
			if !agentNameRe.MatchString(key) {
				return fmt.Errorf("agents: invalid agent name %q: must match [a-z0-9-]+", key)
			}
			from := cmp.Or(s.From, inherited[key].From)
			if from == "" {
				return fmt.Errorf("agents.%s: custom agent needs from, the built-in agent it is derived from (%s)", key, builtins)
			}
			if h, ok = agent.Lookup(from); !ok {
				return fmt.Errorf("agents.%s: from %q is not a built-in agent: must be one of %s", key, from, builtins)
			}
			h.Name = key
		}
		versionRe := agentVersionRe
		if h.PyPI != nil {
			versionRe = pypiVersionRe
		}
		if s.Version != "" && !versionRe.MatchString(s.Version) {
			return fmt.Errorf("agents.%s: invalid version %q: must be an exact version such as 1.2.3", key, s.Version)
		}
		if s.Profile != nil {
			if name, ok := s.Profile.Name(); ok && !agentNameRe.MatchString(name) {
				return fmt.Errorf("agents.%s: invalid profile name %q: must match [a-z0-9-]+", key, name)
			}
		}
		if err := validateAgentMounts(s.Mounts, extraCfgPaths...); err != nil {
			return fmt.Errorf("agents.%s: %w", key, err)
		}
		if _, err := h.WithImportConfig(s.ImportConfig, s.ImportConfigExtra); err != nil {
			return fmt.Errorf("agents.%s: %w", key, err)
		}
	}
	if name == "" {
		return nil
	}
	if _, ok := agent.Lookup(name); ok {
		return nil
	}
	if _, ok := agents[name]; ok {
		return nil
	}
	if _, ok := inherited[name]; ok {
		return nil
	}
	return fmt.Errorf("invalid agent %q: must be one of %s or a custom agent defined under agents", name, builtins)
}

// validateAgentMounts checks the mounts of an agents table like workspace
// mounts: ":/guest" entries remove an inherited mount.
func validateAgentMounts(mounts []string, extraCfgPaths ...string) error {
	for _, spec := range mounts {
		m, err := ParseMount(spec)
		if err != nil {
			return fmt.Errorf("mounts: %w", err)
		}
		if err := validateMountHostPath(m.Host, "mounts", extraCfgPaths...); err != nil {
			return err
		}
		container := filepath.Clean(m.Container)
		for _, prefix := range forbiddenMountContainerPrefixes {
			if container == prefix || strings.HasPrefix(container, prefix+"/") {
				return fmt.Errorf("mounts: mount container path %q is not allowed (conflicts with container-internal directory %q)", container, prefix)
			}
		}
	}
	return nil
}

// v1Setting reports a setting of the jailoc v1 Docker backend, which
// `jailoc migrate` rewrites for the VM.
func v1Setting(setting string) error {
	return fmt.Errorf("%s is a jailoc v1 setting; run `jailoc migrate` to update the config", setting)
}

// explicitTrue reports whether a boolean option is set to true, the workspace
// value taking precedence over the defaults.
func explicitTrue(defaults, workspace *bool) bool {
	if workspace != nil {
		return *workspace
	}
	return defaults != nil && *defaults
}

// movedToNetwork rejects network settings outside the [<scope>.network] table.
func movedToNetwork(scope string, filteredDNS *bool, dnsUpstream string, dnsBlockedZones []string) error {
	if legacy := LegacyNetwork(filteredDNS, dnsUpstream, dnsBlockedZones); len(legacy) > 0 {
		return fmt.Errorf("%s: %s moved to the %s table; run `jailoc migrate` to update the config",
			scope, strings.Join(legacy, ", "), strings.TrimSuffix(scope, "]")+".network]")
	}
	return nil
}

var dnsLabelRe = regexp.MustCompile(`^[a-zA-Z0-9](?:[a-zA-Z0-9-]*[a-zA-Z0-9])?$`)

func validateDNS(upstream string, zones []string) error {
	if upstream != "" {
		ip := net.ParseIP(upstream)
		if ip == nil || ip.To4() == nil || ip.IsUnspecified() || ip.IsLoopback() || ip.IsMulticast() || ip.IsLinkLocalUnicast() {
			return fmt.Errorf("dns_upstream must be a routable IPv4 address, got %q", upstream)
		}
	}
	for _, zone := range zones {
		if len(zone) > 253 || zone == "" || zone == "." || strings.ContainsAny(zone, " \t\r\n{}") {
			return fmt.Errorf("invalid dns_blocked_zones entry %q", zone)
		}
		for _, label := range strings.Split(strings.TrimSuffix(zone, "."), ".") {
			if !dnsLabelRe.MatchString(label) || len(label) > 63 {
				return fmt.Errorf("invalid dns_blocked_zones entry %q", zone)
			}
		}
	}
	return nil
}

func AddPath(workspace, path string) error {
	configPath := ConfigPath()
	cfg, err := decode(configPath)
	if err != nil {
		return fmt.Errorf("load config for AddPath: %w", err)
	}
	if cfg.Workspaces == nil {
		cfg.Workspaces = map[string]Workspace{}
	}

	ws, ok := cfg.Workspaces[workspace]
	if !ok {
		return fmt.Errorf("workspace %q does not exist", workspace)
	}

	raw, err := os.ReadFile(configPath) //nolint:gosec // configPath is derived from ConfigPath(), not user input
	if err != nil {
		return fmt.Errorf("read config for AddPath: %w", err)
	}

	doc, err := edit.Parse(raw)
	if err != nil {
		return fmt.Errorf("parse config for AddPath: %w", err)
	}
	keyPath := []string{"workspaces", workspace, "paths"}
	if doc.Has(keyPath) {
		if err := doc.Set(append(keyPath, strconv.Itoa(len(ws.Paths))), path); err != nil {
			return fmt.Errorf("patch config for AddPath: %w", err)
		}
	} else {
		if err := doc.Set(keyPath, []string{path}); err != nil {
			return fmt.Errorf("patch config for AddPath: %w", err)
		}
	}
	patched := doc.Bytes()

	targetPath := configPath
	if resolved, err := filepath.EvalSymlinks(configPath); err == nil {
		targetPath = resolved
	}
	tmp, err := os.CreateTemp(filepath.Dir(targetPath), ".config-*.toml")
	if err != nil {
		return fmt.Errorf("create temporary config: %w", err)
	}
	defer func() { _ = os.Remove(tmp.Name()) }()

	if _, err := tmp.Write(patched); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temporary config: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temporary config: %w", err)
	}
	if err := os.Rename(tmp.Name(), targetPath); err != nil {
		return fmt.Errorf("replace config: %w", err)
	}

	return nil
}

func ExpandPath(path string) (string, error) {
	if !strings.HasPrefix(path, "~") {
		return path, nil
	}

	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve user home: %w", err)
	}

	return strings.Replace(path, "~", home, 1), nil
}

// guestHome is the agent user's home directory inside the VM.
const guestHome = "/home/agent"

// expandGuestPath expands a leading "~" in a VM-side path (a mount or snapshot
// destination) to the agent's home directory in the VM, not the host home.
func expandGuestPath(path string) string {
	if path == "~" {
		return guestHome
	}
	if rest, ok := strings.CutPrefix(path, "~/"); ok {
		return guestHome + "/" + rest
	}
	return path
}

func expandPaths(ws *Workspace) error {
	for i, p := range ws.Paths {
		expanded, err := ExpandPath(p)
		if err != nil {
			return fmt.Errorf("expand path %q: %w", p, err)
		}
		ws.Paths[i] = expanded
	}

	if ws.BuildContext != "" {
		expanded, err := ExpandPath(ws.BuildContext)
		if err != nil {
			return fmt.Errorf("expand build context %q: %w", ws.BuildContext, err)
		}
		ws.BuildContext = expanded
	}

	if ws.Dockerfile != "" && strings.HasPrefix(ws.Dockerfile, "~") {
		expanded, err := ExpandPath(ws.Dockerfile)
		if err != nil {
			return fmt.Errorf("expand dockerfile path %q: %w", ws.Dockerfile, err)
		}
		ws.Dockerfile = expanded
	}

	for i, p := range ws.EnvFile {
		expanded, err := ExpandPath(p)
		if err != nil {
			return fmt.Errorf("expand env_file path %q: %w", p, err)
		}
		ws.EnvFile[i] = expanded
	}

	if err := expandSecretsBlockFiles(&ws.Secrets); err != nil {
		return err
	}

	if err := expandUpstreamProxyPaths(ws.Network.Get().UpstreamProxy); err != nil {
		return err
	}

	for i, spec := range ws.Mounts {
		m, err := ParseMount(spec)
		if err != nil {
			return fmt.Errorf("parse mount %q: %w", spec, err)
		}

		expandedHost, err := ExpandPath(m.Host)
		if err != nil {
			return fmt.Errorf("expand mount host path %q: %w", m.Host, err)
		}

		m.Host = expandedHost
		m.Container = filepath.Clean(m.Container)
		ws.Mounts[i] = formatMount(m)
	}

	return nil
}
