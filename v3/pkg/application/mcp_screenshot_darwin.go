//go:build mcp && darwin && !ios && !server && !purego

package application

/*
#cgo CFLAGS: -mmacosx-version-min=10.13 -x objective-c
#cgo LDFLAGS: -framework Cocoa -framework WebKit -framework ScreenCaptureKit

#include "webview_window_darwin.h"
#import <ScreenCaptureKit/ScreenCaptureKit.h>

extern void mcpScreenshotDone(unsigned int id, void* data, int length, bool composited, char* error);

static void mcpSendScreenshot(unsigned int id, CGImageRef image, bool composited) {
	NSBitmapImageRep* rep = [[[NSBitmapImageRep alloc] initWithCGImage:image] autorelease];
	NSData* png = [rep representationUsingType:NSBitmapImageFileTypePNG properties:@{}];
	mcpScreenshotDone(id, (void*)[png bytes], (int)[png length], composited, NULL);
}

// takeSnapshot loses backdrop-filter blur, so the window is captured as composited on screen; WebKit stops
// drawing a covered or minimized window, whose composited content would be stale. Unavailable: handler gets NULL.
static void mcpCaptureComposited(NSWindow* window, CGRect rect, size_t width, size_t height, void (^handler)(CGImageRef)) {
	if (!(window.occlusionState & NSWindowOcclusionStateVisible)) {
		handler(NULL);
		return;
	}

	if (@available(macOS 14.4, *)) {
		CGWindowID windowID = (CGWindowID)window.windowNumber;
		CGSize frame = window.frame.size;
		CGFloat backingScale = window.backingScaleFactor;

		[SCShareableContent getCurrentProcessShareableContentWithCompletionHandler:^(SCShareableContent* content, NSError* contentError) {
			SCWindow* target = nil;
			for (SCWindow* candidate in content.windows) {
				if (candidate.windowID == windowID) {
					target = candidate;
				}
			}
			if (target == nil) {
				handler(NULL);
				return;
			}

			SCContentFilter* filter = [[[SCContentFilter alloc] initWithDesktopIndependentWindow:target] autorelease];
			SCStreamConfiguration* config = [[[SCStreamConfiguration alloc] init] autorelease];
			config.width = frame.width * backingScale;
			config.height = frame.height * backingScale;
			config.showsCursor = NO;
			config.ignoreShadowsSingleWindow = YES;
			config.includeChildWindows = NO;

			[SCScreenshotManager captureImageWithFilter:filter configuration:config completionHandler:^(CGImageRef image, NSError* error) {
				CGImageRef cropped = image == NULL ? NULL : CGImageCreateWithImageInRect(image,
					CGRectMake(rect.origin.x * backingScale, rect.origin.y * backingScale,
						rect.size.width * backingScale, rect.size.height * backingScale));
				if (cropped == NULL) {
					handler(NULL);
					return;
				}

				CGColorSpaceRef colorSpace = CGColorSpaceCreateWithName(kCGColorSpaceSRGB);
				CGContextRef context = CGBitmapContextCreate(NULL, width, height, 8, 0, colorSpace,
					(CGBitmapInfo)kCGImageAlphaPremultipliedLast);
				CGImageRef scaled = NULL;
				if (context != NULL) {
					CGContextSetInterpolationQuality(context, kCGInterpolationHigh);
					CGContextDrawImage(context, CGRectMake(0, 0, width, height), cropped);
					scaled = CGBitmapContextCreateImage(context);
				}
				handler(scaled);

				CGImageRelease(scaled);
				CGContextRelease(context);
				CGColorSpaceRelease(colorSpace);
				CGImageRelease(cropped);
			}];
		}];
		return;
	}

	handler(NULL);
}

static void mcpTakeScreenshot(void* nsWindow, unsigned int id, double scale, double maxSize,
		double maxPixels, double x, double y, double width, double height) {
	dispatch_async(dispatch_get_main_queue(), ^{
		NSWindow<WailsWebviewWindow>* window = (NSWindow<WailsWebviewWindow>*)nsWindow;
		WKWebView* webView = window.webView;
		if (webView == nil) {
			mcpScreenshotDone(id, NULL, 0, false, "window has no web view");
			return;
		}

		CGRect rect = webView.bounds;
		if (width > 0 && height > 0) {
			CGFloat zoom = 1;
			if (@available(macOS 11.0, *)) {
				zoom = webView.pageZoom;
			}
			rect = CGRectIntersection(CGRectMake(x * zoom, y * zoom, width * zoom, height * zoom), webView.bounds);
			if (CGRectIsEmpty(rect)) {
				mcpScreenshotDone(id, NULL, 0, false, "the element lies outside the web view");
				return;
			}
		}

		CGFloat outputScale = MIN(scale > 0 ? scale : window.backingScaleFactor,
			MIN(maxSize / MAX(rect.size.width, rect.size.height), sqrt(maxPixels / (rect.size.width * rect.size.height))));

		WKSnapshotConfiguration* config = [[[WKSnapshotConfiguration alloc] init] autorelease];
		config.rect = rect;
		config.snapshotWidth = @(rect.size.width * outputScale / window.backingScaleFactor);

		[webView takeSnapshotWithConfiguration:config completionHandler:^(NSImage* image, NSError* error) {
			if (image == nil) {
				mcpScreenshotDone(id, NULL, 0, false, (char*)[[error localizedDescription] UTF8String]);
				return;
			}

			CGImageRef snapshot = [image CGImageForProposedRect:NULL context:nil hints:nil];
			CGRect inWindow = [webView convertRect:rect toView:nil];
			CGRect fromTopLeft = CGRectMake(inWindow.origin.x, window.frame.size.height - CGRectGetMaxY(inWindow),
				inWindow.size.width, inWindow.size.height);

			CGImageRetain(snapshot);
			mcpCaptureComposited(window, fromTopLeft, CGImageGetWidth(snapshot), CGImageGetHeight(snapshot), ^(CGImageRef composited) {
				mcpSendScreenshot(id, composited != NULL ? composited : snapshot, composited != NULL);
				CGImageRelease(snapshot);
			});
		}];
	});
}
*/
import "C"

