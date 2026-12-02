//go:build darwin && cgo

#include <stdio.h>
#include <stdlib.h>
#include <string.h>

#include <CoreFoundation/CoreFoundation.h>
#include <CoreMedia/CoreMedia.h>
#include <CoreVideo/CoreVideo.h>
#include <VideoToolbox/VideoToolbox.h>

#include "_cgo_export.h"

struct vtenc {
	VTCompressionSessionRef session;
	int32_t width, height, nv12, fps;
	// emit: hand every access unit to goVTStream as Annex B (start codes,
	// SPS and PPS before key frames) instead of counting it in goVTOutput.
	int32_t emit;
};

static int is_key(CMSampleBufferRef sb) {
	CFArrayRef att = CMSampleBufferGetSampleAttachmentsArray(sb, false);
	if (att != NULL && CFArrayGetCount(att) > 0) {
		CFDictionaryRef d = CFArrayGetValueAtIndex(att, 0);
		const void *not_sync = NULL;
		if (CFDictionaryGetValueIfPresent(d, kCMSampleAttachmentKey_NotSync, &not_sync) &&
		    CFBooleanGetValue((CFBooleanRef)not_sync)) {
			return 0;
		}
	}
	return 1;
}

static const uint8_t start_code[4] = {0, 0, 0, 1};

// emit_annexb converts the length-prefixed AVCC sample to Annex B and hands
// it to goVTStream.
static void emit_annexb(uint64_t seq, CMSampleBufferRef sb, int key) {
	CMBlockBufferRef bb = CMSampleBufferGetDataBuffer(sb);
	CMFormatDescriptionRef fd = CMSampleBufferGetFormatDescription(sb);
	size_t total = CMBlockBufferGetDataLength(bb);
	size_t nps = 0;
	int nal_len = 4;
	OSStatus st = CMVideoFormatDescriptionGetH264ParameterSetAtIndex(fd, 0, NULL, NULL, &nps, &nal_len);
	if (st != noErr || nal_len < 1 || nal_len > 4) {
		goVTStream(seq, st != noErr ? st : -1, NULL, 0, key, 0);
		return;
	}
	size_t ps_bytes = 0;
	for (size_t i = 0; key && i < nps; i++) {
		const uint8_t *ps = NULL;
		size_t n = 0;
		if (CMVideoFormatDescriptionGetH264ParameterSetAtIndex(fd, i, &ps, &n, NULL, NULL) == noErr) {
			ps_bytes += sizeof(start_code) + n;
		}
	}
	uint8_t *raw = malloc(total);
	// Every NAL unit is at least nal_len+1 bytes and grows by at most 3.
	uint8_t *out = malloc(ps_bytes + total + (total / ((size_t)nal_len + 1) + 1) * 3);
	size_t o = 0;
	if (raw == NULL || out == NULL || CMBlockBufferCopyDataBytes(bb, 0, total, raw) != kCMBlockBufferNoErr) {
		free(raw);
		free(out);
		goVTStream(seq, -1, NULL, 0, key, 0);
		return;
	}
	for (size_t i = 0; key && i < nps; i++) {
		const uint8_t *ps = NULL;
		size_t n = 0;
		if (CMVideoFormatDescriptionGetH264ParameterSetAtIndex(fd, i, &ps, &n, NULL, NULL) == noErr) {
			memcpy(out + o, start_code, sizeof(start_code));
			memcpy(out + o + sizeof(start_code), ps, n);
			o += sizeof(start_code) + n;
		}
	}
	for (size_t i = 0; i + (size_t)nal_len <= total;) {
		size_t n = 0;
		for (int k = 0; k < nal_len; k++) {
			n = n << 8 | raw[i + (size_t)k];
		}
		i += (size_t)nal_len;
		if (n > total - i) {
			break;
		}
		memcpy(out + o, start_code, sizeof(start_code));
		memcpy(out + o + sizeof(start_code), raw + i, n);
		o += sizeof(start_code) + n;
		i += n;
	}
	goVTStream(seq, 0, out, o, key, 0);
	free(raw);
	free(out);
}

