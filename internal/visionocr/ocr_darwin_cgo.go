//go:build darwin && cgo

package visionocr

/*
#cgo CFLAGS: -x objective-c -fobjc-arc
#cgo LDFLAGS: -framework Vision -framework CoreGraphics -framework Foundation -framework ImageIO -framework Carbon

#include <stdlib.h>
#include <stdint.h>
#include <string.h>
#import <Foundation/Foundation.h>
#import <CoreGraphics/CoreGraphics.h>
#import <ImageIO/ImageIO.h>
#import <Vision/Vision.h>
#import <Carbon/Carbon.h>

typedef struct {
    char *text;
    double x;
    double y;
    double width;
    double height;
    double confidence;
} jarvis_ocr_match_t;

typedef struct {
    jarvis_ocr_match_t *matches;
    size_t count;
    int secure_input;
    char *err_msg;
} jarvis_ocr_result_t;

static int jarvis_is_secure_input_enabled(void) {
    return IsSecureEventInputEnabled() ? 1 : 0;
}

static void jarvis_ocr_free(jarvis_ocr_result_t *res) {
    if (!res) return;
    if (res->matches) {
        for (size_t i = 0; i < res->count; i++) {
            free(res->matches[i].text);
        }
        free(res->matches);
        res->matches = NULL;
    }
    if (res->err_msg) {
        free(res->err_msg);
        res->err_msg = NULL;
    }
    res->count = 0;
}

static jarvis_ocr_result_t jarvis_vision_recognize_png(
    const void *png_bytes,
    size_t png_len,
    int has_crop,
    double crop_x,
    double crop_y,
    double crop_w,
    double crop_h
) {
    jarvis_ocr_result_t out;
    memset(&out, 0, sizeof(out));

    if (IsSecureEventInputEnabled()) {
        out.secure_input = 1;
        return out;
    }
    if (!png_bytes || png_len == 0) {
        return out;
    }

    @autoreleasepool {
        NSData *data = [NSData dataWithBytes:png_bytes length:png_len];
        CGImageSourceRef src = CGImageSourceCreateWithData((__bridge CFDataRef)data, NULL);
        if (!src) {
            out.err_msg = strdup("visionocr: failed to create CGImageSource from PNG");
            return out;
        }
        CGImageRef image = CGImageSourceCreateImageAtIndex(src, 0, NULL);
        CFRelease(src);
        if (!image) {
            out.err_msg = strdup("visionocr: failed to decode CGImage from PNG");
            return out;
        }

        CGImageRef target = image;
        CGImageRef cropped = NULL;
        if (has_crop && crop_w > 0 && crop_h > 0) {
            CGRect rect = CGRectMake(crop_x, crop_y, crop_w, crop_h);
            cropped = CGImageCreateWithImageInRect(image, rect);
            if (cropped) {
                target = cropped;
            }
        }

        VNRecognizeTextRequest *request = [[VNRecognizeTextRequest alloc] init];
        request.recognitionLevel = VNRequestTextRecognitionLevelFast;
        request.usesLanguageCorrection = NO;

        VNImageRequestHandler *handler = [[VNImageRequestHandler alloc] initWithCGImage:target options:@{}];
        NSError *nsErr = nil;
        BOOL ok = [handler performRequests:@[request] error:&nsErr];
        if (cropped) {
            CGImageRelease(cropped);
        }
        CGImageRelease(image);

        if (!ok) {
            const char *msg = nsErr ? [[nsErr localizedDescription] UTF8String] : "visionocr: VNImageRequestHandler failed";
            out.err_msg = strdup(msg ? msg : "visionocr: performRequests failed");
            return out;
        }

        NSArray<VNRecognizedTextObservation *> *observations = request.results;
        if (!observations || observations.count == 0) {
            return out;
        }

        jarvis_ocr_match_t *items = (jarvis_ocr_match_t *)calloc(observations.count, sizeof(jarvis_ocr_match_t));
        if (!items) {
            out.err_msg = strdup("visionocr: out of memory");
            return out;
        }

        size_t n = 0;
        for (VNRecognizedTextObservation *obs in observations) {
            NSArray<VNRecognizedText *> *candidates = [obs topCandidates:1];
            if (!candidates || candidates.count == 0) {
                continue;
            }
            VNRecognizedText *top = candidates[0];
            NSString *str = top.string;
            if (!str || str.length == 0) {
                continue;
            }
            const char *utf8 = [str UTF8String];
            if (!utf8 || utf8[0] == '\0') {
                continue;
            }
            CGRect bb = obs.boundingBox;
            items[n].text = strdup(utf8);
            items[n].x = (double)bb.origin.x;
            items[n].y = (double)bb.origin.y;
            items[n].width = (double)bb.size.width;
            items[n].height = (double)bb.size.height;
            items[n].confidence = (double)top.confidence;
            n++;
        }
        out.matches = items;
        out.count = n;
    }
    return out;
}
*/
import "C"

import (
	"context"
	"errors"
	"unsafe"
)

// Available reports whether the in-process macOS Apple Vision OCR engine is
// compiled into this build.
func Available() bool { return true }

// IsSecureInputActive queries macOS Carbon IsSecureEventInputEnabled().
func IsSecureInputActive() bool {
	return C.jarvis_is_secure_input_enabled() != 0
}

func recognizePlatform(ctx context.Context, req Request) ([]Match, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	if IsSecureInputActive() {
		return nil, nil
	}
	if len(req.ImagePNG) == 0 {
		return nil, nil
	}

	var hasCrop C.int
	var cropX, cropY, cropW, cropH C.double
	if req.CropRect != nil && req.CropRect.Width > 0 && req.CropRect.Height > 0 {
		hasCrop = 1
		cropX = C.double(req.CropRect.X)
		cropY = C.double(req.CropRect.Y)
		cropW = C.double(req.CropRect.Width)
		cropH = C.double(req.CropRect.Height)
	}

	res := C.jarvis_vision_recognize_png(
		unsafe.Pointer(&req.ImagePNG[0]),
		C.size_t(len(req.ImagePNG)),
		hasCrop,
		cropX,
		cropY,
		cropW,
		cropH,
	)
	defer C.jarvis_ocr_free(&res)

	if res.secure_input != 0 {
		return nil, nil
	}
	if res.err_msg != nil {
		return nil, errors.New(C.GoString(res.err_msg))
	}
	if res.count == 0 || res.matches == nil {
		return nil, nil
	}

	// Map Vision normalized coordinates (bottom-left origin in [0,1]) to
	// top-left window coordinates.
	winW := req.WindowBounds.Width
	winH := req.WindowBounds.Height
	if winW <= 0 && req.ImageWidth > 0 {
		winW = float64(req.ImageWidth)
	}
	if winH <= 0 && req.ImageHeight > 0 {
		winH = float64(req.ImageHeight)
	}

	cMatches := unsafe.Slice(res.matches, int(res.count))
	matches := make([]Match, 0, len(cMatches))
	for _, cm := range cMatches {
		nx := float64(cm.x)
		ny := float64(cm.y)
		nw := float64(cm.width)
		nh := float64(cm.height)
		// Flip Y from Vision bottom-left origin to top-left window points.
		x := req.WindowBounds.X + nx*winW
		y := req.WindowBounds.Y + (1.0-ny-nh)*winH
		w := nw * winW
		h := nh * winH
		matches = append(matches, Match{
			Text:       C.GoString(cm.text),
			Bounds:     Rect{X: x, Y: y, Width: w, Height: h},
			Confidence: float64(cm.confidence),
		})
	}
	return matches, nil
}
