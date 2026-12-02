# DAX frames share benchmark

Measures the transport from seznam/jailoc#525: a jailoc desktop VM shares a
host directory at `/run/jailoc/frames` over virtio-fs with a 256 MiB DAX
window. A guest process maps a ring file there and the host maps the same
file, so raw frames reach the host without a copy. This is step 4 of
seznam/jailoc#519: check that DAX works, how fast it is, and how it compares
with encoding in the guest.

## What it measures

`bench/run.sh` boots an isolated desktop workspace (`hwbench`) and runs, for
1080p and 4K BGRA frames:

| Run | Shows |
|---|---|
| DAX, 4 slots, unlimited fps | Throughput of guest memcpy into the window plus host read (fps, MiB/s) |
| DAX, 1 slot | Round trip of one frame: guest writes, host reads and acks |
| DAX, 60 fps | Publish-to-ack latency and guest CPU at a real frame rate |
| No DAX, msync / pwrite+fdatasync | The same frames through the regular workspace share, for comparison |
| Guest `libx264` ultrafast/zerolatency on lavfi `testsrc2` | Software encoding on the VM's vCPUs, source generation included |
| Host `h264_videotoolbox` on lavfi `testsrc2` (macOS) | The hardware encoder's ceiling |

Then, for the same `SRC_FRAMES` BGRA frames of `testsrc2` (rendered once into
a file), once as fast as possible and once paced at 60 fps:

| Run | Shows |
|---|---|
| Guest `daxbench guest -mode stdout` → `libx264` | What Selkies does today: BGRA→YUV420 and x264 on the vCPUs (`bench: utime` is the CPU) |
| DAX → `daxbench host -consume vt` (macOS) | VideoToolbox H.264 on a `CVPixelBuffer` that wraps the DAX slot, with no copy in daxbench (VideoToolbox still copies it into an IOSurface itself). The slot is acked when VideoToolbox releases the buffer, so the guest's publish→ack latency is capture-to-encoded |
| DAX → `daxbench host -consume vt-copy` (macOS) | The slot copied into an IOSurface buffer from the session's pool, then encoded; acked after the copy |
| DAX → `daxbench host -consume stdout` → host ffmpeg `h264_videotoolbox` (macOS) | The ffmpeg route, with its software BGRA→NV12 conversion and the pipe |

`daxbench guest` and `daxbench host` check a sequence stamp at both ends of
every frame (`bad_stamps` must be 0), so stale or torn frames show up.
Latency is measured on the guest clock only: publish time to the moment the
guest sees the host's ack.

## Run it

You need host Docker (for the desktop image), Go, and a VM runtime whose
runner is built from the go-microvm revision in `go.mod` (`33322aa`, with
`dax_window_size`). An older runner can't attach the DAX window, and the
desktop VM fails to mount its frames share. The `daxbench host` VideoToolbox
consumer is cgo, so macOS needs the Xcode command line tools; the ffmpeg runs
on the host need `brew install ffmpeg` (skipped without it).

Either build a jailoc with the runtime embedded (needs go-task, podman or
docker, Xcode command line tools, Rust; see `docs/development.md`):

```sh
task
JAILOC=$PWD/dist/jailoc bench/run.sh
```

Or use a runner you already built from that revision, with a `lib_dir` such as
a release jailoc's unpacked runtime
(`~/.cache/jailoc-vm/runtime/<hash>/runtime:~/.cache/jailoc-vm/runtime/<hash>/firmware`):

```sh
VM_RUNNER=/path/to/go-microvm-runner VM_LIBDIR=/path/a:/path/b bench/run.sh
```

Results are printed and appended to `$S/results.txt` (default `S=~/jhw`).
Everything runs under `$S/h` as `HOME`, so your own workspaces stay untouched.
Afterwards the script runs `jailoc down --purge hwbench`; `KEEP=1` leaves it
running. Other knobs: `CPUS`, `MEMORY`, `SIZES`, `DURATION`, `SRC_FRAMES`,
`SKIP_ENCODE=1` (header of `run.sh`).

## Reading the results

- `dax: files in /run/jailoc/frames are DAX: true` must appear first;
  otherwise the guest kernel didn't enable DAX, and every number after it is
  meaningless.
- The two `coherence` lines must show the same token on both sides. The
  guest writes a file through the DAX window and the host reads it, then the
  other way round. If they disagree, guest writes land in memory the host
  file doesn't share, so the host side would wait forever. The script stops
  there and prints the libkrun and guest kernel messages (`FORCE=1`
  continues anyway).
- The host side spins by default, so its `cpu=` is about 100% of one core in
  the unlimited runs. The 60 fps run polls every 50 µs and shows the realistic
  cost.
