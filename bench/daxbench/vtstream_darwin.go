//go:build darwin && cgo

package main

/*
#include <stddef.h>
#include <stdint.h>

typedef struct vtenc vtenc;

int32_t vt_open(int32_t width, int32_t height, int32_t nv12, int32_t fps, int32_t bitrate, int32_t keyint,
		int32_t low_latency, int32_t profile, int32_t emit, vtenc **out, char *warn, size_t warnlen);
int32_t vt_encode_copy(vtenc *e, void *base, uint64_t seq, int32_t key, int64_t pts_us);
void vt_set_rate(vtenc *e, int32_t bitrate, int32_t fps);
int32_t vt_flush(vtenc *e);
void vt_close(vtenc *e);
*/
import "C"

import (
	"fmt"
	"os"
	"sync"
	"time"
	"unsafe"
)

// vtStream is the VideoToolbox encoder of `daxbench serve`: every frame is
// copied into an IOSurface buffer from the session's pool (the fastest mode
// of the bench), and every access unit goes to the sink as Annex B.
type vtStream struct {
	e    *C.vtenc
	w, h int
	sink auSink

	mu      sync.Mutex
	pending map[uint64]vtPending
}

type vtPending struct {
	captureNs uint64
	submitted time.Time
}

// activeStream is the session the C callback reports to; serve runs one at
// a time.
var activeStream *vtStream

var profiles = map[string]C.int32_t{"baseline": 1, "main": 2, "high": 3}

func newVTStream(o serveOptions, w, h, kbps int, fps float64, sink auSink) (streamEncoder, error) {
	profile, ok := profiles[o.profile]
	if !ok {
		return nil, fmt.Errorf("-profile %q: want baseline, main or high", o.profile)
	}
	low := C.int32_t(0)
	if o.lowLatency {
		low = 1
	}
	warn := make([]byte, 512)
	var e *C.vtenc
	st := C.vt_open(C.int32_t(w), C.int32_t(h), 0, C.int32_t(max(fps, 1)), C.int32_t(kbps*1000), C.int32_t(o.keyint),
		low, profile, 1, &e, (*C.char)(unsafe.Pointer(&warn[0])), C.size_t(len(warn)))
	if st != 0 {
		return nil, fmt.Errorf("create VideoToolbox H.264 session %dx%d: OSStatus %d", w, h, int32(st))
	}
	if msg := C.GoString((*C.char)(unsafe.Pointer(&warn[0]))); msg != "" {
		fmt.Fprintf(os.Stderr, "serve: vt: warning: %s\n", msg)
	}
	v := &vtStream{e: e, w: w, h: h, sink: sink, pending: map[uint64]vtPending{}}
	activeStream = v
	return v, nil
}

func (v *vtStream) encode(frame []byte, seq, captureNs uint64, key bool) error {
	v.mu.Lock()
	v.pending[seq] = vtPending{captureNs: captureNs, submitted: time.Now()}
	v.mu.Unlock()
	k := C.int32_t(0)
	if key {
		k = 1
	}
	if st := C.vt_encode_copy(v.e, unsafe.Pointer(&frame[0]), C.uint64_t(seq), k, C.int64_t(captureNs/1000)); st != 0 {
		return fmt.Errorf("encode frame %d: OSStatus %d", seq, int32(st))
	}
	return nil
}

func (v *vtStream) setRate(kbps int, fps float64) {
	C.vt_set_rate(v.e, C.int32_t(kbps*1000), C.int32_t(max(fps, 1)))
}

func (v *vtStream) close() {
	C.vt_flush(v.e)
	C.vt_close(v.e)
	activeStream = nil
}

//export goVTStream
func goVTStream(seq C.uint64_t, status C.int32_t, data *C.uint8_t, n C.size_t, key, dropped C.int) {
	v := activeStream
	if v == nil {
		return
	}
	v.mu.Lock()
	p := v.pending[uint64(seq)]
	delete(v.pending, uint64(seq))
	v.mu.Unlock()
	if status != 0 || dropped != 0 || data == nil {
		fmt.Fprintf(os.Stderr, "serve: vt: frame %d not encoded (status %d, dropped %d)\n", uint64(seq), int32(status), int(dropped))
		return
	}
	h := auRecord{seq: uint64(seq), captureNs: p.captureNs, width: uint16(v.w), height: uint16(v.h),
		encodeNs: uint32(min(time.Since(p.submitted), time.Duration(1<<32-1)))}
	if key != 0 {
		h.flags = auKey
	}
	v.sink(h, unsafe.Slice((*byte)(unsafe.Pointer(data)), int(n)))
}
