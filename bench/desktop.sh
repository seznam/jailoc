#!/usr/bin/env bash
# Compare Selkies' guest encoders with the host VideoToolbox prototype on the
# real jailoc desktop (Xvfb, openbox, Selkies in the guest), with a browser
# attached. See bench/README.md.
#
# Selkies is restarted once per mode on guest port 6090, published on the
# host as http://127.0.0.1:$PORT; keep that page open and visible. Each mode
# then runs every scene and records guest CPU per process, host CPU of the VM
# and of the encoder, frame rate, bit rate and capture-to-Selkies latency.
#
# Environment: as bench/run.sh, plus
#   PORT     host port of the desktop page (default 18090)
#   MODES    any of x264 (Selkies h264enc, full frame), striped (Selkies
#            h264enc-striped, jailoc's default) and host (the prototype, macOS
#            only); default "x264 striped host"
#   SCENES   any of idle, terminal (scrolling text), video (full-screen
#            motion); default "idle terminal video"
#   SECS     measured seconds per scene (default 20), after WARMUP (default 5)
#   SIZE     desktop size (default 1920x1080); RESIZE=1 lets the browser
#            window set it instead, as jailoc does by default
set -euo pipefail

PORT=${PORT:-18090}
MODES=${MODES:-x264 striped host}
SCENES=${SCENES:-idle terminal video}
SECS=${SECS:-20}
WARMUP=${WARMUP:-5}
SIZE=${SIZE:-1920x1080}
gport=6090
WS_EXTRA="ports = [\"$PORT:$gport\"]"
# shellcheck source=bench/lib.sh
source "$(dirname "$0")/lib.sh"

darwin=
[[ $(uname) == Darwin ]] && darwin=1
logs=$S/proj/logs
mkdir -p "$logs"
rm -rf "$S/proj/hostenc"
cp -R "$root/bench/hostenc" "$S/proj/hostenc"

# cpusnap prints "total BUSY ALL" (ticks from /proc/stat) and "COMM TICKS"
# (user + system ticks summed per command name) for every guest process.
cat >"$S/proj/cpusnap.sh" <<'EOF'
#!/bin/sh
awk 'NR == 1 { b = $2 + $3 + $4 + $7 + $8 + $9; print "total", b, b + $5 + $6; exit }' /proc/stat
for f in /proc/[0-9]*/stat; do cat "$f" 2>/dev/null && echo; done | awk '
NF {
	o = index($0, "("); c = 0
	for (i = length($0); i > o; i--) if (substr($0, i, 1) == ")") { c = i; break }
	n = substr($0, o + 1, c - o - 1); gsub(/ /, "_", n)
	split(substr($0, c + 2), f, " ")
	t[n] += f[12] + f[13]
}
END { for (n in t) print n, t[n] }'
EOF

# setsize WIDTHxHEIGHT switches the X screen ($DISPLAY) to that size. jailoc's
# Xvfb starts at 7680x4320 with one output, which xrandr --fb alone cannot
# shrink; Xvfb takes any modeline, so the timings are nominal.
cat >"$S/proj/setsize.sh" <<'EOF'
#!/bin/sh
set -e
w=${1%x*} h=${1#*x}
o=$(xrandr | awk '/ connected/ && !f { f = 1; print $1 }')
m=jhw-$1
xrandr --newmode "$m" $(((w + 160) * (h + 40) * 60 / 1000000)) \
	"$w" $((w + 48)) $((w + 80)) $((w + 160)) "$h" $((h + 3)) $((h + 8)) $((h + 40)) -hsync +vsync 2>/dev/null || true
xrandr --addmode "$o" "$m" 2>/dev/null || true
xrandr --output "$o" --mode "$m" --fb "$1"
EOF

if ! gx sh -c 'command -v ffplay' >/dev/null; then
	echo "== installing ffmpeg in the guest (video scene)"
	gx sudo env LC_ALL=C sh -c 'apt-get update -qq && DEBIAN_FRONTEND=noninteractive apt-get install -y -qq ffmpeg >/dev/null'
fi
gx ffmpeg -hide_banner -loglevel error -f lavfi -i "testsrc2=size=1280x720:rate=30" -t 10 \
	-c:v libx264 -preset ultrafast -y "$S/proj/clip.mp4"
# The awk filters read all of their input: one that exits early kills the
# writer with SIGPIPE, and pipefail plus set -e end the script silently.
display=:$(gx sh -c 'ls /tmp/.X11-unix' | awk 'sub(/^X/, "") && !f { f = 1; print }')
log "desktop display $display, page http://127.0.0.1:$PORT"

if [[ -n $darwin ]]; then
	"$S/daxbench-host" serve -dir "$frames" >"$logs/serve.log" 2>&1 &
	bg_pids+=($!)
else
	MODES=${MODES//host/}
	log "(not macOS: the host mode needs VideoToolbox; skipped)"
fi

# The VM process: the runner's argv[0] is jailoc-<workspace>.
vm_pid=$(ps -axo pid=,args= | awk -v n="jailoc-$WS" '!f && ($2 == n || $2 ~ "/" n "$") { f = 1; print $1 }')
[[ -n $vm_pid ]] || log "(VM process jailoc-$WS not found; the VM's host CPU reads 0)"
# cpu_secs PID: CPU seconds of PID from ps (M:SS.cc on macOS), 0 when it is gone.
cpu_secs() {
	{ [[ -z $1 ]] || ps -o time= -p "$1" || true; } |
		awk -F: '{ for (i = 1; i <= NF; i++) s = s * 60 + $i } END { print s + 0 }'
}

scene_start() {
	local cmd
	case $1 in
	idle) return ;;
	terminal) cmd="xterm -geometry 200x60+0+0 -e sh -c 'while :; do ls -lR /usr; done'" ;;
	video) cmd="ffplay -loglevel error -fs -loop 0 -an $S/proj/clip.mp4" ;;
	*)
		echo "unknown scene $1" >&2
		exit 1
		;;
	esac
	# setsid: the scene is its own process group, killed as a whole later.
	scene_pgid=$(gx sh -c 'DISPLAY=$1 setsid sh -c "$2" </dev/null >/dev/null 2>&1 & echo $!' sh "$display" "$cmd")
	sleep 1
	gx kill -0 "$scene_pgid" 2>/dev/null || log "   (scene $1 did not survive its jailoc exec session; measuring without it)"
}
scene_stop() {
	[[ -z ${scene_pgid:-} ]] || gx kill -- "-$scene_pgid" 2>/dev/null || true
	scene_pgid=
}

