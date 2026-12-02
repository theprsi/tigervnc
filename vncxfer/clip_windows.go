package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"image"
	"image/color"
	"image/png"
	"runtime"
	"syscall"
	"time"
	"unicode/utf16"
	"unsafe"
)

var (
	user32   = syscall.NewLazyDLL("user32.dll")
	kernel32 = syscall.NewLazyDLL("kernel32.dll")
	shell32  = syscall.NewLazyDLL("shell32.dll")

	pOpenClipboard              = user32.NewProc("OpenClipboard")
	pCloseClipboard             = user32.NewProc("CloseClipboard")
	pEmptyClipboard             = user32.NewProc("EmptyClipboard")
	pGetClipboardData           = user32.NewProc("GetClipboardData")
	pSetClipboardData           = user32.NewProc("SetClipboardData")
	pIsClipboardFormatAvailable = user32.NewProc("IsClipboardFormatAvailable")
	pGetClipboardSequenceNumber = user32.NewProc("GetClipboardSequenceNumber")
	pRegisterClipboardFormatW   = user32.NewProc("RegisterClipboardFormatW")
	pGlobalAlloc                = kernel32.NewProc("GlobalAlloc")
	pGlobalFree                 = kernel32.NewProc("GlobalFree")
	pGlobalLock                 = kernel32.NewProc("GlobalLock")
	pGlobalUnlock               = kernel32.NewProc("GlobalUnlock")
	pGlobalSize                 = kernel32.NewProc("GlobalSize")
	pProcessIdToSessionId       = kernel32.NewProc("ProcessIdToSessionId")
	pDragQueryFileW             = shell32.NewProc("DragQueryFileW")
)

const (
	cfUnicodeText = 13
	cfHDrop       = 15
	cfDIB         = 8
	cfDIBV5       = 17
	gmemMoveable  = 2
)

func regFormat(name string) uintptr {
	p, _ := syscall.UTF16PtrFromString(name)
	r, _, _ := pRegisterClipboardFormatW.Call(uintptr(unsafe.Pointer(p)))
	return r
}

var (
	cfPNG        = regFormat("PNG")
	cfDropEffect = regFormat("Preferred DropEffect")
)

func clipSeq() int64 {
	r, _, _ := pGetClipboardSequenceNumber.Call()
	return int64(r)
}

// openClip opens the clipboard on a locked OS thread; another program may
// hold it briefly, so retry for up to a second.
func openClip() (func(), error) {
	runtime.LockOSThread()
	for i := 0; i < 50; i++ {
		if r, _, _ := pOpenClipboard.Call(0); r != 0 {
			return func() { pCloseClipboard.Call(); runtime.UnlockOSThread() }, nil
		}
		time.Sleep(20 * time.Millisecond)
	}
	runtime.UnlockOSThread()
	return nil, errors.New("clipboard is busy")
}

func avail(f uintptr) bool {
	r, _, _ := pIsClipboardFormatAvailable.Call(f)
	return r != 0
}

func globalBytes(h uintptr) []byte {
	p, _, _ := pGlobalLock.Call(h)
	if p == 0 {
		return nil
	}
	defer pGlobalUnlock.Call(h)
	n, _, _ := pGlobalSize.Call(h)
	return append([]byte(nil), unsafe.Slice((*byte)(unsafe.Pointer(p)), n)...)
}

func clipRead() (string, []string, []byte, error) {
	done, err := openClip()
	if err != nil {
		return "", nil, nil, err
	}
	defer done()
	if avail(cfHDrop) {
		h, _, _ := pGetClipboardData.Call(cfHDrop)
		if h == 0 {
			return "", nil, nil, errors.New("could not read the file list")
		}
		n, _, _ := pDragQueryFileW.Call(h, 0xFFFFFFFF, 0, 0)
		var files []string
		for i := uintptr(0); i < n; i++ {
			l, _, _ := pDragQueryFileW.Call(h, i, 0, 0)
			buf := make([]uint16, l+1)
			pDragQueryFileW.Call(h, i, uintptr(unsafe.Pointer(&buf[0])), l+1)
			files = append(files, syscall.UTF16ToString(buf))
		}
		return "files", files, nil, nil
	}
	if cfPNG != 0 && avail(cfPNG) {
		if h, _, _ := pGetClipboardData.Call(cfPNG); h != 0 {
			if b := globalBytes(h); len(b) > 0 {
				return "image", nil, b, nil
			}
		}
	}
	for _, f := range []uintptr{cfDIBV5, cfDIB} {
		if avail(f) {
			if h, _, _ := pGetClipboardData.Call(f); h != 0 {
				if b, err := dibToPNG(globalBytes(h)); err == nil {
					return "image", nil, b, nil
				}
			}
		}
	}
	if avail(cfUnicodeText) {
		return "text", nil, nil, nil
	}
	return "", nil, nil, nil
}

