# Shared setup of bench/run.sh and bench/desktop.sh; source it after
# `set -euo pipefail`. It builds daxbench (and jailoc when JAILOC is unset),
# writes an isolated config, boots the hwbench desktop workspace and checks
# that the frames share is DAX-mapped and coherent in both directions.
#
# Environment: S, JAILOC, VM_RUNNER, VM_LIBDIR, CPUS, MEMORY, KEEP, FORCE (see
# bench/README.md). WS_EXTRA holds extra TOML lines for the workspace table.
#
# Sets: root, S, WS, J, out, frames (host side of the frames share), gb (guest
# daxbench path), log, gx, gxt, host_pid and bg_pids (killed on exit).

root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
real_home=$HOME
S=${S:-$real_home/jhw}
WS=hwbench
CPUS=${CPUS:-4}
MEMORY=${MEMORY:-8g}
case $S in /tmp/* | /private/tmp/*)
	echo "S=$S: jailoc refuses workspace paths under /tmp; pick another directory" >&2
	exit 1
	;;
esac

# Docker is reached through the real user's context, before HOME moves.
if [[ -z ${DOCKER_HOST:-} ]] && command -v docker >/dev/null; then
	DOCKER_HOST=$(docker context inspect --format '{{.Endpoints.docker.Host}}' 2>/dev/null || true)
	[[ -n $DOCKER_HOST ]] && export DOCKER_HOST
fi

mkdir -p "$S/h" "$S/proj"
export HOME=$S/h XDG_CONFIG_HOME=$S/h/.config XDG_CACHE_HOME=$S/h/.cache
out=$S/results.txt
log() { echo "$*" | tee -a "$out"; }

guest_arch=$(go env GOARCH)
echo "== building (guest linux/$guest_arch)"
(cd "$root" && GOOS=linux GOARCH="$guest_arch" CGO_ENABLED=0 go build -o "$S/proj/daxbench" ./bench/daxbench)
# cgo on macOS: the VideoToolbox encoders (host -consume vt/vt-copy, serve) are C.
host_cgo=0
[[ $(uname) == Darwin ]] && host_cgo=1
(cd "$root" && CGO_ENABLED=$host_cgo go build -o "$S/daxbench-host" ./bench/daxbench)
if [[ -z ${JAILOC:-} ]]; then
	if [[ -z ${VM_RUNNER:-} || -z ${VM_LIBDIR:-} ]]; then
		echo "set JAILOC (a jailoc with an embedded runtime) or VM_RUNNER and VM_LIBDIR; see bench/README.md" >&2
		exit 1
	fi
	if ! grep -q dax_window_size "$VM_RUNNER"; then
		echo "$VM_RUNNER predates DAX support (no dax_window_size); build it from the go-microvm revision in go.mod" >&2
		exit 1
	fi
	(cd "$root" && go generate ./internal/guestbin ./internal/brokerbin && go build -o "$S/jailoc" ./cmd/jailoc)
	JAILOC=$S/jailoc
fi
J=$JAILOC

mkdir -p "$XDG_CONFIG_HOME/jailoc"
{
	if [[ -n ${VM_RUNNER:-} ]]; then
		printf '[vm]\nrunner = "%s"\nlib_dir = "%s"\n\n' "$VM_RUNNER" "$VM_LIBDIR"
	fi
	# Allow all egress (apt for ffmpeg) without an agent rule, and keep the
	# desktop's background proxy off privileged ports, so it neither needs the
	# listener broker nor collides with a proxy you already run.
	printf '[defaults.network]\nagent_endpoints = []\n\n[[defaults.network.rules]]\nallow = ["*"]\n\n'
	printf '[proxy]\nhttp_port = 18080\nhttps_port = 18443\n\n'
	printf '[workspaces.%s]\npaths = ["%s"]\ncpu = %s\nmemory = "%s"\n' "$WS" "$S/proj" "$CPUS" "$MEMORY"
	[[ -z ${WS_EXTRA:-} ]] || printf '%s\n' "$WS_EXTRA"
	# The desktop without Chrome, after the workspace's own keys (a subtable
	# ends them).
	printf '\n[workspaces.%s.desktop]\nenable = true\n' "$WS"
} >"$XDG_CONFIG_HOME/jailoc/config.toml"

gx() { "$J" exec -w "$WS" -- "$@" </dev/null; }
# gxt SECS CMD...: gx that gives up after SECS, for steps that can hang the
# guest when a DAX mapping is broken.
gxt() {
	local secs=$1
	shift
	# Not via gx: $! must be jailoc itself, or killing a subshell leaves jailoc
	# holding the output pipe open.
	"$J" exec -w "$WS" -- "$@" </dev/null &
	local p=$!
	# SIGKILL: jailoc exec without a terminal ignores SIGINT/SIGTERM
	# (seznam/jailoc#532) and keeps waiting for the guest command.
	(sleep "$secs" && kill -9 "$p") >/dev/null 2>&1 &
	local w=$!
	local rc=0
	wait "$p" || rc=$?
	kill "$w" 2>/dev/null || true
	wait "$w" 2>/dev/null || true
	return "$rc"
}
host_pid=
bg_pids=()
cleanup() {
	local p
	# The + expansion keeps an empty array legal under set -u in bash 3.2 (macOS).
	for p in $host_pid ${bg_pids[@]+"${bg_pids[@]}"}; do
		kill "$p" 2>/dev/null || true
	done
	if [[ -z ${KEEP:-} ]]; then
		"$J" down --purge "$WS" >/dev/null 2>&1 || true
		"$J" proxy stop >/dev/null 2>&1 || true
	fi
}
trap cleanup EXIT
# set -e ends the script without a word; name the command that did it.
trap 'echo "$(basename "$0"): line $LINENO failed (exit $?): $BASH_COMMAND" >&2' ERR

{
	echo
	echo "==== $(basename "$0") $(date -u +%FT%TZ)"
	echo "commit: $(git -C "$root" rev-parse HEAD) ($(git -C "$root" status --porcelain | wc -l | tr -d ' ') dirty files)"
	echo "host: $(uname -srm)"
	if [[ $(uname) == Darwin ]]; then
		echo "macOS: $(sw_vers -productVersion), $(sysctl -n machdep.cpu.brand_string), $(sysctl -n hw.ncpu) cores, $(($(sysctl -n hw.memsize) >> 30)) GiB"
	else
		echo "cpu: $(grep -m1 'model name' /proc/cpuinfo | cut -d: -f2-) x$(nproc)"
	fi
	echo "workspace: cpu=$CPUS memory=$MEMORY jailoc=$J"
} | tee -a "$out"

# A VM left by an aborted run would be reloaded, not booted with this build.
"$J" down --purge "$WS" >/dev/null 2>&1 || true
# libkrun debug logging shows every DAX setupmapping/add_mapping in
# microvm/vm.log. It slows virtio-fs a little; JAILOC_VM_LOG_LEVEL=0 turns it off.
export JAILOC_VM_LOG_LEVEL=${JAILOC_VM_LOG_LEVEL:-4}
echo "== jailoc up $WS (the first run builds the desktop image)"
if ! "$J" up "$WS"; then
	echo "jailoc up failed. A runner without DAX support fails to mount the frames share (dax=always);" >&2
	echo "see $HOME/.cache/jailoc-vm/workspaces/$WS/microvm/console.log" >&2
	exit 1
fi
frames=$HOME/.cache/jailoc-vm/workspaces/$WS/frames
gb=$S/proj/daxbench
info=$(gx "$gb" info /run/jailoc/frames)
log "$info"
if ! grep -q 'DAX: true' <<<"$info"; then
	echo "the frames share is not DAX-mapped; nothing to measure" >&2
	exit 1
fi

# Coherence: bytes the guest writes through the DAX window must be the host
# file's bytes, and the other way round. Linux sends writes that extend a
# file as plain FUSE_WRITE, so both probes overwrite an existing 16 KiB file:
# only then do write(2) and read(2) go through the DAX window, like mmap.
vmlog=$HOME/.cache/jailoc-vm/workspaces/$WS/microvm
dax_diag() {
	{
		echo "$1"
		echo "libkrun DAX messages in $vmlog/vm.log:"
		grep -iE 'setupmapping|removemapping|add_mapping|remove_mapping|memory map|DAX window' "$vmlog/vm.log" 2>/dev/null | tail -20 || true
		echo "guest processes and kernel (10s limit):"
		gxt 10 sh -c 'ps -eo pid,stat,wchan:30,args | grep -E "dd|cat|daxbench" | grep -v grep; { sudo -n dmesg || dmesg; } 2>/dev/null | tail -20' || echo "(guest did not answer)"
	} | tee -a "$out" >&2
	[[ -n ${FORCE:-} ]] || exit 1
}
head -c 16384 /dev/zero >"$frames/probe"
head -c 16384 /dev/zero >"$frames/probe-host"
token=guest-$$-$RANDOM
if ! gxt 20 sh -c 'printf %s "$1" | dd of=/run/jailoc/frames/probe conv=notrunc status=none' sh "$token"; then
	dax_diag "guest write through the DAX window failed or hung (20s)"
fi
seen=$(head -c 64 "$frames/probe" | LC_ALL=C tr -d '\000')
log "coherence guest->host: guest wrote $token into an existing file, host reads '$seen'"
htoken=host-$$-$RANDOM
printf %s "$htoken" | dd of="$frames/probe-host" conv=notrunc status=none
if ! gseen=$(gxt 20 dd if=/run/jailoc/frames/probe-host bs=64 count=1 status=none | LC_ALL=C tr -d '\000'); then
	dax_diag "guest read through the DAX window failed or hung (20s)"
fi
log "coherence host->guest: host wrote $htoken, guest reads '$gseen'"
if [[ $seen != "$token" || $gseen != "$htoken" ]]; then
	dax_diag "DAX window and host file disagree: the host would never see a frame."
fi