static void output_cb(void *refcon, void *frame_refcon, OSStatus status, VTEncodeInfoFlags flags, CMSampleBufferRef sb) {
	vtenc *e = refcon;
	uint64_t seq = (uint64_t)(uintptr_t)frame_refcon;
	int dropped = (flags & kVTEncodeInfo_FrameDropped) != 0;
	int ok = status == noErr && sb != NULL && !dropped;
	if (e->emit) {
		if (ok && CMSampleBufferGetDataBuffer(sb) != NULL) {
			emit_annexb(seq, sb, is_key(sb));
		} else {
			goVTStream(seq, (int32_t)status, NULL, 0, 0, 1);
		}
		return;
	}
	size_t bytes = 0;
	int key = 0;
	if (status == noErr && sb != NULL) {
		bytes = CMSampleBufferGetTotalSampleSize(sb);
		key = is_key(sb);
	}
	goVTOutput(seq, (int32_t)status, bytes, key, dropped);
}

static void release_cb(void *refcon, const void *base) {
	(void)base;
	goVTRelease((uint64_t)(uintptr_t)refcon);
}

static void release_planar_cb(void *refcon, const void *data, size_t size, size_t planes, const void *addrs[]) {
	(void)data;
	(void)size;
	(void)planes;
	(void)addrs;
	goVTRelease((uint64_t)(uintptr_t)refcon);
}

static OSType pixel_format(int32_t nv12) {
	return nv12 ? kCVPixelFormatType_420YpCbCr8BiPlanarVideoRange : kCVPixelFormatType_32BGRA;
}

static CFNumberRef num(int32_t v) { return CFNumberCreate(NULL, kCFNumberSInt32Type, &v); }

// set_prop sets one session property and appends a warning to warn when the
// encoder rejects it, so an ignored setting is visible in the results.
static void set_prop(VTCompressionSessionRef s, CFStringRef key, CFTypeRef value, const char *name, char *warn, size_t warnlen) {
	OSStatus st = VTSessionSetProperty(s, key, value);
	if (st != noErr) {
		size_t n = strlen(warn);
		if (n < warnlen) {
			snprintf(warn + n, warnlen - n, "%s%s rejected (%d)", n ? ", " : "", name, (int)st);
		}
	}
}

