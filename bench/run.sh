#!/usr/bin/env bash
# Measure the DAX frames share of a jailoc desktop VM, end to end, on this
# host (macOS arm64 or Linux/KVM). See bench/README.md.
#
# Runs in an isolated HOME under $S, so your own workspaces, VMs and caches
# are not touched. Results are printed and appended to $S/results.txt.
#
# Environment:
#   S          scratch directory (default ~/jhw; must not be under /tmp,
#              which jailoc refuses as a workspace path)
#   JAILOC     jailoc binary with an embedded VM runtime (for example dist/jailoc
#              from `task` in this checkout); default: build one from this
#              checkout and use VM_RUNNER/VM_LIBDIR
#   VM_RUNNER  go-microvm runner built from the go-microvm revision in go.mod
#   VM_LIBDIR  libkrun + libkrunfw directories for VM_RUNNER (colon-separated)
#   CPUS       workspace vCPUs (default 4), MEMORY (default 8g)
#   SIZES      frame sizes (default "1920x1080 3840x2160")
#   DURATION   seconds per transport and encoder run (default 10)
#   SRC_FRAMES distinct testsrc2 frames the encoder runs cycle through (default 30)
#   SKIP_ENCODE=1  skip the encoder runs
#   KEEP=1     keep the workspace VM running afterwards
set -euo pipefail

SIZES=${SIZES:-1920x1080 3840x2160}
SRC_FRAMES=${SRC_FRAMES:-30}
DURATION=${DURATION:-10}
# shellcheck source=bench/lib.sh
source "$(dirname "$0")/lib.sh"

# transport NAME HOST_FLAGS -- GUEST_FLAGS: one host/guest run through the ring.
transport() {
	local name=$1
	shift
	local hostflags=()
	while [[ $1 != -- ]]; do
		hostflags+=("$1")
		shift
	done
	shift
	log "-- $name"
	"$S/daxbench-host" host -dir "$frames" "${hostflags[@]}" 2> >(tee -a "$out" >&2) &
	host_pid=$!
	sleep 0.5
	gx "$gb" guest -dir /run/jailoc/frames -duration "${DURATION}s" "$@" | tee -a "$out"
	wait "$host_pid"
	host_pid=
}

for size in $SIZES; do
	log "== transport $size bgra"
	transport "DAX, 4 slots, as fast as possible (throughput)" -consume copy -- -size "$size"
	transport "DAX, 1 slot (single-frame round trip)" -consume copy -- -size "$size" -slots 1
	transport "DAX, 60 fps (latency and CPU at a real frame rate; host polls every 50us)" -consume copy -poll 50us -- -size "$size" -fps 60
	log "-- no DAX: workspace share, msync per frame (guest only)"
	gx "$gb" guest -dir "$S/proj" -duration "${DURATION}s" -size "$size" | tee -a "$out"
	log "-- no DAX: workspace share, pwrite + fdatasync per frame (guest only)"
	gx "$gb" guest -dir "$S/proj" -duration "${DURATION}s" -size "$size" -mode pwrite | tee -a "$out"
	rm -f "$S/proj/bench.ring"
done

if [[ -n ${SKIP_ENCODE:-} ]]; then
	exit 0
fi
# ffmpeg's -benchmark lines and its last progress line, plus the daxbench
# reports that pass through the same stream.
enc_lines() { tr '\r' '\n' | awk '/^frame=/ { f = $0 } /^(bench|guest|host):/ { print } END { if (f != "") print f }'; }
if ! gx sh -c 'command -v ffmpeg' >/dev/null; then
	echo "== installing ffmpeg in the guest"
	gx sudo sh -c 'apt-get update -qq && DEBIAN_FRONTEND=noninteractive apt-get install -y -qq ffmpeg >/dev/null'