- 1080p60 BGRA is about 475 MiB/s. If the DAX runs reach that at low guest CPU
  and the VideoToolbox pipeline holds 60 fps, encoding on the host is viable.
  Compare with the guest `libx264` fps at the same size.
- `testsrc2` generation is counted in the two lavfi encoder runs. At 4K it can
  be the bottleneck rather than the encoder; the BGRA-frame runs don't have it.
- `host: vt` lines: `outputs` should equal `frames` (`dropped` and `errors` 0),
  `submit->encoded` is the encode latency, `submit->slot released` how long
  VideoToolbox holds the slot. `flushes` > 0 means VideoToolbox kept source
  buffers for more than two frame intervals until the host forced it
  (`VTCompressionSessionCompleteFrames`), which would stall a real capture
  loop. A `vt: warning` line names encoder
  properties VideoToolbox rejected.
- `dropped` > 0 with a bit rate right at the target means VideoToolbox's
  low-latency rate control skipped frames to hold the rate, not that the
  encoder was too slow. The paced runs repeat `vt-copy` with the default rate
  control to tell the two apart. Bit rates scale with the pixel count (8 Mbit/s
  at 1080p).

## Real desktop: Selkies with a host encoder (prototype)

`bench/desktop.sh` runs the same Selkies, Xvfb and openbox as a jailoc
desktop, with a browser attached, and swaps only the capture and encoder:

| Mode | Capture and encoding |
|---|---|
| `x264` | Selkies `h264enc`: pixelflux grabs the screen and runs x264 on the full frame in the guest |
| `striped` | Selkies `h264enc-striped`, jailoc's default: x264 per horizontal stripe in the guest |
| `host` (macOS) | `daxbench capture` lets the X server write each frame into the DAX ring (MIT-SHM on the ring file); `daxbench serve` on the host copies it into an IOSurface buffer, encodes it with VideoToolbox (H.264, low-latency rate control, keyframes on request) and writes the access units into a second ring; `capture` hands them to Selkies |

The swap is a Python startup hook: `bench/hostenc/sitecustomize.py` replaces
`pixelflux.ScreenCapture` with `bench/hostenc/jailoc_hostenc.py` when
`JAILOC_HOSTENC` is set. In the two guest modes it keeps pixelflux and only
counts its frames, so all three modes log the same `stats` lines.
`daxbench respawn` restarts the desktop's Selkies with that environment, the
mode's `--encoder` and `--port=6090`, published on the host as
`http://127.0.0.1:18090` (`PORT`).

```sh
task
JAILOC=$PWD/dist/jailoc bash bench/desktop.sh
```

Open `http://127.0.0.1:18090` when the script asks, keep the tab visible
(browsers throttle hidden tabs) and reload it after each mode switch if it
doesn't reconnect by itself. Each mode runs three scenes for `SECS` seconds
after `WARMUP`: `idle` (the openbox desktop), `terminal` (an xterm scrolling
`ls -lR /usr`) and `video` (`ffplay` full screen, 30 fps of `testsrc2`). The
desktop is fixed at `SIZE` (1920x1080); `RESIZE=1` follows the browser window
instead.

Each scene logs:

- `guest N vCPUs busy` from `/proc/stat`, then CPU per guest command in % of
  one vCPU (`selkies` includes pixelflux and its encoder threads, `Xvfb`
  includes the screen copies, `daxbench` is the host-mode capture).
- `host: VM process` (all vCPUs and virtio devices of the VM) and `serve` (the
  host encoder), in % of one host core.
- The capture module's `stats` line: frames per second, chunks (stripes) per
  second, Mbit/s, keyframes, `pipeline_ms` (capture to Selkies, guest clock)
  and `encode_ms`. In host mode `pipeline_ms` covers the whole round trip:
  X server copy, host encode and the stream ring.
- In host mode, `serve`'s own line: encoder frames, dropped access units and
  host encode latency.

Logs of every process are in `$S/proj/logs` (`selkies-<mode>.log`,
`hostenc-<mode>.log`, `hostenc-host.log.capture`, `serve.log`). The prototype
sends no cursor updates and tracks no reference frames: Selkies' frame-loss
recovery asks for a keyframe instead.

## Protocol self-test without a VM

Both sides can run on one Linux or macOS machine against a local directory.
Local `MAP_SHARED` mappings are coherent, so `-assume-shared` stands in for DAX:

```sh
go build -o /tmp/daxbench ./bench/daxbench
mkdir -p /tmp/ring
/tmp/daxbench host -dir /tmp/ring &   # start the host side first
/tmp/daxbench guest -dir /tmp/ring -assume-shared -duration 2s
```

The guest side and `info` need Linux. The host side runs on macOS and Linux;
`-consume vt` and `vt-copy` only on macOS with cgo.
