package main

/*
#cgo CFLAGS: -x objective-c -fobjc-arc
#cgo LDFLAGS: -framework AppKit
#import <AppKit/AppKit.h>
#include <stdlib.h>

static long clip_seq(void) { return [[NSPasteboard generalPasteboard] changeCount]; }

// Returns a malloc'd, newline-separated list of file paths, or NULL.
static char *clip_files(void) {
	@autoreleasepool {
		NSPasteboard *pb = [NSPasteboard generalPasteboard];
		NSArray *urls = [pb readObjectsForClasses:@[[NSURL class]]
		                                  options:@{NSPasteboardURLReadingFileURLsOnlyKey: @YES}];
		if ([urls count] == 0) return NULL;
		NSMutableString *s = [NSMutableString string];
		for (NSURL *u in urls) { [s appendString:[u path]]; [s appendString:@"\n"]; }
		return strdup([s UTF8String]);
	}
}

// PNG bytes of an image on the clipboard, or NULL.
static void *clip_image(long *len) {
	@autoreleasepool {
		NSPasteboard *pb = [NSPasteboard generalPasteboard];
		NSData *d = [pb dataForType:NSPasteboardTypePNG];
		if (d == nil) {
			NSData *t = [pb dataForType:NSPasteboardTypeTIFF];
			if (t == nil) return NULL;
			NSBitmapImageRep *rep = [NSBitmapImageRep imageRepWithData:t];
			d = [rep representationUsingType:NSBitmapImageFileTypePNG properties:@{}];
			if (d == nil) return NULL;
		}
		*len = [d length];
		void *p = malloc(*len);
		memcpy(p, [d bytes], *len);
		return p;
	}
}

static int clip_has_text(void) {
	return [[NSPasteboard generalPasteboard] availableTypeFromArray:@[NSPasteboardTypeString]] != nil;
}

static int clip_set_files(const char *nl) {
	@autoreleasepool {
		NSMutableArray *urls = [NSMutableArray array];
		for (NSString *p in [[NSString stringWithUTF8String:nl] componentsSeparatedByString:@"\n"])
			if ([p length]) [urls addObject:[NSURL fileURLWithPath:p]];
		NSPasteboard *pb = [NSPasteboard generalPasteboard];
		[pb clearContents];
		return [pb writeObjects:urls] ? 0 : -1;
	}
}

static int clip_set_image(const void *png, long len) {
	@autoreleasepool {
		NSData *d = [NSData dataWithBytes:png length:len];
		NSBitmapImageRep *rep = [NSBitmapImageRep imageRepWithData:d];
		if (rep == nil) return -1;
		NSPasteboard *pb = [NSPasteboard generalPasteboard];
		[pb clearContents];
		[pb setData:d forType:NSPasteboardTypePNG];
		[pb setData:[rep TIFFRepresentation] forType:NSPasteboardTypeTIFF];
		return 0;
	}
}

static int clip_set_text(const char *s) {
	@autoreleasepool {
		NSPasteboard *pb = [NSPasteboard generalPasteboard];
		[pb clearContents];
		return [pb setString:[NSString stringWithUTF8String:s] forType:NSPasteboardTypeString] ? 0 : -1;
	}
}

static char *clip_text(void) {
	@autoreleasepool {
		NSString *s = [[NSPasteboard generalPasteboard] stringForType:NSPasteboardTypeString];
		return s ? strdup([s UTF8String]) : NULL;
	}
}
*/
import "C"

import (
	"errors"
	"strings"
	"unsafe"
)

func clipSeq() int64 { return int64(C.clip_seq()) }

func clipRead() (string, []string, []byte, error) {
	if p := C.clip_files(); p != nil {
		s := C.GoString(p)
		C.free(unsafe.Pointer(p))
		return "files", strings.Split(strings.TrimSuffix(s, "\n"), "\n"), nil, nil
	}
	var n C.long
	if p := C.clip_image(&n); p != nil {
		b := C.GoBytes(p, C.int(n))
		C.free(p)
		return "image", nil, b, nil
	}
	if C.clip_has_text() != 0 {
		return "text", nil, nil, nil
	}
	return "", nil, nil, nil
}

func clipWriteFiles(paths []string) error {
	cs := C.CString(strings.Join(paths, "\n"))
	defer C.free(unsafe.Pointer(cs))
	if C.clip_set_files(cs) != 0 {
		return errors.New("pasteboard refused the files")
	}
	return nil
}

func clipWriteImage(png []byte) error {
	if len(png) == 0 {
		return errors.New("empty image")
	}
	if C.clip_set_image(unsafe.Pointer(&png[0]), C.long(len(png))) != 0 {
		return errors.New("not an image")
	}
	return nil
}

func clipWriteText(s string) error {
	cs := C.CString(s)
	defer C.free(unsafe.Pointer(cs))
	if C.clip_set_text(cs) != 0 {
		return errors.New("pasteboard refused the text")
	}
	return nil
}

func clipText() string {
	p := C.clip_text()
	if p == nil {
		return ""
	}
	defer C.free(unsafe.Pointer(p))
	return C.GoString(p)
}