# measure MODE SCENE: one result line from CPU snapshots and the last stats
# lines of the capture module and the host encoder.
measure() {
	local mode=$1 scene=$2 a b vm0 vm1 sv0 sv1
	scene_start "$scene"
	sleep "$WARMUP"
	a=$(gx sh "$S/proj/cpusnap.sh")
	vm0=$(cpu_secs "$vm_pid") sv0=$(cpu_secs "${bg_pids[0]:-}")
	sleep "$SECS"
	b=$(gx sh "$S/proj/cpusnap.sh")
	vm1=$(cpu_secs "$vm_pid") sv1=$(cpu_secs "${bg_pids[0]:-}")
	scene_stop
	local guest
	guest=$(awk -v secs="$SECS" '
		FNR == 1 { file++ }
		file == 1 { a[$1] = $2; if ($1 == "total") aa = $3; next }
		{ d[$1] = $2 - a[$1]; if ($1 == "total") all = $3 - aa }
		END {
			printf "guest %.2f vCPUs busy:", d["total"] / 100 / secs
			for (n in d) if (n != "total" && d[n] / 100 / secs >= 0.01) printf " %s=%.0f%%", n, d[n] / secs
		}' <(echo "$a") <(echo "$b"))
	local host
	host=$(awk -v v0="$vm0" -v v1="$vm1" -v s0="$sv0" -v s1="$sv1" -v secs="$SECS" \
		'BEGIN { printf "host: VM process %.0f%%, serve %.0f%% of one core", 100 * (v1 - v0) / secs, 100 * (s1 - s0) / secs }')
	log "-- $mode / $scene: $guest | $host"
	log "   $(grep '^.* stats ' "$logs/hostenc-$mode.log" | tail -1 | cut -d' ' -f2-)"
	[[ $mode != host ]] || log "   $(grep '^serve: fps' "$logs/serve.log" | tail -1)"
}

for mode in $MODES; do
	case $mode in
	x264) enc=h264enc hostenc=stats ;;
	striped) enc=h264enc-striped hostenc=stats ;;
	host) enc=h264enc hostenc=host ;;
	*)
		echo "unknown mode $mode" >&2
		exit 1
		;;
	esac
	resize=(--enable-resize=false)
	[[ -z ${RESIZE:-} ]] || resize=(--enable-resize=true)
	: >"$logs/hostenc-$mode.log"
	log "== mode $mode (Selkies --encoder=$enc, JAILOC_HOSTENC=$hostenc)"
	gx "$gb" respawn -name selkies -log "$logs/selkies-$mode.log" \
		-env "PYTHONPATH=$S/proj/hostenc" -env "JAILOC_HOSTENC=$hostenc" \
		-env "JAILOC_HOSTENC_BIN=$gb" -env "JAILOC_HOSTENC_LOG=$logs/hostenc-$mode.log" \
		-- --addr=0.0.0.0 --port="$gport" --encoder="$enc" "${resize[@]}" | tee -a "$out"
	if [[ -z ${RESIZE:-} ]]; then
		gx env DISPLAY="$display" sh "$S/proj/setsize.sh" "$SIZE"
		log "   screen: $(gx env DISPLAY="$display" xdpyinfo | awk '/dimensions/ { print $2 }')"
	fi
	echo "== open or reload http://127.0.0.1:$PORT and keep the tab visible; waiting for the stream to start"
	waited=0
	until grep -q 'start_capture' "$logs/hostenc-$mode.log" 2>/dev/null; do
		sleep 1
		waited=$((waited + 1))
		if ((waited % 30 == 0)); then
			echo "   still waiting ($waited s); Selkies log: $logs/selkies-$mode.log"
		fi
		if ((waited >= 600)); then
			echo "no client connected within 10 minutes" >&2
			exit 1
		fi
	done
	log "   $(grep 'start_capture' "$logs/hostenc-$mode.log" | tail -1 | cut -d' ' -f2-)"
	# A started capture is not a stream: a hidden or stalled tab gets no frames,
	# and its scenes would measure nothing. Wait for a stats line with frames.
	waited=0
	until grep -q ' stats .* fps=[1-9]' "$logs/hostenc-$mode.log" 2>/dev/null; do
		sleep 1
		waited=$((waited + 1))
		if ((waited % 15 == 0)); then
			echo "   no frames reach Selkies yet ($waited s): is the tab at http://127.0.0.1:$PORT visible?"
		fi
		if ((waited >= 300)); then
			echo "no frames within 5 minutes" >&2
			exit 1
		fi
	done
	for scene in $SCENES; do
		measure "$mode" "$scene"
	done
done
log "logs in $logs; results appended to $out"
