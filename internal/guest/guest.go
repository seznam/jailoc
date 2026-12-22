// Package guest is the jailoc agent inside a backend "vm" workspace VM:
// it prepares the guest (mounts, network, user, CA bundle), serves SSH
// sessions for the agent user and powers the VM off on request.
//
// The config types are shared with the host, which writes Config into the
// guest root file system before boot. The boot code is Linux only.
package guest

import "time"

// Protocol is the version of the contract between jailoc on the host and a
// running jailoc-guest: the jailoc-guest subcommands and flags the host
// runs (session, run, secrets), the session frames, the secrets payload and
// the Reload fields the host expects the guest to apply. The host records it
// in the VM spec at boot and attaches to a running VM only when it matches,
// so a jailoc upgrade needs no restart unless it changes the contract.
//
// Bump it when the host starts relying on guest behaviour an older guest
// lacks or misreads, for example a new session open flag or a new Reload
// field. Guest-only changes (boot fixes, refactors) keep it; running VMs
// pick them up at their next restart.
//
// Protocol 2: the guest configures IPv6 only when Config.IPv6 is set, and
// the broker policy denies IPv6 unless its ipv6 field is set.
// Protocol 3: the broker policy uses dns, allow and deny rules.
// Protocol 4: the guest mounts /tmp from Config.Tmp, applies Reload.TmpTTL,
// answers "jailoc-guest tmp-status", and runs the proxy relay (Config.ProxyRelay),
// which the host's private proxy socket reaches through the broker gateway.
// Protocol 5: the guest always runs the proxy relay, with an allowlist that may
// be empty, and Reload.ProxyPorts replaces the allowlist.
// Protocol 6: Desktop.Chrome runs Google Chrome on the desktop with remote
// debugging on ChromeCDPPort.
// Protocol 7: session open accepts --exec, which marks a session that Open
// never reuses for its directory.
// Protocol 8: the guest answers "jailoc-guest du".
// Protocol 9: the guest runs Config.Services once the secrets arrive, and
// Reload.Services replaces them.
const Protocol = 9

