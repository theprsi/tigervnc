package main

import (
	"bufio"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

type server struct {
	id      *identity
	mu      sync.Mutex
	roots   map[string]bool // paths that appeared on this clipboard; only these may be read
	ownSeq  int64           // clipboard sequence number after our own last write
	jmu     sync.Mutex      // serialises journal appends
	stopped chan struct{}
	lns     map[string]net.Listener
}

func incomingDir() string { return filepath.Join(transfersDir(), ".incoming") }

func runServe(listen string, port int) error {
	id, err := loadOrCreateIdentity()
	if err != nil {
		return err
	}
	s := &server{id: id, roots: map[string]bool{}, stopped: make(chan struct{}), lns: map[string]net.Listener{}}
	s.loadRoots()
	if listen == "" {
		if inf, err := waitRunning(port, 0); err == nil {
			log.Printf("helper %s already running on port %d, exiting", inf.Version, port)
			return nil
		}
	}
	log.Printf("vncxfer %s helper starting (pid %d, state %s)", version, os.Getpid(), stateDir())
	cfg := &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{id.cert}}
	for {
		var addrs []string
		if listen != "" {
			addrs = []string{listen}
		} else {
			for _, ip := range listenIPs() {
				addrs = append(addrs, net.JoinHostPort(ip, strconv.Itoa(port)))
			}
		}
		s.mu.Lock()
		for _, a := range addrs {
			if s.lns[a] != nil {
				continue
			}
			ln, err := net.Listen("tcp", a)
			if err != nil {
				log.Printf("listen %s: %v", a, err)
				continue
			}
			log.Printf("listening on %s", a)
			s.lns[a] = ln
			go s.acceptLoop(ln, cfg, a)
		}
		s.mu.Unlock()
		select {
		case <-s.stopped:
			return nil
		case <-time.After(20 * time.Second): // pick up the tailnet coming up late
		}
	}
}

// listenIPs returns tailnet (100.64.0.0/10, fd7a:115c:a1e0::/48) and
// private LAN addresses. Public addresses are never bound.
func listenIPs() []string {
	var out []string
	ifs, _ := net.Interfaces()
	_, cgnat, _ := net.ParseCIDR("100.64.0.0/10")
	_, ts6, _ := net.ParseCIDR("fd7a:115c:a1e0::/48")
	for _, ifc := range ifs {
		if ifc.Flags&net.FlagUp == 0 {
			continue
		}
		as, _ := ifc.Addrs()
		for _, a := range as {
			ipn, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			ip := ipn.IP
			if cgnat.Contains(ip) || ts6.Contains(ip) || (ip.To4() != nil && ip.IsPrivate()) {
				out = append(out, ip.String())
			}
		}
	}
	return out
}

func (s *server) acceptLoop(ln net.Listener, cfg *tls.Config, a string) {
	for {
		c, err := ln.Accept()
		if err != nil {
			s.mu.Lock()
			delete(s.lns, a)
			s.mu.Unlock()
			log.Printf("accept %s: %v", a, err)
			return
		}
		go s.handle(tls.Server(c, cfg))
	}
}

func (s *server) stop() {
	s.mu.Lock()
	for _, ln := range s.lns {
		ln.Close()
	}
	s.mu.Unlock()
	close(s.stopped)
}

func (s *server) info() *Info {
	u, _ := user.Current()
	host, _ := os.Hostname()
	exe, _ := os.Executable()
	name := ""
	if u != nil {
		name = u.Username
	}
	return &Info{Version: version, Proto: protoVersion, OS: runtime.GOOS + "/" + runtime.GOARCH,
		User: name, Host: host, Session: sessionStatus(), Autostart: autostartStatus(),
		Firewall: firewallStatus(), Staging: transfersDir(), Exe: exe}
}

