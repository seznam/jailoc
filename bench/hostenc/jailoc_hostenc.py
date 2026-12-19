"""Replace pixelflux's ScreenCapture for the jailoc desktop benchmark.

sitecustomize.py calls install() with the value of JAILOC_HOSTENC:

  stats  keep pixelflux (capture and encoding in the guest) and log its
         frame statistics
  host   capture with "daxbench capture" into the DAX frames share, encode
         on the host with VideoToolbox ("daxbench serve") and hand the
         encoded access units to Selkies as pixelflux H.264 frames

Both modes write the same "stats" lines to JAILOC_HOSTENC_LOG, so
bench/desktop.sh compares them line by line.

The host mode is a prototype: one full-frame H.264 stream, keyframes only
on request (Selkies asks for one when a client connects or loses a frame),
no cursor updates, no reference-frame tracking.
"""

import os
import struct
import subprocess
import sys
import threading
import time

LOG_PATH = os.environ.get("JAILOC_HOSTENC_LOG", "/tmp/jailoc-hostenc.log")
BIN = os.environ.get("JAILOC_HOSTENC_BIN", "daxbench")
FRAMES_DIR = os.environ.get("JAILOC_HOSTENC_DIR", "/run/jailoc/frames")
STATS_EVERY = float(os.environ.get("JAILOC_HOSTENC_STATS", "5"))

# Records "daxbench capture" writes to stdout (auRecord in daxbench/desktop.go):
# length, flags, frame sequence, capture ns (CLOCK_MONOTONIC), host encode ns,
# width, height.
RECORD = struct.Struct("<IIQQIHH")
AU_KEY = 1

# pixelflux's 12-byte video header (codec.rs push_video_header): wire type,
# frame type | codec << 4, then big-endian frame ID, stripe y, width, height and
# reference frame ID.
VIDEO_HEADER = struct.Struct(">BBHHHHH")
WIRE_VIDEO = 0x04
CODEC_H264 = 1
FRAME_DELTA = 0x00
FRAME_KEY = 0x01

_log_lock = threading.Lock()


def log(msg):
    with _log_lock, open(LOG_PATH, "a") as f:
        f.write(f"{time.strftime('%H:%M:%S')} {msg}\n")


def _cpu_seconds(pid):
    """User plus system CPU seconds of pid, from /proc."""
    try:
        with open(f"/proc/{pid}/stat") as f:
            fields = f.read().rsplit(")", 1)[1].split()
    except OSError:
        return 0.0
    return (int(fields[11]) + int(fields[12])) / os.sysconf("SC_CLK_TCK")


def _pct(values, q):
    if not values:
        return 0.0
    values = sorted(values)
    return values[min(len(values) - 1, int(q * len(values)))]


class Stats:
    """Frame statistics of one capture module, logged every STATS_EVERY s."""

    def __init__(self, mode):
        self.mode = mode
        self.lock = threading.Lock()
        self.helper_pid = None  # daxbench capture in host mode
        self.size = "?"
        self._reset()
        self._last_cpu = (_cpu_seconds(os.getpid()), 0.0)
        self._last_t = time.monotonic()
        threading.Thread(target=self._loop, name="jailoc-hostenc-stats", daemon=True).start()

    def _reset(self):
        self.frames = 0  # distinct frame IDs: a striped frame counts once
        self.chunks = 0
        self.bytes = 0
        self.keys = 0
        self.pipeline = []  # capture -> handed to Selkies, ms
        self.encode = []  # encode start -> end, ms
        self._last_id = None

    def record(self, frame, now_ns):
        """Account one frame object before Selkies sees it."""
        view = memoryview(frame)
        n = len(view)
        key = n > 1 and view[0] == WIRE_VIDEO and view[1] & 0x0F == FRAME_KEY
        fid = getattr(frame, "frame_id", None)
        cap = getattr(frame, "capture_ns", None)
        start = getattr(frame, "encode_start_ns", None)
        end = getattr(frame, "encode_end_ns", None)
        with self.lock:
            self.chunks += 1
            self.bytes += n
            if fid != self._last_id:
                self.frames += 1
                self._last_id = fid
            if key:
                self.keys += 1
            if cap:
                self.pipeline.append((now_ns - cap) / 1e6)
            if start and end:
                self.encode.append((end - start) / 1e6)

    def wrap(self, callback):
        def counted(frame):
            if frame is not None:
                try:
                    self.record(frame, time.monotonic_ns())
                except Exception as err:  # statistics must not break the stream
                    log(f"stats: {err!r}")
            return callback(frame)

        return counted

    def _loop(self):
        while True:
            time.sleep(STATS_EVERY)
            now = time.monotonic()
            cpu = (_cpu_seconds(os.getpid()), _cpu_seconds(self.helper_pid) if self.helper_pid else 0.0)
            wall = max(now - self._last_t, 1e-9)
            with self.lock:
                p, e = self.pipeline, self.encode
                line = (
                    f"stats mode={self.mode} size={self.size} fps={self.frames / wall:.1f} "
                    f"chunks/s={self.chunks / wall:.1f} mbps={self.bytes * 8 / wall / 1e6:.2f} keyframes={self.keys} "
                    f"pipeline_ms p50={_pct(p, .5):.1f} p90={_pct(p, .9):.1f} p99={_pct(p, .99):.1f} "
                    f"encode_ms p50={_pct(e, .5):.1f} p90={_pct(e, .9):.1f} "
                    f"cpu_selkies={100 * (cpu[0] - self._last_cpu[0]) / wall:.1f}% "
                    f"cpu_capture={100 * max(cpu[1] - self._last_cpu[1], 0) / wall:.1f}%"
                )
                self._reset()
            self._last_cpu, self._last_t = cpu, now
            log(line)