// Paths inside the guest root file system.
const (
	// Dir holds the jailoc guest binary and its configuration.
	Dir = "/.jailoc"
	// BinaryPath is the jailoc-guest binary injected by the host.
	BinaryPath = Dir + "/jailoc-guest"
	// ConfigPath is the guest configuration written by the host.
	ConfigPath = Dir + "/guest.json"
	// HostKeyPath is the SSH host key written by the host; the guest
	// deletes it after loading.
	HostKeyPath = Dir + "/ssh_host_key"
	// PrivateDir is a root-only tmpfs holding HostDir, so the agent user
	// cannot reach jailoc's internal share.
	PrivateDir = Dir + "/private"
	// HostDir is the mount point of the VM's read-write internal share: the
	// host's per-VM guest data directory with the control files and
	// persistent home directories. The guest binds parts of it into place.
	HostDir = PrivateDir + "/host"
	// StateDiskDir is the mount point of the persistent agent state disk
	// (Config.State); the guest binds its directories into place.
	StateDiskDir = PrivateDir + "/state"
	// CacheDiskDir is the mount point of the persistent cache disk
	// (Config.Cache).
	CacheDiskDir = PrivateDir + "/cache"
	// StateDiskLabel is the ext4 volume label of the state disk.
	StateDiskLabel = "jailoc-state"
	// CacheDiskLabel is the ext4 volume label of the cache disk.
	CacheDiskLabel = "jailoc-cache"
	// ReadOnlyHostDir is the mount point of the VM's read-only internal
	// share: staged snapshots and jailoc configuration copies. The host
	// exports it read-only, so not even guest root can change them.
	ReadOnlyHostDir = PrivateDir + "/host-ro"
	// ControlDir is the control directory inside HostDir; a file named
	// "shutdown" in it powers the VM off.
	ControlDir = HostDir + "/control"
	// SecretsDir holds file secrets on a tmpfs owned by the agent user.
	SecretsDir = "/run/secrets"
	// EnvFile holds KEY=VALUE lines added to every agent session.
	EnvFile = "/run/jailoc/env"
	// SystemCABundle is the guest's system CA bundle. With a forwarded CA
	// bundle it holds the image's roots plus the forwarded certificates, and
	// the session CA variables name it.
	SystemCABundle = "/etc/ssl/certs/ca-certificates.crt"
	// MTU of the guest network interface. It matches the broker's MTU;
	// large frames cut per-packet work in the broker roughly in half.
	MTU = 65520
	// SSHPort is the guest port of the SSH server.
	SSHPort = 22
	// SSHAgentPort is the gateway port the broker relays to the host SSH
	// agent when the workspace forwards it.
	SSHAgentPort = 7022
	// SSHAgentSocket is the agent socket sessions see as SSH_AUTH_SOCK.
	SSHAgentSocket = "/run/ssh-agent.sock"
	// GPGAgentPort is the gateway port the broker relays to the host gpg
	// agent's extra socket when the workspace forwards it.
	GPGAgentPort = 7023
	// LoopbackRelayPort is the guest NIC port where jailoc-guest relays
	// host-initiated connections to guest loopback (127.0.0.1 / ::1).
	LoopbackRelayPort = 7024
	// OAuthCallbackPort is the gateway port where the broker accepts OAuth
	// loopback callback registration requests from jailoc-guest open-url.
	OAuthCallbackPort = 7025
	// XDGOpenPath is the xdg-open wrapper installed in the guest.
	XDGOpenPath = "/usr/local/bin/xdg-open"
	// ProxyRelayPort is the single guest NIC port of the proxy relay. The host
	// connects to it and names the loopback port to reach in the first two
	// bytes (see ProxyRelay).
	ProxyRelayPort = 6081
	// DesktopPort is the guest loopback port of the desktop's Selkies server
	// (web client and WebSocket stream).
	DesktopPort = 6080
	// DesktopDisplay is the X display of the desktop, exported to sessions
	// as DISPLAY when Config.Desktop is set.
	DesktopDisplay = ":1"
	// ChromeCDPPort is the guest loopback port of the Chrome DevTools Protocol
	// server of the desktop Chrome (Desktop.Chrome).
	ChromeCDPPort = 9222
	// ChromeBinary is the Chrome the guest runs; the package
	// google-chrome-stable installs it.
	ChromeBinary = "/opt/google/chrome/google-chrome"
	// ChromeCDPEnv names the CDP endpoint of the desktop Chrome in sessions.
	ChromeCDPEnv = "JAILOC_CHROME_CDP"
	// ChromeProfileDir is the desktop Chrome's profile below the agent's
	// home. The host keeps it on the state disk; the google-chrome wrapper of
	// the Chrome layer names the same directory.
	ChromeProfileDir = ".local/share/jailoc/chrome"
)

// HostAliases resolve to the broker gateway in /etc/hosts, where host_ports
// reach host services.
var HostAliases = []string{"host.jailoc.internal", "host.docker.internal"}

// CABundleVars are the variables that point TLS clients at a CA bundle
// file. With a forwarded CA bundle, sessions get them set to the guest's
// system bundle, which then holds the forwarded certificates, so clients
// that ship their own roots or read only a variable trust them too:
// NODE_EXTRA_CA_CERTS for Node and Bun, SSL_CERT_FILE for OpenSSL, Go, uv
// and httpx, and the variables of requests, curl, pip, the AWS and Google
// Cloud CLIs, httplib2, gRPC, cargo, git, Nix, Deno and Hex.
var CABundleVars = []string{
	"NODE_EXTRA_CA_CERTS",
	"SSL_CERT_FILE",
	"REQUESTS_CA_BUNDLE",
	"CURL_CA_BUNDLE",
	"PIP_CERT",
	"AWS_CA_BUNDLE",
	"CLOUDSDK_CORE_CUSTOM_CA_CERTS_FILE",
	"HTTPLIB2_CA_CERTS",
	"GRPC_DEFAULT_SSL_ROOTS_FILE_PATH",
	"CARGO_HTTP_CAINFO",
	"GIT_SSL_CAINFO",
	"NIX_SSL_CERT_FILE",
	"DENO_CERT",
	"HEX_CACERTS_PATH",
}

// IDMap holds the host user's IDs as virtio-fs reports them in the guest.
type IDMap struct {
	UID uint32 `json:"uid"`
	GID uint32 `json:"gid"`
}

// Share is a virtio-fs share mounted at GuestPath.
type Share struct {
	Tag       string `json:"tag"`
	GuestPath string `json:"guest_path"`
	ReadOnly  bool   `json:"read_only,omitempty"`
}

// SnapshotsDir is the guest path of the staged snapshots inside
// ReadOnlyHostDir.
const SnapshotsDir = ReadOnlyHostDir + "/snapshots"