func (s *server) handle(c *tls.Conn) {
	defer c.Close()
	c.SetDeadline(time.Now().Add(15 * time.Second))
	if err := c.Handshake(); err != nil {
		return
	}
	m, _, err := readMsg(c, 0)
	if err != nil {
		return
	}
	switch m.Op {
	case "hello":
		writeMsg(c, &Msg{Info: &Info{Version: version, Proto: protoVersion, OS: runtime.GOOS}}, nil)
		return
	case "auth":
		cs := c.ConnectionState()
		ekm, err := cs.ExportKeyingMaterial(ekmLabel, nil, 32)
		if err != nil || subtle.ConstantTimeCompare(m.Hash, authMAC(s.id.tok.Key, ekm)) != 1 {
			log.Printf("auth failed from %s", c.RemoteAddr())
			time.Sleep(time.Second)
			writeMsg(c, &Msg{Err: "not paired: pairing key rejected", Info: &Info{Version: version, Proto: protoVersion}}, nil)
			return
		}
	default:
		return
	}
	if err := writeMsg(c, &Msg{Info: s.info()}, nil); err != nil {
		return
	}
	c.SetDeadline(time.Time{})
	br := bufio.NewReaderSize(c, 1<<20)
	bw := bufio.NewWriterSize(c, 1<<20)
	for {
		c.SetReadDeadline(time.Now().Add(10 * time.Minute))
		m, body, err := readMsg(br, 2*defaultChunk+(64<<20))
		if err != nil {
			return
		}
		r, rb := s.op(m, body)
		if r == nil {
			r = &Msg{}
		}
		if err := writeMsg(bw, r, rb); err != nil {
			return
		}
		if err := bw.Flush(); err != nil {
			return
		}
		if m.Op == "update" && r.Err == "" {
			go func() { time.Sleep(300 * time.Millisecond); s.stop(); restartSelf() }()
		}
	}
}

func fail(err error) *Msg { return &Msg{Err: err.Error()} }

func (s *server) op(m *Msg, body []byte) (*Msg, []byte) {
	switch m.Op {
	case "ping":
		return &Msg{}, nil
	case "info":
		return &Msg{Info: s.info()}, nil
	case "clip":
		return s.opClip()
	case "get":
		return s.opGet(m)
	case "put":
		return s.opPut(m, body)
	case "have":
		return s.opHave(m)
	case "hash":
		return s.opHash(m)
	case "finish":
		return s.opFinish(m)
	case "setimage":
		if err := clipWriteImage(body); err != nil {
			return fail(err), nil
		}
		s.markOwn()
		return &Msg{}, nil
	case "update":
		return s.opUpdate(m, body)
	case "repair": // autostart and firewall; a UAC prompt may appear on the remote desktop
		var errs []string
		if autostartStatus() != "ok" {
			if err := installAutostart(); err != nil {
				errs = append(errs, err.Error())
			}
		}
		if firewallStatus() != "ok" {
			if err := fixFirewall(); err != nil {
				errs = append(errs, err.Error())
			}
		}
		return &Msg{Info: s.info(), Err: strings.Join(errs, "; ")}, nil
	}
	return fail(fmt.Errorf("unknown op %q", m.Op)), nil
}

func (s *server) markOwn() {
	s.mu.Lock()
	s.ownSeq = clipSeq()
	s.mu.Unlock()
}

func (s *server) opClip() (*Msg, []byte) {
	seq := clipSeq()
	s.mu.Lock()
	own := seq == s.ownSeq
	s.mu.Unlock()
	kind, files, img, err := clipRead()
	if err != nil {
		return fail(err), nil
	}
	r := &Msg{Kind: kind, Seq: seq, Own: own}
	switch kind {
	case "files":
		ents, err := manifest(files)
		if err != nil {
			return fail(err), nil
		}
		s.mu.Lock()
		for _, f := range files {
			s.roots[filepath.Clean(f)] = true
		}
		s.mu.Unlock()
		s.saveRoots()
		r.Files = ents
	case "image":
		return r, img
	}
	return r, nil
}