import (
	"errors"
	"fmt"
	"sync"
	"time"
	"unsafe"
)

type mcpScreenshotResult struct {
	png        []byte
	composited bool
	err        error
}

var (
	mcpScreenshotMu      sync.Mutex
	mcpScreenshotNextID  uint
	mcpScreenshotPending = map[uint]chan mcpScreenshotResult{}
)

func mcpCaptureWindow(window Window, clip mcpRect, scale float64, maxSize, maxPixels int, timeout time.Duration) ([]byte, bool, error) {
	native := window.NativeWindow()
	if native == nil {
		return nil, false, errors.New("window has no native handle")
	}

	done := make(chan mcpScreenshotResult, 1)
	mcpScreenshotMu.Lock()
	mcpScreenshotNextID++
	id := mcpScreenshotNextID
	mcpScreenshotPending[id] = done
	mcpScreenshotMu.Unlock()

	defer func() {
		mcpScreenshotMu.Lock()
		delete(mcpScreenshotPending, id)
		mcpScreenshotMu.Unlock()
	}()

	C.mcpTakeScreenshot(native, C.uint(id), C.double(scale), C.double(maxSize), C.double(maxPixels),
		C.double(clip.X), C.double(clip.Y), C.double(clip.Width), C.double(clip.Height))

	select {
	case result := <-done:
		return result.png, result.composited, result.err
	case <-time.After(timeout):
		return nil, false, fmt.Errorf("timed out after %s waiting for the web view snapshot", timeout)
	}
}

//export mcpScreenshotDone
func mcpScreenshotDone(id C.uint, data unsafe.Pointer, length C.int, composited C.bool, errorMessage *C.char) {
	result := mcpScreenshotResult{png: C.GoBytes(data, length), composited: bool(composited)}
	if errorMessage != nil {
		result.err = errors.New(C.GoString(errorMessage))
	} else if length == 0 {
		result.err = errors.New("the web view returned an empty snapshot")
	}

	mcpScreenshotMu.Lock()
	done := mcpScreenshotPending[uint(id)]
	mcpScreenshotMu.Unlock()

	if done != nil {
		done <- result
	}
}