// vt_open creates a hardware H.264 session. profile is 0 (encoder default),
// 1 (constrained baseline), 2 (main) or 3 (high), each at the automatic
// level; emit selects the output path (see struct vtenc).
int32_t vt_open(int32_t width, int32_t height, int32_t nv12, int32_t fps, int32_t bitrate, int32_t keyint,
		int32_t low_latency, int32_t profile, int32_t emit, vtenc **out, char *warn, size_t warnlen) {
	CFMutableDictionaryRef spec = CFDictionaryCreateMutable(NULL, 0, &kCFTypeDictionaryKeyCallBacks,
								&kCFTypeDictionaryValueCallBacks);
	CFDictionarySetValue(spec, kVTVideoEncoderSpecification_RequireHardwareAcceleratedVideoEncoder, kCFBooleanTrue);
	if (low_latency) {
		CFDictionarySetValue(spec, kVTVideoEncoderSpecification_EnableLowLatencyRateControl, kCFBooleanTrue);
	}

	CFMutableDictionaryRef attrs = CFDictionaryCreateMutable(NULL, 0, &kCFTypeDictionaryKeyCallBacks,
								 &kCFTypeDictionaryValueCallBacks);
	CFNumberRef fmt = num((int32_t)pixel_format(nv12)), w = num(width), h = num(height);
	CFDictionaryRef iosurface = CFDictionaryCreate(NULL, NULL, NULL, 0, &kCFTypeDictionaryKeyCallBacks,
						       &kCFTypeDictionaryValueCallBacks);
	CFDictionarySetValue(attrs, kCVPixelBufferPixelFormatTypeKey, fmt);
	CFDictionarySetValue(attrs, kCVPixelBufferWidthKey, w);
	CFDictionarySetValue(attrs, kCVPixelBufferHeightKey, h);
	CFDictionarySetValue(attrs, kCVPixelBufferIOSurfacePropertiesKey, iosurface);

	vtenc *e = calloc(1, sizeof(*e));
	e->width = width;
	e->height = height;
	e->nv12 = nv12;
	e->fps = fps;
	e->emit = emit;
	VTCompressionSessionRef s = NULL;
	OSStatus st = VTCompressionSessionCreate(NULL, width, height, kCMVideoCodecType_H264, spec, attrs, NULL,
						 output_cb, e, &s);
	CFRelease(iosurface);
	CFRelease(fmt);
	CFRelease(w);
	CFRelease(h);
	CFRelease(attrs);
	CFRelease(spec);
	if (st != noErr) {
		free(e);
		return st;
	}

	CFNumberRef v;
	set_prop(s, kVTCompressionPropertyKey_RealTime, kCFBooleanTrue, "RealTime", warn, warnlen);
	set_prop(s, kVTCompressionPropertyKey_AllowFrameReordering, kCFBooleanFalse, "AllowFrameReordering", warn,
		 warnlen);
	v = num(bitrate);
	set_prop(s, kVTCompressionPropertyKey_AverageBitRate, v, "AverageBitRate", warn, warnlen);
	CFRelease(v);
	v = num(fps);
	set_prop(s, kVTCompressionPropertyKey_ExpectedFrameRate, v, "ExpectedFrameRate", warn, warnlen);
	CFRelease(v);
	v = num(keyint);
	set_prop(s, kVTCompressionPropertyKey_MaxKeyFrameInterval, v, "MaxKeyFrameInterval", warn, warnlen);
	CFRelease(v);
	CFStringRef levels[] = {NULL, kVTProfileLevel_H264_ConstrainedBaseline_AutoLevel, kVTProfileLevel_H264_Main_AutoLevel,
				kVTProfileLevel_H264_High_AutoLevel};
	if (profile > 0 && profile < 4) {
		set_prop(s, kVTCompressionPropertyKey_ProfileLevel, levels[profile], "ProfileLevel", warn, warnlen);
	}

	st = VTCompressionSessionPrepareToEncodeFrames(s);
	if (st != noErr) {
		VTCompressionSessionInvalidate(s);
		CFRelease(s);
		free(e);
		return st;
	}
	e->session = s;
	*out = e;
	return noErr;
}

// submit encodes pb with the presentation time pts_us (microseconds), or
// seq frame intervals when pts_us is negative.
static int32_t submit(vtenc *e, CVPixelBufferRef pb, uint64_t seq, int32_t key, int64_t pts_us) {
	CFDictionaryRef props = NULL;
	if (key) {
		const void *k[] = {kVTEncodeFrameOptionKey_ForceKeyFrame};
		const void *v[] = {kCFBooleanTrue};
		props = CFDictionaryCreate(NULL, k, v, 1, &kCFTypeDictionaryKeyCallBacks, &kCFTypeDictionaryValueCallBacks);
	}
	CMTime pts = pts_us < 0 ? CMTimeMake((int64_t)seq, e->fps) : CMTimeMake(pts_us, 1000000);
	OSStatus st = VTCompressionSessionEncodeFrame(e->session, pb, pts, kCMTimeInvalid, props, (void *)(uintptr_t)seq,
						      NULL);
	if (props != NULL) {
		CFRelease(props);
	}
	CVPixelBufferRelease(pb);
	return st;
}

