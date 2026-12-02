package main

// Wire protocol between the viewer-side agent and the remote helper.
//
// Every connection is TLS 1.3 to the helper. The helper's certificate is
// self-signed and pinned by its SHA-256 fingerprint, which travels in the
// pairing token together with a 32-byte pre-shared key. After the
// handshake the client proves it holds the key with an HMAC over a TLS
// exporter value (channel binding), so a captured proof is useless on any
// other connection. Unauthenticated clients get only "hello".
//
// Framing: 4-byte big-endian header length, JSON header, then Msg.N raw
// body bytes.

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	protoVersion = 1
	defaultPort  = 5960
	tokenPrefix  = "vncxfer1:"
	maxHeader    = 16 << 20
)

// version is set with -ldflags "-X main.version=..."
var version = "dev"

type FileEnt struct {
	Rel   string `json:"rel"`
	Abs   string `json:"abs,omitempty"`
	Size  int64  `json:"size"`
	Mtime int64  `json:"mtime,omitempty"`
	Dir   bool   `json:"dir,omitempty"`
	Hash  []byte `json:"hash,omitempty"`
}

type Msg struct {
	Op    string    `json:"op,omitempty"`
	Err   string    `json:"err,omitempty"`
	ID    string    `json:"id,omitempty"`
	Path  string    `json:"path,omitempty"`
	Off   int64     `json:"off,omitempty"`
	Len   int64     `json:"len,omitempty"`
	Size  int64     `json:"size,omitempty"`
	Mtime int64     `json:"mtime,omitempty"`
	Hash  []byte    `json:"hash,omitempty"`
	Z     bool      `json:"z,omitempty"` // body is flate-compressed
	N     int64     `json:"n,omitempty"` // body length on the wire
	Proto int       `json:"proto,omitempty"`
	Ver   string    `json:"ver,omitempty"`
	Kind  string    `json:"kind,omitempty"`
	Seq   int64     `json:"seq,omitempty"`
	Own   bool      `json:"own,omitempty"`
	Files []FileEnt `json:"files,omitempty"`
	Info  *Info     `json:"info,omitempty"`
	Chunk int64     `json:"chunk,omitempty"`
	Bad   []string  `json:"bad,omitempty"`
	Keys  []string  `json:"keys,omitempty"`
}

type Info struct {
	Version   string `json:"version"`
	Proto     int    `json:"proto"`
	OS        string `json:"os"`
	User      string `json:"user"`
	Host      string `json:"host"`
	Session   string `json:"session"`   // "ok" or why the clipboard is unreachable
	Autostart string `json:"autostart"` // "ok" or what is missing
	Firewall  string `json:"firewall"`  // "ok", "n/a" or what is missing
	Staging   string `json:"staging"`
	Exe       string `json:"exe"`
}

func writeMsg(w io.Writer, m *Msg, body []byte) error {
	m.N = int64(len(body))
	h, err := json.Marshal(m)
	if err != nil {
		return err
	}
	buf := make([]byte, 4, 4+len(h)+len(body))
	binary.BigEndian.PutUint32(buf, uint32(len(h)))
	buf = append(buf, h...)
	buf = append(buf, body...)
	_, err = w.Write(buf)
	return err
}

// readMsg reads a header and its body. maxBody bounds the body size.
func readMsg(r io.Reader, maxBody int64) (*Msg, []byte, error) {
	var l [4]byte
	if _, err := io.ReadFull(r, l[:]); err != nil {
		return nil, nil, err
	}
	n := binary.BigEndian.Uint32(l[:])
	if n > maxHeader {
		return nil, nil, errors.New("header too large")
	}
	h := make([]byte, n)
	if _, err := io.ReadFull(r, h); err != nil {
		return nil, nil, err
	}
	m := &Msg{}
	if err := json.Unmarshal(h, m); err != nil {
		return nil, nil, err
	}
	if m.N < 0 || m.N > maxBody {
		return nil, nil, fmt.Errorf("body too large (%d)", m.N)
	}
	body := make([]byte, m.N)
	if _, err := io.ReadFull(r, body); err != nil {
		return nil, nil, err
	}
	return m, body, nil
}

// --- pairing token ---

type Token struct {
	FP  []byte // SHA-256 of the helper certificate (DER)
	Key []byte // 32-byte pre-shared key
}

func (t Token) String() string {
	return tokenPrefix + base64.RawURLEncoding.EncodeToString(append(append([]byte{}, t.FP...), t.Key...))
}

func parseToken(s string) (Token, error) {
	s = strings.TrimSpace(s)
	if !strings.HasPrefix(s, tokenPrefix) {
		return Token{}, errors.New("not a vncxfer pairing token")
	}
	b, err := base64.RawURLEncoding.DecodeString(s[len(tokenPrefix):])
	if err != nil || len(b) != 64 {
		return Token{}, errors.New("malformed pairing token")
	}
	return Token{FP: b[:32], Key: b[32:]}, nil
}

