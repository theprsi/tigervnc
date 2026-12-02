package main

import (
	"bytes"
	"compress/flate"
	"crypto/sha256"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const defaultChunk = 8 << 20

var bufPool = sync.Pool{New: func() any { b := make([]byte, defaultChunk); return &b }}

// compressChunk returns flate(data) when that saves at least 10%. A 64 KiB
// probe decides first, so incompressible data (archives, media, most
// binaries) costs almost nothing.
func compressChunk(data []byte) ([]byte, bool) {
	if len(data) < 4096 {
		return data, false
	}
	probe := data
	if len(probe) > 64<<10 {
		probe = probe[:64<<10]
	}
	var pb bytes.Buffer
	w, _ := flate.NewWriter(&pb, flate.BestSpeed)
	w.Write(probe)
	w.Close()
	if pb.Len() > len(probe)*9/10 {
		return data, false
	}
	if len(probe) == len(data) {
		return pb.Bytes(), true
	}
	var out bytes.Buffer
	out.Grow(len(data) / 2)
	w, _ = flate.NewWriter(&out, flate.BestSpeed)
	w.Write(data)
	w.Close()
	if out.Len() > len(data)*9/10 {
		return data, false
	}
	return out.Bytes(), true
}

func decompressChunk(data []byte, max int64) ([]byte, error) {
	r := flate.NewReader(bytes.NewReader(data))
	defer r.Close()
	out, err := io.ReadAll(io.LimitReader(r, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(out)) > max {
		return nil, errors.New("chunk inflates past its length")
	}
	return out, nil
}

// fileHashes returns per-chunk SHA-256 digests and the file digest, which is
// SHA-256 over the concatenated chunk digests (so one read pass yields both,
// and a mismatch can be narrowed to the chunks that differ).
func fileHashes(path string, chunk int64) (chunks []byte, whole []byte, err error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	bp := bufPool.Get().(*[]byte)
	defer bufPool.Put(bp)
	buf := (*bp)[:chunk]
	for {
		n, err := io.ReadFull(f, buf)
		if n > 0 {
			h := sha256.Sum256(buf[:n])
			chunks = append(chunks, h[:]...)
		}
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			break
		}
		if err != nil {
			return nil, nil, err
		}
	}
	w := sha256.Sum256(chunks)
	return chunks, w[:], nil
}

// manifest walks the given top-level paths and lists every file and
// directory with a path relative to the parent of its top-level item.
func manifest(paths []string) ([]FileEnt, error) {
	var out []FileEnt
	seen := map[string]bool{}
	for _, top := range paths {
		top = filepath.Clean(top)
		base := filepath.Base(top)
		if seen[base] { // two items with the same name: keep the first
			continue
		}
		seen[base] = true
		parent := filepath.Dir(top)
		err := filepath.WalkDir(top, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil // unreadable entries are skipped, not fatal
			}
			if d.Type()&fs.ModeSymlink != 0 {
				return nil
			}
			fi, err := d.Info()
			if err != nil {
				return nil
			}
			rel, _ := filepath.Rel(parent, p)
			e := FileEnt{Rel: filepath.ToSlash(rel), Abs: p, Dir: d.IsDir(), Mtime: fi.ModTime().UnixNano()}
			if !d.IsDir() {
				if !fi.Mode().IsRegular() {
					return nil
				}
				e.Size = fi.Size()
			}
			out = append(out, e)
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	if len(out) == 0 {
		return nil, errors.New("nothing to transfer")
	}
	return out, nil
}

// safeRel checks a relative path from the other side before it is joined to
// a local directory.
func safeRel(rel string) (string, error) {
	p := filepath.FromSlash(rel)
	if rel == "" || !filepath.IsLocal(p) || strings.ContainsAny(rel, "\x00:") {
		return "", errors.New("unsafe path " + rel)
	}
	return p, nil
}

func safeName(s string) bool {
	if s == "" || len(s) > 100 || s[0] == '.' {
		return false
	}
	for _, c := range s {
		if !(c == ' ' || c == '-' || c == '_' || c == '.' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z') {
			return false
		}
	}
	return true
}

func transfersDir() string {
	if d := os.Getenv("VNCXFER_DEST"); d != "" {
		return d
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "Downloads", "TigerVNC Transfers")
}

func jobName() string { return time.Now().Format("2006-01-02 15.04.05") }

// uniqueDir returns dir, or dir (2), dir (3)... whichever does not exist.
func uniqueDir(dir string) string {
	p := dir
	for i := 2; ; i++ {
		if _, err := os.Lstat(p); os.IsNotExist(err) {
			return p
		}
		p = dir + " (" + strconv.Itoa(i) + ")"
	}
}