// vt_encode_wrap encodes the frame at base in place: the pixel buffer points
// into the DAX slot, and goVTRelease(seq) runs once VideoToolbox is done
// with it.
int32_t vt_encode_wrap(vtenc *e, void *base, uint64_t seq) {
	CVPixelBufferRef pb = NULL;
	CVReturn cr;
	void *refcon = (void *)(uintptr_t)seq;
	if (e->nv12) {
		void *planes[2] = {base, (uint8_t *)base + (size_t)e->width * e->height};
		size_t pw[2] = {(size_t)e->width, (size_t)e->width / 2};
		size_t ph[2] = {(size_t)e->height, (size_t)e->height / 2};
		size_t bpr[2] = {(size_t)e->width, (size_t)e->width};
		cr = CVPixelBufferCreateWithPlanarBytes(NULL, e->width, e->height, pixel_format(1), NULL, 0, 2, planes,
							pw, ph, bpr, release_planar_cb, refcon, NULL, &pb);
	} else {
		cr = CVPixelBufferCreateWithBytes(NULL, e->width, e->height, pixel_format(0), base,
						  (size_t)e->width * 4, release_cb, refcon, NULL, &pb);
	}
	if (cr != kCVReturnSuccess) {
		return cr;
	}
	return submit(e, pb, seq, 0, -1);
}

static void copy_plane(uint8_t *dst, size_t dst_bpr, const uint8_t *src, size_t src_bpr, size_t rows) {
	if (dst_bpr == src_bpr) {
		memcpy(dst, src, src_bpr * rows);
		return;
	}
	for (size_t i = 0; i < rows; i++) {
		memcpy(dst + i * dst_bpr, src + i * src_bpr, src_bpr);
	}
}

// vt_encode_copy copies the frame at base into an IOSurface-backed buffer
// from the session's pool and encodes that, as a key frame when key is set,
// at pts_us (see submit); the slot is free on return.
int32_t vt_encode_copy(vtenc *e, void *base, uint64_t seq, int32_t key, int64_t pts_us) {
	CVPixelBufferPoolRef pool = VTCompressionSessionGetPixelBufferPool(e->session);
	if (pool == NULL) {
		return kCVReturnPoolAllocationFailed;
	}
	CVPixelBufferRef pb = NULL;
	CVReturn cr = CVPixelBufferPoolCreatePixelBuffer(NULL, pool, &pb);
	if (cr != kCVReturnSuccess) {
		return cr;
	}
	CVPixelBufferLockBaseAddress(pb, 0);
	const uint8_t *src = base;
	if (e->nv12) {
		size_t y = (size_t)e->width * e->height;
		copy_plane(CVPixelBufferGetBaseAddressOfPlane(pb, 0), CVPixelBufferGetBytesPerRowOfPlane(pb, 0), src,
			   e->width, e->height);
		copy_plane(CVPixelBufferGetBaseAddressOfPlane(pb, 1), CVPixelBufferGetBytesPerRowOfPlane(pb, 1),
			   src + y, e->width, e->height / 2);
	} else {
		copy_plane(CVPixelBufferGetBaseAddress(pb), CVPixelBufferGetBytesPerRow(pb), src, (size_t)e->width * 4,
			   e->height);
	}
	CVPixelBufferUnlockBaseAddress(pb, 0);
	return submit(e, pb, seq, key, pts_us);
}

// vt_set_rate changes the target bit rate and frame rate of a running
// session.
void vt_set_rate(vtenc *e, int32_t bitrate, int32_t fps) {
	CFNumberRef v = num(bitrate);
	VTSessionSetProperty(e->session, kVTCompressionPropertyKey_AverageBitRate, v);
	CFRelease(v);
	v = num(fps);
	VTSessionSetProperty(e->session, kVTCompressionPropertyKey_ExpectedFrameRate, v);
	CFRelease(v);
}

// vt_flush blocks until every submitted frame is emitted.
int32_t vt_flush(vtenc *e) { return VTCompressionSessionCompleteFrames(e->session, kCMTimeInvalid); }

void vt_close(vtenc *e) {
	VTCompressionSessionInvalidate(e->session);
	CFRelease(e->session);
	free(e);
}