func authMAC(key, ekm []byte) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte("vncxfer-auth-v1"))
	h.Write(ekm)
	return h.Sum(nil)
}

const ekmLabel = "EXPORTER-vncxfer-auth"

// --- helper identity (certificate + key), kept in the state dir ---

func stateDir() string {
	if d := os.Getenv("VNCXFER_STATE"); d != "" {
		return d
	}
	base, err := os.UserConfigDir()
	if err != nil {
		base = os.TempDir()
	}
	return filepath.Join(base, "vncxfer")
}

type identity struct {
	cert tls.Certificate
	tok  Token
}

func loadOrCreateIdentity() (*identity, error) {
	dir := stateDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	certPath := filepath.Join(dir, "helper-cert.pem")
	keyPath := filepath.Join(dir, "helper-key.pem")
	pskPath := filepath.Join(dir, "pairing.key")

	cert, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return nil, err
		}
		host, _ := os.Hostname()
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(time.Now().UnixNano()),
			Subject:      pkix.Name{CommonName: "vncxfer " + host},
			NotBefore:    time.Now().Add(-time.Hour),
			NotAfter:     time.Now().AddDate(30, 0, 0),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
		if err != nil {
			return nil, err
		}
		kb, _ := x509.MarshalECPrivateKey(priv)
		if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb}), 0o600); err != nil {
			return nil, err
		}
		if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
			return nil, err
		}
		if cert, err = tls.LoadX509KeyPair(certPath, keyPath); err != nil {
			return nil, err
		}
	}
	psk, err := os.ReadFile(pskPath)
	if err != nil || len(psk) != 32 {
		psk = make([]byte, 32)
		if _, err := rand.Read(psk); err != nil {
			return nil, err
		}
		if err := os.WriteFile(pskPath, psk, 0o600); err != nil {
			return nil, err
		}
	}
	fp := sha256.Sum256(cert.Certificate[0])
	return &identity{cert: cert, tok: Token{FP: fp[:], Key: psk}}, nil
}

// --- client side ---

type client struct {
	addr string
	tok  *Token // nil: unauthenticated (hello only)
}

type conn struct {
	c    *tls.Conn
	info *Info
}

func (cl *client) dial(timeout time.Duration) (*conn, error) {
	cfg := &tls.Config{
		MinVersion:         tls.VersionTLS13,
		InsecureSkipVerify: true, // replaced by the fingerprint pin below
		VerifyConnection: func(cs tls.ConnectionState) error {
			if cl.tok == nil {
				return nil
			}
			fp := sha256.Sum256(cs.PeerCertificates[0].Raw)
			if subtle.ConstantTimeCompare(fp[:], cl.tok.FP) != 1 {
				return errors.New("helper certificate does not match the pairing (re-pair)")
			}
			return nil
		},
	}
	d := &net.Dialer{Timeout: timeout, KeepAlive: 15 * time.Second}
	c, err := tls.DialWithDialer(d, "tcp", cl.addr, cfg)
	if err != nil {
		return nil, err
	}
	if tc, ok := c.NetConn().(*net.TCPConn); ok {
		tc.SetReadBuffer(4 << 20)
		tc.SetWriteBuffer(4 << 20)
	}
	cs := c.ConnectionState()
	m := &Msg{Op: "hello", Proto: protoVersion, Ver: version}
	if cl.tok != nil {
		ekm, err := cs.ExportKeyingMaterial(ekmLabel, nil, 32)
		if err != nil {
			c.Close()
			return nil, err
		}
		m.Op = "auth"
		m.Hash = authMAC(cl.tok.Key, ekm)
	}
	c.SetDeadline(time.Now().Add(timeout))
	if err := writeMsg(c, m, nil); err != nil {
		c.Close()
		return nil, err
	}
	r, _, err := readMsg(c, 0)
	if err != nil {
		c.Close()
		return nil, err
	}
	c.SetDeadline(time.Time{})
	if r.Err != "" {
		c.Close()
		return nil, &remoteErr{r.Err, r.Info}
	}
	return &conn{c: c, info: r.Info}, nil
}

type remoteErr struct {
	msg  string
	info *Info
}

func (e *remoteErr) Error() string { return e.msg }

// call sends a request and reads one reply. Bodies up to maxBody.
func (c *conn) call(m *Msg, body []byte, maxBody int64) (*Msg, []byte, error) {
	if err := writeMsg(c.c, m, body); err != nil {
		return nil, nil, err
	}
	r, b, err := readMsg(c.c, maxBody)
	if err != nil {
		return nil, nil, err
	}
	if r.Err != "" {
		return r, b, &remoteErr{r.Err, nil}
	}
	return r, b, nil
}

func (c *conn) Close() { c.c.Close() }