func (s *server) allowed(p string) bool {
	p = filepath.Clean(p)
	if !filepath.IsAbs(p) {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for root := range s.roots {
		if p == root || strings.HasPrefix(p, root+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

func (s *server) rootsFile() string { return filepath.Join(stateDir(), "exported.json") }

func (s *server) loadRoots() {
	b, err := os.ReadFile(s.rootsFile())
	if err != nil {
		return
	}
	var l []string
	if json.Unmarshal(b, &l) == nil {
		for _, r := range l {
			s.roots[r] = true
		}
	}
}

func (s *server) saveRoots() {
	s.mu.Lock()
	var l []string
	for r := range s.roots {
		l = append(l, r)
	}
	s.mu.Unlock()
	if len(l) > 200 { // shortcut: unordered trim; fine since resume of very old jobs is rare
		l = l[len(l)-200:]
	}
	b, _ := json.Marshal(l)
	os.WriteFile(s.rootsFile(), b, 0o600)
}

func (s *server) opGet(m *Msg) (*Msg, []byte) {
	if !s.allowed(m.Path) {
		return fail(errors.New("path not shared")), nil
	}
	f, err := os.Open(m.Path)
	if err != nil {
		return fail(err), nil
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return fail(err), nil
	}
	if fi.Size() != m.Size || fi.ModTime().UnixNano() != m.Mtime {
		return fail(errors.New("changed: source file was modified")), nil
	}
	if m.Len < 0 || m.Len > 2*defaultChunk || m.Off < 0 || m.Off+m.Len > fi.Size() {
		return fail(errors.New("bad range")), nil
	}
	bp := bufPool.Get().(*[]byte)
	defer bufPool.Put(bp)
	buf := (*bp)[:m.Len]
	if _, err := f.ReadAt(buf, m.Off); err != nil && err != io.EOF {
		return fail(err), nil
	}
	h := sha256.Sum256(buf)
	out, z := compressChunk(buf)
	// out may alias the pooled buffer; writeMsg copies before we return it
	return &Msg{Hash: h[:], Z: z}, append([]byte(nil), out...)
}

func (s *server) jobDir(id string) (string, error) {
	if !safeName(id) {
		return "", errors.New("bad job id")
	}
	return filepath.Join(incomingDir(), id), nil
}

func (s *server) opPut(m *Msg, body []byte) (*Msg, []byte) {
	dir, err := s.jobDir(m.ID)
	if err != nil {
		return fail(err), nil
	}
	rel, err := safeRel(m.Path)
	if err != nil {
		return fail(err), nil
	}
	data := body
	if m.Z {
		if data, err = decompressChunk(body, m.Len); err != nil {
			return fail(err), nil
		}
	}
	if int64(len(data)) != m.Len {
		return fail(errors.New("short chunk")), nil
	}
	if h := sha256.Sum256(data); subtle.ConstantTimeCompare(h[:], m.Hash) != 1 {
		return fail(errors.New("chunk hash mismatch")), nil
	}
	p := filepath.Join(dir, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return fail(err), nil
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return fail(err), nil
	}
	_, err = f.WriteAt(data, m.Off)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fail(err), nil
	}
	s.jmu.Lock()
	defer s.jmu.Unlock()
	j, err := os.OpenFile(dir+".journal", os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return fail(err), nil
	}
	fmt.Fprintf(j, "%s\t%d\n", m.Path, m.Off)
	j.Close()
	return &Msg{}, nil
}

func (s *server) opHave(m *Msg) (*Msg, []byte) {
	dir, err := s.jobDir(m.ID)
	if err != nil {
		return fail(err), nil
	}
	b, _ := os.ReadFile(dir + ".journal")
	var keys []string
	for _, l := range strings.Split(string(b), "\n") {
		if l != "" {
			keys = append(keys, l)
		}
	}
	return &Msg{Keys: keys}, nil
}

func (s *server) opHash(m *Msg) (*Msg, []byte) {
	p := m.Path
	if m.ID != "" { // a staged upload
		dir, err := s.jobDir(m.ID)
		if err != nil {
			return fail(err), nil
		}
		rel, err := safeRel(m.Path)
		if err != nil {
			return fail(err), nil
		}
		p = filepath.Join(dir, rel)
	} else if !s.allowed(p) {
		return fail(errors.New("path not shared")), nil
	}
	if m.Chunk <= 0 || m.Chunk > 2*defaultChunk {
		return fail(errors.New("bad chunk size")), nil
	}
	chunks, whole, err := fileHashes(p, m.Chunk)
	if err != nil {
		return fail(err), nil
	}
	return &Msg{Hash: whole}, chunks
}

// opFinish verifies a staged upload, moves it into the transfers folder and
// puts the top-level items on the clipboard as files.
func (s *server) opFinish(m *Msg) (*Msg, []byte) {
	dir, err := s.jobDir(m.ID)
	if err != nil {
		return fail(err), nil
	}
	var bad []string
	var tops []string
	seen := map[string]bool{}
	for _, f := range m.Files {
		rel, err := safeRel(f.Rel)
		if err != nil {
			return fail(err), nil
		}
		p := filepath.Join(dir, rel)
		top := strings.SplitN(filepath.ToSlash(rel), "/", 2)[0]
		if !seen[top] {
			seen[top] = true
			tops = append(tops, top)
		}
		if f.Dir {
			if err := os.MkdirAll(p, 0o755); err != nil {
				return fail(err), nil
			}
			continue
		}
		if f.Size == 0 {
			os.MkdirAll(filepath.Dir(p), 0o755)
			if err := os.WriteFile(p, nil, 0o644); err != nil {
				return fail(err), nil
			}
			continue
		}
		fi, err := os.Stat(p)
		if err != nil || fi.Size() != f.Size {
			bad = append(bad, f.Rel)
			continue
		}
		_, whole, err := fileHashes(p, m.Chunk)
		if err != nil || subtle.ConstantTimeCompare(whole, f.Hash) != 1 {
			bad = append(bad, f.Rel)
		}
	}
	if len(bad) > 0 {
		return &Msg{Err: "verify failed", Bad: bad}, nil
	}
	for _, f := range m.Files { // keep the sender's modification times
		if f.Mtime != 0 && !f.Dir {
			t := time.Unix(0, f.Mtime)
			if rel, err := safeRel(f.Rel); err == nil {
				os.Chtimes(filepath.Join(dir, rel), t, t)
			}
		}
	}
	name := m.Path
	if !safeName(name) {
		name = m.ID
	}
	final := uniqueDir(filepath.Join(transfersDir(), name))
	if err := os.Rename(dir, final); err != nil {
		return fail(err), nil
	}
	os.Remove(dir + ".journal")
	var paths []string
	for _, t := range tops {
		paths = append(paths, filepath.Join(final, t))
	}
	if err := clipWriteFiles(paths); err != nil {
		return &Msg{Err: "saved to " + final + " but the clipboard could not be set: " + err.Error()}, nil
	}
	s.markOwn()
	return &Msg{Path: final}, nil
}

func (s *server) opUpdate(m *Msg, body []byte) (*Msg, []byte) {
	h := sha256.Sum256(body)
	if subtle.ConstantTimeCompare(h[:], m.Hash) != 1 || len(body) < 1<<20 {
		return fail(errors.New("update image corrupt")), nil
	}
	if err := replaceSelf(body); err != nil {
		return fail(err), nil
	}
	log.Printf("updated from %s, restarting", version)
	return &Msg{}, nil
}

func replaceSelf(img []byte) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if exe, err = filepath.EvalSymlinks(exe); err != nil {
		return err
	}
	tmp := exe + ".new"
	if err := os.WriteFile(tmp, img, 0o755); err != nil {
		return err
	}
	os.Remove(exe + ".old")
	if err := os.Rename(exe, exe+".old"); err != nil { // allowed for a running exe, also on Windows
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, exe); err != nil {
		os.Rename(exe+".old", exe)
		return err
	}
	return nil
}