class _Frame(bytes):
    """A pixelflux StripeFrame look-alike: the wire bytes plus the attributes
    Selkies and pixelflux consumers read."""


class StatsCapture:
    """Stock pixelflux with its frames counted on the way to Selkies."""

    def __init__(self, real):
        self._real = real()
        self._stats = Stats("pixelflux")

    def start_capture(self, callback, settings):
        self._stats.size = f"{settings.capture_width}x{settings.capture_height}"
        log(f"start_capture pixelflux {self._stats.size} codec={getattr(settings, 'codec', '?')}")
        return self._real.start_capture(self._stats.wrap(callback), settings)

    def stop_capture(self):
        log("stop_capture pixelflux")
        return self._real.stop_capture()

    def __getattr__(self, name):
        return getattr(self._real, name)


class HostCapture:
    """Capture through "daxbench capture", encode on the host."""

    def __init__(self):
        self._stats = Stats("host")
        self._proc = None
        self._reader = None
        self._send_lock = threading.Lock()
        self._frame_id = 0
        self._cursor_callback = None
        self._totals_lock = threading.Lock()
        self._totals = {"frames": 0, "encode_ns": 0, "pipeline_ns": 0}
        self._peaks = {}
        self._warned = set()

    @property
    def is_capturing(self):
        return self._proc is not None and self._proc.poll() is None

    def set_cursor_callback(self, callback):
        self._cursor_callback = callback  # the prototype sends no cursor updates

    def start_capture(self, callback, settings):
        self.stop_capture()
        fps = getattr(settings, "target_fps", 0) or 60
        kbps = getattr(settings, "video_bitrate_kbps", 0) or 8000
        w, h = settings.capture_width, settings.capture_height
        x, y = getattr(settings, "capture_x", 0), getattr(settings, "capture_y", 0)
        args = [BIN, "capture", "-dir", FRAMES_DIR, "-fps", f"{fps:g}", "-bitrate", str(int(kbps))]
        if w and h:
            args += ["-region", f"{x},{y},{w}x{h}"]
        self._stats.size = f"{w}x{h}"
        log(f"start_capture host {w}x{h}+{x}+{y} fps={fps:g} bitrate={kbps}k: {' '.join(args)}")
        errlog = open(LOG_PATH + ".capture", "ab")
        try:
            self._proc = subprocess.Popen(args, stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=errlog)
        finally:
            errlog.close()
        self._stats.helper_pid = self._proc.pid
        self._reader = threading.Thread(
            target=self._read, args=(self._proc, callback), name="jailoc-hostenc-reader", daemon=True
        )
        self._reader.start()

    def _read(self, proc, callback):
        out = proc.stdout
        while True:
            hdr = out.read(RECORD.size)
            if len(hdr) < RECORD.size:
                break
            n, flags, _seq, cap_ns, enc_ns, w, h = RECORD.unpack(hdr)
            data = out.read(n)
            if len(data) < n:
                break
            now = time.monotonic_ns()
            self._frame_id = (self._frame_id + 1) & 0xFFFF
            fid = self._frame_id
            ftype = FRAME_KEY if flags & AU_KEY else FRAME_DELTA
            frame = _Frame(VIDEO_HEADER.pack(WIRE_VIDEO, ftype | CODEC_H264 << 4, fid, 0, w, h, fid) + data)
            frame.frame_id = fid
            frame.data_type = 1  # H.264
            frame.stripe_y_start = 0
            frame.stripe_height = h
            frame.capture_ns = cap_ns
            frame.encode_end_ns = now
            frame.encode_start_ns = max(cap_ns, now - enc_ns)
            frame.reference_frame_id = -2  # untracked
            with self._totals_lock:
                t = self._totals
                t["frames"] += 1
                t["encode_ns"] += enc_ns
                t["pipeline_ns"] += now - cap_ns
                p = self._peaks
                p["pipeline_min_ns"] = min(p.get("pipeline_min_ns", now - cap_ns), now - cap_ns)
                p["pipeline_max_ns"] = max(p.get("pipeline_max_ns", 0), now - cap_ns)
                p["frame_max_bytes"] = max(p.get("frame_max_bytes", 0), len(frame))
            self._stats.record(frame, now)
            try:
                callback(frame)
            except Exception as err:
                log(f"selkies frame callback: {err!r}")
        log(f"capture helper ended: exit {proc.wait()} (stderr in {LOG_PATH}.capture)")

    def _send(self, line):
        with self._send_lock:
            proc = self._proc
            if proc is None or proc.poll() is not None:
                return
            try:
                proc.stdin.write(line.encode() + b"\n")
                proc.stdin.flush()
            except (BrokenPipeError, ValueError) as err:
                log(f"control {line!r}: {err!r}")

    def stop_capture(self):
        proc, self._proc = self._proc, None
        if proc is None:
            return
        log("stop_capture host")
        try:
            proc.stdin.close()  # capture ends on EOF
        except OSError:
            pass
        try:
            proc.wait(timeout=5)
        except subprocess.TimeoutExpired:
            proc.kill()
            proc.wait()
        if self._reader is not None:
            self._reader.join(timeout=5)
        self._stats.helper_pid = None

    def request_idr_frame(self, *_args, **_kwargs):
        self._send("idr")

    def invalidate_reference(self, *_args, **_kwargs):
        # No reference tracking: recover the way a new client does.
        self._send("idr")

    def acknowledge_reference(self, *_args, **_kwargs):
        pass

    def update_video_bitrate(self, kbps, *_args, **_kwargs):
        self._send(f"bitrate {int(kbps)}")

    def update_framerate(self, fps, *_args, **_kwargs):
        self._send(f"fps {float(fps):g}")

    def update_tunables(self, settings, *_args, **_kwargs):
        kbps = getattr(settings, "video_bitrate_kbps", 0)
        fps = getattr(settings, "target_fps", 0)
        if kbps:
            self.update_video_bitrate(kbps)
        if fps:
            self.update_framerate(fps)

    def update_capture_region(self, x, y, w, h, *_args, **_kwargs):
        self._stats.size = f"{w}x{h}"
        self._send(f"region {int(x)} {int(y)} {int(w)} {int(h)}")

    def update_link_rate(self, *_args, **_kwargs):
        pass

    def capture_state(self, *_args, **_kwargs):
        return ("capturing" if self.is_capturing else "stopped", None)

    def stream_info(self):
        return {"encoder": "VideoToolbox H.264 on the host (jailoc DAX prototype)", "codec": "h264", "hardware": True}

    def stream_stats(self):
        with self._totals_lock:
            stats = dict(self._totals, **self._peaks)
            self._peaks = {}
        return stats

    def __getattr__(self, name):
        # Anything Selkies calls that the prototype lacks becomes a logged
        # no-op, so the stream keeps running and the log shows the gap.
        if name.startswith("__"):
            raise AttributeError(name)
        if name not in self._warned:
            self._warned.add(name)
            log(f"selkies called ScreenCapture.{name}, which the prototype does not implement")
        return lambda *_args, **_kwargs: None


def install(mode):
    import pixelflux

    real = pixelflux.ScreenCapture
    if mode == "stats":
        pixelflux.ScreenCapture = lambda: StatsCapture(real)
    elif mode == "host":
        pixelflux.ScreenCapture = HostCapture
    else:
        raise ValueError(f"JAILOC_HOSTENC={mode!r}: want stats or host")
    log(f"installed mode={mode} pid={os.getpid()} argv={sys.argv}")