// dibToPNG converts an uncompressed 24/32-bit CF_DIB(V5) to PNG.
func dibToPNG(b []byte) ([]byte, error) {
	if len(b) < 40 {
		return nil, errors.New("short DIB")
	}
	hs := int(binary.LittleEndian.Uint32(b[0:]))
	w := int(int32(binary.LittleEndian.Uint32(b[4:])))
	h := int(int32(binary.LittleEndian.Uint32(b[8:])))
	bpp := int(binary.LittleEndian.Uint16(b[14:]))
	comp := binary.LittleEndian.Uint32(b[16:])
	if (bpp != 24 && bpp != 32) || (comp != 0 && comp != 3) || w <= 0 || h == 0 || w > 1<<15 {
		return nil, errors.New("unsupported DIB")
	}
	off := hs
	if comp == 3 && hs == 40 {
		off += 12
	}
	topDown := h < 0
	if topDown {
		h = -h
	}
	stride := (w*bpp + 31) / 32 * 4
	if h > 1<<15 || len(b) < off+stride*h {
		return nil, errors.New("short DIB")
	}
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	anyAlpha := false
	for y := 0; y < h; y++ {
		row := b[off+y*stride:]
		dy := h - 1 - y
		if topDown {
			dy = y
		}
		for x := 0; x < w; x++ {
			px := row[x*bpp/8:]
			a := uint8(255)
			if bpp == 32 {
				a = px[3]
				if a != 0 {
					anyAlpha = true
				}
			}
			img.SetNRGBA(x, dy, color.NRGBA{px[2], px[1], px[0], a})
		}
	}
	if bpp == 32 && !anyAlpha { // alpha channel unused: opaque
		for i := 3; i < len(img.Pix); i += 4 {
			img.Pix[i] = 255
		}
	}
	var out bytes.Buffer
	if err := png.Encode(&out, img); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func setGlobal(format uintptr, data []byte) error {
	h, _, _ := pGlobalAlloc.Call(gmemMoveable, uintptr(len(data)))
	if h == 0 {
		return errors.New("GlobalAlloc failed")
	}
	p, _, _ := pGlobalLock.Call(h)
	copy(unsafe.Slice((*byte)(unsafe.Pointer(p)), len(data)), data)
	pGlobalUnlock.Call(h)
	if r, _, _ := pSetClipboardData.Call(format, h); r == 0 {
		pGlobalFree.Call(h)
		return errors.New("SetClipboardData failed")
	}
	return nil
}

func clipWriteFiles(paths []string) error {
	var u []uint16
	for _, p := range paths {
		u = append(u, utf16.Encode([]rune(p))...)
		u = append(u, 0)
	}
	u = append(u, 0)
	buf := make([]byte, 20, 20+2*len(u))
	binary.LittleEndian.PutUint32(buf[0:], 20) // DROPFILES.pFiles
	binary.LittleEndian.PutUint32(buf[16:], 1) // fWide
	for _, c := range u {
		buf = binary.LittleEndian.AppendUint16(buf, c)
	}
	done, err := openClip()
	if err != nil {
		return err
	}
	defer done()
	pEmptyClipboard.Call()
	if err := setGlobal(cfHDrop, buf); err != nil {
		return err
	}
	setGlobal(cfDropEffect, []byte{1, 0, 0, 0}) // DROPEFFECT_COPY
	return nil
}

func clipWriteImage(pngData []byte) error {
	img, err := png.Decode(bytes.NewReader(pngData))
	if err != nil {
		return err
	}
	r := img.Bounds()
	w, h := r.Dx(), r.Dy()
	dib := make([]byte, 40, 40+w*h*4)
	binary.LittleEndian.PutUint32(dib[0:], 40)
	binary.LittleEndian.PutUint32(dib[4:], uint32(w))
	binary.LittleEndian.PutUint32(dib[8:], uint32(h)) // bottom-up
	binary.LittleEndian.PutUint16(dib[12:], 1)
	binary.LittleEndian.PutUint16(dib[14:], 32)
	binary.LittleEndian.PutUint32(dib[20:], uint32(w*h*4))
	for y := h - 1; y >= 0; y-- {
		for x := 0; x < w; x++ {
			c := color.NRGBAModel.Convert(img.At(r.Min.X+x, r.Min.Y+y)).(color.NRGBA)
			dib = append(dib, c.B, c.G, c.R, c.A)
		}
	}
	done, err := openClip()
	if err != nil {
		return err
	}
	defer done()
	pEmptyClipboard.Call()
	if cfPNG != 0 {
		setGlobal(cfPNG, pngData)
	}
	return setGlobal(cfDIB, dib)
}

func clipWriteText(s string) error {
	u := utf16.Encode([]rune(s + "\x00"))
	b := make([]byte, 0, 2*len(u))
	for _, c := range u {
		b = binary.LittleEndian.AppendUint16(b, c)
	}
	done, err := openClip()
	if err != nil {
		return err
	}
	defer done()
	pEmptyClipboard.Call()
	return setGlobal(cfUnicodeText, b)
}

func clipText() string {
	done, err := openClip()
	if err != nil {
		return ""
	}
	defer done()
	h, _, _ := pGetClipboardData.Call(cfUnicodeText)
	if h == 0 {
		return ""
	}
	b := globalBytes(h)
	u := make([]uint16, len(b)/2)
	for i := range u {
		u[i] = binary.LittleEndian.Uint16(b[2*i:])
	}
	return syscall.UTF16ToString(u)
}

func sessionID() uint32 {
	var id uint32
	pProcessIdToSessionId.Call(uintptr(syscall.Getpid()), uintptr(unsafe.Pointer(&id)))
	return id
}