// Bind binds Source, a directory inside HostDir or ReadOnlyHostDir, at
// Target.
type Bind struct {
	Source   string `json:"source"`
	Target   string `json:"target"`
	ReadOnly bool   `json:"read_only,omitempty"`
}

// Snapshot binds Source, a file or directory inside SnapshotsDir, read-only at
// Target.
type Snapshot struct {
	Source string `json:"source"`
	Target string `json:"target"`
}

// Config is the guest configuration the host writes to ConfigPath.
type Config struct {
	Hostname      string   `json:"hostname"`
	User          string   `json:"user"`
	UID           uint32   `json:"uid"`
	GID           uint32   `json:"gid"`
	Home          string   `json:"home"`
	WorkDir       string   `json:"work_dir"`
	Shares        []Share  `json:"shares"`
	AuthorizedKey string   `json:"authorized_key"`
	Env           []string `json:"env,omitempty"`
	// Binds place directories of the internal shares: jailoc
	// configuration read-only (ReadOnlyHostDir), persistent home
	// directories read-write (HostDir).
	Binds []Bind `json:"binds,omitempty"`
	// Tmpfs are guest directories mounted as private tmpfs (owned by the
	// agent user, mode 0700) after shares and binds are in place.
	Tmpfs []string `json:"tmpfs,omitempty"`
	// Snapshots are read-only host files and directories bound from the
	// staged snapshots to their destinations.
	Snapshots []Snapshot `json:"snapshots,omitempty"`
	// CABundle is a guest path appended to the system CA bundle.
	CABundle string `json:"ca_bundle,omitempty"`
	// IDMap is set when virtio-fs shows the real host owner of shared files
	// and of the boot root file system (Linux hosts). The guest then mounts
	// them idmapped so the host user appears as root in the boot root and as
	// the agent in its home and the shares; the image layers keep their own
	// owners. Without it, or when the guest kernel cannot idmap, the agent
	// takes the host user's IDs.
	IDMap *IDMap `json:"idmap,omitempty"`
	// hostIDs is set when the guest kernel cannot idmap and UID and GID
	// were replaced by the host user's IDs.
	hostIDs bool //nolint:unused // set and read only by the Linux guest
	// RootShare is the virtio-fs tag of the share holding the workspace
	// image's EROFS layer images, shared read-only. The boot root file
	// system then holds only jailoc's own files, and the guest assembles its
	// root as an overlay of them over the layers with writes kept in memory.
	RootShare string `json:"root_share,omitempty"`
	// RootLayers are the file names of the layer images in RootShare, the
	// bottom layer first.
	RootLayers []string `json:"root_layers,omitempty"`
	// SSHAgent exposes the host SSH agent at SSHAgentSocket, relayed
	// through the broker gateway.
	SSHAgent bool `json:"ssh_agent,omitempty"`
	// GPGAgent exposes the host gpg agent at the agent user's gpg agent
	// socket, relayed through the broker gateway.
	GPGAgent bool `json:"gpg_agent,omitempty"`
	// HostPorts are the broker gateway ports relayed to host services
	// (host_ports); the guest mirrors each on its loopback.
	HostPorts []uint16 `json:"host_ports,omitempty"`
	// Pins are paths bound onto themselves so that they cannot be renamed
	// or removed in the guest; they keep their share's writability.
	Pins []string `json:"pins,omitempty"`
	// ReadOnly are paths bound read-only onto themselves.
	ReadOnly []string `json:"read_only,omitempty"`
	// NoPrivilegeEscalation removes privilege escalation, including sudo,
	// from sessions, so the agent cannot undo Pins and ReadOnly.
	NoPrivilegeEscalation bool `json:"no_privilege_escalation,omitempty"`
	// IPv6 configures the guest IPv6 address and default route; without it
	// IPv6 is disabled on the guest interface.
	IPv6 bool `json:"ipv6,omitempty"`
	// Docker, when set, makes the guest run dockerd with its data on a
	// block device.
	Docker *Docker `json:"docker,omitempty"`
	// TimeZone is the host's local time zone, installed as /etc/localtime.
	// Without it the guest keeps the image's zone.
	TimeZone *TimeZone `json:"time_zone,omitempty"`
	// CacheDir is the persistent cache directory. When set, sessions point
	// tool download caches that default to other home paths into it.
	CacheDir string `json:"cache_dir,omitempty"`
	// Tmp configures the /tmp file system and the expiry of its entries.
	Tmp TmpConfig `json:"tmp"`
	// Desktop, when set, makes the guest run a native desktop (Xvfb,
	// Openbox, Selkies) as the agent user and export DISPLAY to sessions.
	Desktop *Desktop `json:"desktop,omitempty"`
	// ProxyRelay, when set, runs the proxy relay on ProxyRelayPort so the host
	// reaches allowlisted guest loopback web services. The host sets it for
	// every workspace VM, with an empty allowlist when no route exists.
	ProxyRelay *ProxyRelay `json:"proxy_relay,omitempty"`
	// State, when set, mounts the persistent agent state disk at
	// StateDiskDir.
	State *StateDisk `json:"state,omitempty"`
	// Cache, when set, mounts the persistent ~/.cache disk at CacheDiskDir.
	Cache *CacheDisk `json:"cache,omitempty"`
	// Services are programs the guest runs as the agent user once the host
	// first delivers the secrets, and restarts when they exit.
	// Reload.Services replaces them.
	Services []Service `json:"services,omitempty"`
}

