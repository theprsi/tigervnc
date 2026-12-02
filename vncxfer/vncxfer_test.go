package main

import (
	"bytes"
	"crypto/rand"
	"os"
	"path/filepath"
	"testing"
)

func TestSafeRel(t *testing.T) {
	for _, bad := range []string{"", "../x", "a/../../x", "/etc/passwd", "C:\\x", "a\x00b", "c:x"} {
		if _, err := safeRel(bad); err == nil {
			t.Errorf("safeRel(%q) accepted", bad)
		}
	}
	for _, ok := range []string{"a", "a/b/c.txt", "dir with space/f"} {
		if _, err := safeRel(ok); err != nil {
			t.Errorf("safeRel(%q): %v", ok, err)
		}
	}
	if safeName("../x") || safeName(".hidden") || !safeName("2026-12-01 22.18.17") {
		t.Error("safeName")
	}
}

func TestToken(t *testing.T) {
	tok := Token{FP: bytes.Repeat([]byte{1}, 32), Key: bytes.Repeat([]byte{2}, 32)}
	got, err := parseToken(" " + tok.String() + "\n")
	if err != nil || !bytes.Equal(got.FP, tok.FP) || !bytes.Equal(got.Key, tok.Key) {
		t.Fatal("token round trip", err)
	}
	if _, err := parseToken("vncxfer1:abc"); err == nil {
		t.Error("short token accepted")
	}
}

func TestCompress(t *testing.T) {
	text := bytes.Repeat([]byte("hello world "), 100000)
	z, ok := compressChunk(text)
	if !ok || len(z) >= len(text)/2 {
		t.Fatal("text not compressed")
	}
	back, err := decompressChunk(z, int64(len(text)))
	if err != nil || !bytes.Equal(back, text) {
		t.Fatal("round trip", err)
	}
	if _, err := decompressChunk(z, 10); err == nil {
		t.Error("inflation past the declared length accepted")
	}
	rnd := make([]byte, 1<<20)
	rand.Read(rnd)
	if _, ok := compressChunk(rnd); ok {
		t.Error("random data compressed")
	}
}

func TestFileHashes(t *testing.T) {
	p := filepath.Join(t.TempDir(), "f")
	data := make([]byte, 2*defaultChunk+5)
	rand.Read(data)
	os.WriteFile(p, data, 0o644)
	chunks, whole, err := fileHashes(p, defaultChunk)
	if err != nil || len(chunks) != 3*32 || len(whole) != 32 {
		t.Fatal(len(chunks), err)
	}
	data[defaultChunk+1] ^= 1
	os.WriteFile(p, data, 0o644)
	c2, w2, _ := fileHashes(p, defaultChunk)
	if bytes.Equal(w2, whole) || !bytes.Equal(c2[:32], chunks[:32]) || bytes.Equal(c2[32:64], chunks[32:64]) {
		t.Error("a one-bit change must alter exactly chunk 1 and the file hash")
	}
}