fi
host_ffmpeg=$(command -v ffmpeg || true)
darwin=
[[ $(uname) == Darwin ]] && darwin=1
for size in $SIZES; do
	w=${size%x*} h=${size#*x}
	# 8 Mbit/s at 1080p, scaled by pixel count: VideoToolbox's low-latency
	# rate control drops frames rather than exceed the target.
	br=$((8000000 * w * h / (1920 * 1080)))
	x264=(-c:v libx264 -preset ultrafast -tune zerolatency -b:v "$br")
	vtenc=(-c:v h264_videotoolbox -realtime 1 -b:v "$br")
	frames_n=$((DURATION * 60))
	src=$S/proj/src-$size.bgra
	log "== encode $size at $((br / 1000000)) Mbit/s"
	log "-- guest libx264 ultrafast/zerolatency on $frames_n frames of lavfi testsrc2, $CPUS vCPUs (generation counts against the encoder)"
	gx ffmpeg -hide_banner -f lavfi -i "testsrc2=size=$size:rate=60" -frames:v "$frames_n" -pix_fmt yuv420p \
		"${x264[@]}" -benchmark -f null - 2>&1 | enc_lines | tee -a "$out"
	if [[ -n $darwin && -n $host_ffmpeg ]]; then
		log "-- host h264_videotoolbox realtime on lavfi testsrc2 (encoder ceiling)"
		"$host_ffmpeg" -hide_banner -f lavfi -i "testsrc2=size=$size:rate=60" -frames:v "$frames_n" -pix_fmt nv12 \
			"${vtenc[@]}" -benchmark -f null - 2>&1 | enc_lines | tee -a "$out"
	fi

	# Every run below sends the same $SRC_FRAMES BGRA frames, as a desktop
	# capture would hand them to the encoder.
	gx ffmpeg -hide_banner -loglevel error -f lavfi -i "testsrc2=size=$size:rate=60" -frames:v "$SRC_FRAMES" \
		-pix_fmt bgra -f rawvideo -y "$src"
	for fps in 0 60; do
		pace="as fast as possible"
		[[ $fps == 0 ]] || pace="paced at $fps fps"
		log "== encode $size BGRA frames, $pace"
		log "-- guest: daxbench -mode stdout | libx264 ultrafast/zerolatency (BGRA->YUV420 in the guest, what Selkies does today)"
		gx sh -c 'b=$1 sz=$2 src=$3 d=$4 f=$5 && shift 5 && "$b" guest -mode stdout -size "$sz" -source "$src" -duration "$d" -fps "$f" |
			ffmpeg -hide_banner -f rawvideo -pix_fmt bgra -s "$sz" -framerate 60 -i - "$@" -benchmark -f null -' \
			sh "$gb" "$size" "$src" "${DURATION}s" "$fps" "${x264[@]}" 2>&1 | enc_lines | tee -a "$out"
		[[ -n $darwin ]] || continue
		transport "DAX ring -> host VideoToolbox, pixel buffer wraps the slot (no host copy; slot acked when VT releases it)" \
			-consume vt -vt-bitrate "$br" -poll 50us -- -size "$size" -source "$src" -fps "$fps"
		transport "DAX ring -> host VideoToolbox, slot copied into an IOSurface pool buffer (slot acked after the copy)" \
			-consume vt-copy -vt-bitrate "$br" -poll 50us -- -size "$size" -source "$src" -fps "$fps"
		if [[ $fps != 0 ]]; then
			transport "as above, default rate control instead of low-latency (does it drop frames?)" \
				-consume vt-copy -vt-bitrate "$br" -vt-low-latency=false -poll 50us -- -size "$size" -source "$src" -fps "$fps"
		fi
		[[ -n $host_ffmpeg ]] || continue
		log "-- DAX ring -> daxbench host -consume stdout -> host ffmpeg rawvideo bgra -> h264_videotoolbox"
		"$S/daxbench-host" host -dir "$frames" -consume stdout -poll 50us 2> >(tee -a "$out" >&2) |
			"$host_ffmpeg" -hide_banner -f rawvideo -pix_fmt bgra -s "${w}x${h}" -framerate 60 -i - \
				"${vtenc[@]}" -benchmark -f null - 2>&1 | enc_lines | tee -a "$out" &
		host_pid=$!
		sleep 0.5
		gx "$gb" guest -dir /run/jailoc/frames -duration "${DURATION}s" -size "$size" -source "$src" -fps "$fps" | tee -a "$out"
		wait "$host_pid"
		host_pid=
	done
	rm -f "$src"
done
if [[ -z $darwin ]]; then
	log "(not macOS: VideoToolbox runs skipped)"
elif [[ -z $host_ffmpeg ]]; then
	log "(host ffmpeg not found, brew install ffmpeg: ffmpeg VideoToolbox runs skipped)"
fi
log "results appended to $out"