// Service is a program the guest keeps running as the agent user, in the
// work directory and with the environment of a new session.
type Service struct {
	// Name identifies the service; its output goes to ServiceLogPath(Name).
	Name string `json:"name"`
	// Argv is the program, looked up on the session PATH, and its arguments.
	Argv []string `json:"argv"`
}

// Desktop opts a workspace VM into the native desktop.
type Desktop struct {
	// Chrome also runs Google Chrome (ChromeBinary) on the desktop, with
	// remote debugging on loopback port ChromeCDPPort, and restarts it when it
	// exits.
	Chrome bool `json:"chrome,omitempty"`
}

// ProxyRelay configures the proxy relay: one listener on the guest NIC at
// ProxyRelayPort. A client first sends a 2-byte big-endian target port; the
// relay answers with one status byte and, if the port is allowed and
// listening, splices the connection to 127.0.0.1:<port> in the guest.
type ProxyRelay struct {
	// Ports is the allowlist of loopback target ports; any other port is
	// denied, so an empty list denies everything. Reload.ProxyPorts
	// replaces it. The desktop uses DesktopPort.
	Ports []uint16 `json:"ports,omitempty"`
}

// DockerDisk is the block device of the workspace VM's Docker data disk.
const DockerDisk = "/dev/vda"

// Docker configures the Docker daemon of a workspace VM.
type Docker struct {
	// Disk is the block device mounted at /var/lib/docker; it is
	// formatted as ext4 when it has no file system yet.
	Disk string `json:"disk"`
}

// StateDisk configures the persistent agent state disk of a workspace VM.
type StateDisk struct {
	// Disk is the block device mounted at StateDiskDir; it is formatted
	// as ext4 with label StateDiskLabel on first use.
	Disk string `json:"disk"`
	// Agent is the built-in harness name (e.g. "opencode2", "claude", also
	// for a custom agent derived from it) whose state defaults and status
	// line are applied at boot.
	Agent string `json:"agent,omitempty"`
	// Dirs are the state directory names under StateDiskDir (or under
	// StateDiskDir+"/ephemeral" when Ephemeral is set) prepared at boot.
	Dirs []string `json:"dirs,omitempty"`
	// Ephemeral empties StateDiskDir+"/ephemeral" at boot while keeping
	// the persistent subdirectories intact.
	Ephemeral bool `json:"ephemeral,omitempty"`
}

// CacheDisk configures the persistent ~/.cache disk of a workspace VM.
type CacheDisk struct {
	// Disk is the block device mounted at CacheDiskDir; it is formatted
	// as ext4 with label CacheDiskLabel on first use.
	Disk string `json:"disk"`
}

// Secrets is the payload of "jailoc-guest secrets": environment entries
// added to every session and file secrets written to SecretsDir.
type Secrets struct {
	Env   []string          `json:"env,omitempty"`
	Files map[string][]byte `json:"files,omitempty"`
	// GPGPublicKeys are OpenPGP public keys imported into the agent user's
	// keyring, so that gpg can sign with the forwarded agent.
	GPGPublicKeys []byte `json:"gpg_public_keys,omitempty"`
}

// ShutdownBudget bounds how long the guest init takes, after the host asks it
// to shut down, to stop the services, the desktop and dockerd. The host waits
// longer than that (vm.guestShutdownWait), which leaves time to sync and
// unmount the disks before it stops the VM hard.
const ShutdownBudget = 15 * time.Second
