package main

// The agent is the viewer's sidecar. The viewer starts it per connection
// and talks to it over a localhost socket with one-line, tab-separated
// messages, so the FLTK code never touches TLS, threads or file I/O.
//
// viewer -> agent: key <token|->, focus in|out, pairtoken <text>,
//   manager on|off, select <id>, pause|resume|cancel|retry|remove|open <id>,
//   clear, diag, fix <check>, quit
// agent -> viewer: title <text>, progress <0-100|-1>, status <text>,
//   savekey <token>, jobs/job/end, files/file/end, diag/check/end,
//   bootstrap <os> <command>, notify <text>

import (
	"bufio"
	"crypto/sha256"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

const releaseBase = "https://github.com/theprsi/tigervnc/releases/download/vncxfer-v1/"

type agent struct {
	host    string
	addr    string
	out     net.Conn
	wmu     sync.Mutex
	mu      sync.Mutex
	tok     *Token
	eng     *engine
	status  string // ready, unreachable, not paired, version mismatch, ...
	info    *Info  // last info from the helper (authenticated)
	hello   *Info  // last unauthenticated hello
	lastErr string

	lastLocalSeq, ownLocalSeq int64
	lastRemoteSeq             int64
	manager                   bool
	selected                  string
	lastTitle, lastRows       string
	flash                     string
	flashUntil                time.Time
	checking                  bool
}

func runAgent(viewerAddr, host string, port int) error {
	c, err := net.Dial("tcp", viewerAddr)
	if err != nil {
		return err
	}
	fmt.Fprintf(c, "auth\t%s\n", os.Getenv("VNCXFER_TOKEN"))
	a := &agent{host: host, addr: net.JoinHostPort(host, strconv.Itoa(port)), out: c, status: "checking"}
	a.eng = newEngine(&client{addr: a.addr}, a.addr)
	a.eng.onEvent = func(j *Job) { a.jobEvent(j) }
	go a.ticker()
	sc := bufio.NewScanner(c)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		a.command(sc.Text())
	}
	// viewer went away; transfers in flight resume next time
	return nil
}

func clean(s string) string { return strings.NewReplacer("\t", " ", "\n", " ", "\r", "").Replace(s) }

func (a *agent) send(fields ...string) {
	for i := range fields {
		fields[i] = clean(fields[i])
	}
	a.wmu.Lock()
	a.out.Write([]byte(strings.Join(fields, "\t") + "\n"))
	a.wmu.Unlock()
}

func (a *agent) command(line string) {
	f := strings.SplitN(line, "\t", 2)
	cmd, arg := f[0], ""
	if len(f) > 1 {
		arg = f[1]
	}
	switch cmd {
	case "key":
		if t, err := parseToken(arg); err == nil {
			a.mu.Lock()
			a.tok = &t
			a.eng.cl.tok = &t
			a.mu.Unlock()
		}
		go func() {
			a.check()
			a.resumeInterrupted()
		}()
	case "focus":
		if arg == "in" {
			go a.focusIn()
		} else {
			go a.focusOut()
		}
	case "pairtoken":
		go a.pair(arg)
	case "manager":
		a.mu.Lock()
		a.manager = arg == "on"
		a.lastRows = ""
		a.mu.Unlock()
	case "select":
		a.mu.Lock()
		a.selected = arg
		a.lastRows = ""
		a.mu.Unlock()
	case "pause", "resume", "cancel", "retry", "remove", "open":
		a.jobCommand(cmd, arg)
	case "clear":
		for _, j := range a.eng.list() {
			if j.State == "done" || j.State == "cancelled" || j.State == "failed" {
				a.eng.remove(j)
			}
		}
		a.mu.Lock()
		a.lastRows = ""
		a.mu.Unlock()
	case "diag":
		go a.diagnose()
	case "fix":
		go a.fix(arg)
	case "quit":
		os.Exit(0)
	}
}

func (a *agent) setStatus(s string) {
	a.mu.Lock()
	changed := a.status != s
	a.status = s
	a.mu.Unlock()
	if changed {
		a.send("status", s)
	}
}

func (a *agent) ready() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.status == "ready"
}

// check finds out whether the helper is usable and sets the status line.
func (a *agent) check() {
	a.mu.Lock()
	if a.checking {
		a.mu.Unlock()
		return
	}
	a.checking = true
	tok := a.tok
	a.mu.Unlock()
	defer func() { a.mu.Lock(); a.checking = false; a.mu.Unlock() }()

	hc, err := (&client{addr: a.addr}).dial(5 * time.Second)
	if err != nil {
		a.mu.Lock()
		a.hello, a.info, a.lastErr = nil, nil, err.Error()
		a.mu.Unlock()
		a.setStatus("helper not running")
		return
	}
	hc.Close()
	a.mu.Lock()
	a.hello = hc.info
	a.mu.Unlock()
	if hc.info == nil || hc.info.Proto != protoVersion {
		a.setStatus("version mismatch")
		return
	}
	if tok == nil {
		a.setStatus("not paired")
		return
	}
	c, err := (&client{addr: a.addr, tok: tok}).dial(5 * time.Second)
	if err != nil {
		a.mu.Lock()
		a.lastErr = err.Error()
		a.mu.Unlock()
		a.setStatus("not paired")
		return
	}
	c.Close()
	a.mu.Lock()
	a.info = c.info
	a.mu.Unlock()
	switch {
	case c.info.Session != "ok":
		a.setStatus("no clipboard access")
	default:
		a.setStatus("ready")
	}
}

func (a *agent) resumeInterrupted() {
	if !a.ready() {
		return
	}
	for _, j := range a.eng.list() {
		if j.State == "interrupted" {
			a.eng.start(j)
		}
	}
}

func (a *agent) authedConn() (*conn, error) {
	a.mu.Lock()
	tok := a.tok
	a.mu.Unlock()
	return (&client{addr: a.addr, tok: tok}).dial(10 * time.Second)
}

// focusIn: the user moved into the remote session. Send local files or an
// image that were copied since we last looked.
func (a *agent) focusIn() {
	if !a.ready() {
		return
	}
	seq := clipSeq()
	a.mu.Lock()
	if seq == a.lastLocalSeq || seq == a.ownLocalSeq {
		a.mu.Unlock()
		return
	}
	a.lastLocalSeq = seq
	a.mu.Unlock()
	kind, files, img, err := clipRead()
	if err != nil {
		return
	}
	switch kind {
	case "files":
		ents, err := manifest(files)
		if err != nil {
			a.notify("Nothing to send: " + err.Error())
			return
		}
		j := newJob(dirUp, a.addr, ents)
		a.eng.start(j)
	case "image":
		c, err := a.authedConn()
		if err != nil {
			return
		}
		defer c.Close()
		if _, _, err := c.call(&Msg{Op: "setimage"}, img, 0); err != nil {
			a.notify("Sending the image failed: " + err.Error())
			return
		}
		a.flashTitle(fmt.Sprintf("↑ image copied (%s)", human(int64(len(img)))))
	}
}

// focusOut: the user left the remote session. Fetch files or an image that
// were copied there.
func (a *agent) focusOut() {
	if !a.ready() {
		return
	}
	c, err := a.authedConn()
	if err != nil {
		return
	}
	defer c.Close()
	r, img, err := c.call(&Msg{Op: "clip"}, nil, 128<<20)
	if err != nil || r.Own {
		return
	}
	a.mu.Lock()
	if r.Seq == a.lastRemoteSeq {
		a.mu.Unlock()
		return
	}
	a.lastRemoteSeq = r.Seq
	a.mu.Unlock()
	switch r.Kind {
	case "files":
		j := newJob(dirDown, a.addr, r.Files)
		j.SetClip = true
		j.ClipSeq = clipSeq()
		a.eng.start(j)
	case "image":
		if err := clipWriteImage(img); err != nil {
			return
		}
		a.mu.Lock()
		a.ownLocalSeq = clipSeq()
		a.lastLocalSeq = a.ownLocalSeq
		a.mu.Unlock()
		a.flashTitle(fmt.Sprintf("↓ image copied (%s)", human(int64(len(img)))))
	}
}

func (a *agent) jobEvent(j *Job) {
	if j.State != "done" {
		return
	}
	n := 0
	for _, f := range j.Files {
		if !f.Dir {
			n++
		}
	}
	if j.Dir == dirDown && j.SetClip {
		j.mu.Lock()
		j.SetClip = false
		j.mu.Unlock()
		a.eng.save(j)
		if clipSeq() != j.ClipSeq {
			a.flashTitle(fmt.Sprintf("✓ %d %s saved to %s (clipboard changed meanwhile)", n, plural(n, "file"), filepath.Base(j.Dest)))
			return
		}
		if err := clipWriteFiles(j.topPaths()); err != nil {
			a.notify("Files saved to " + j.Dest + " but the clipboard could not be set: " + err.Error())
			return
		}
		a.mu.Lock()
		a.ownLocalSeq = clipSeq()
		a.lastLocalSeq = a.ownLocalSeq
		a.mu.Unlock()
		a.flashTitle(fmt.Sprintf("✓ %d %s ready to paste", n, plural(n, "file")))
	} else if j.Dir == dirUp {
		a.flashTitle(fmt.Sprintf("✓ %d %s ready to paste on %s", n, plural(n, "file"), a.host))
	}
}

func plural(n int, s string) string {
	if n == 1 {
		return s
	}
	return s + "s"
}

func (a *agent) flashTitle(s string) {
	a.mu.Lock()
	a.flash = s
	a.flashUntil = time.Now().Add(6 * time.Second)
	a.mu.Unlock()
}

func (a *agent) notify(s string) { a.send("notify", s) }

func (a *agent) jobCommand(cmd, id string) {
	j := a.eng.find(id)
	if j == nil {
		return
	}
	switch cmd {
	case "pause":
		a.eng.pause(j, true)
	case "resume":
		a.eng.pause(j, false)
		if j.State == "interrupted" || j.State == "paused" {
			j.mu.Lock()
			running := j.cancel != nil
			j.mu.Unlock()
			if !running {
				a.eng.start(j)
			}
		}
	case "cancel":
		a.eng.cancelJob(j)
	case "retry":
		j.mu.Lock()
		running := j.cancel != nil
		j.mu.Unlock()
		if !running && j.State != "done" {
			a.eng.pause(j, false)
			a.eng.start(j)
		}
	case "remove":
		j.mu.Lock()
		running := j.cancel != nil
		j.mu.Unlock()
		if !running {
			a.eng.remove(j)
		}
	case "open":
		if j.Dir == dirDown {
			p := j.Dest
			if p == "" {
				p = transfersDir()
			}
			openFolder(p)
		} else {
			a.notify("Sent to " + a.host + ": " + firstNonEmpty(j.Dest, "the remote TigerVNC Transfers folder"))
		}
	}
	a.mu.Lock()
	a.lastRows = ""
	a.mu.Unlock()
}

func firstNonEmpty(s ...string) string {
	for _, x := range s {
		if x != "" {
			return x
		}
	}
	return ""
}

func openFolder(p string) {
	switch runtime.GOOS {
	case "darwin":
		exec.Command("open", p).Start()
	case "windows":
		exec.Command("explorer.exe", p).Start()
	default:
		exec.Command("xdg-open", p).Start()
	}
}

// --- title bar and manager rows ---

func human(b int64) string {
	f := float64(b)
	switch {
	case b >= 1<<30:
		return fmt.Sprintf("%.1f GB", f/(1<<30))
	case b >= 1<<20:
		return fmt.Sprintf("%.1f MB", f/(1<<20))
	case b >= 1<<10:
		return fmt.Sprintf("%.0f KB", f/(1<<10))
	}
	return fmt.Sprintf("%d B", b)
}

// pair of sizes in one unit: "1.2/4.8 GB"
func humanPair(a, b int64) string {
	unit, div := "B", 1.0
	switch {
	case b >= 1<<30:
		unit, div = "GB", 1<<30
	case b >= 1<<20:
		unit, div = "MB", 1<<20
	case b >= 1<<10:
		unit, div = "KB", 1<<10
	}
	if div == 1 {
		return fmt.Sprintf("%d/%d B", a, b)
	}
	return fmt.Sprintf("%.1f/%.1f %s", float64(a)/div, float64(b)/div, unit)
}

func clock(d time.Duration) string {
	s := int(d.Seconds() + 0.5)
	if s >= 3600 {
		return fmt.Sprintf("%d:%02d:%02d", s/3600, s/60%60, s%60)
	}
	return fmt.Sprintf("%d:%02d", s/60, s%60)
}

func bar(pct float64, width int) string {
	full := int(pct/100*float64(width) + 0.5)
	if full > width {
		full = width
	}
	return strings.Repeat("█", full) + strings.Repeat("░", width-full)
}

func (j *Job) fileCount() int {
	n := 0
	for _, f := range j.Files {
		if !f.Dir {
			n++
		}
	}
	return n
}

func (j *Job) eta() string {
	r := j.rate.rate()
	left := j.Total - j.done.Load()
	if r < 1 || left <= 0 {
		return ""
	}
	return clock(time.Duration(float64(left)/r) * time.Second)
}

// title builds e.g. "⇅ 3 files · 1.2/4.8 GB · 62% ██████░░░░ 85 MB/s · 0:42 left".
func (a *agent) title() (string, int) {
	var up, down bool
	var files int
	var done, total int64
	var rate float64
	var verifying, reconnecting, paused, active bool
	for _, j := range a.eng.list() {
		switch j.State {
		case "running", "verifying", "paused":
		default:
			continue
		}
		active = true
		if j.Dir == dirUp {
			up = true
		} else {
			down = true
		}
		files += j.fileCount()
		done += j.done.Load()
		total += j.Total
		rate += j.rate.rate()
		verifying = verifying || j.State == "verifying"
		paused = paused || j.State == "paused"
		reconnecting = reconnecting || j.reconn.Load() > 0
	}
	a.mu.Lock()
	flash, until := a.flash, a.flashUntil
	a.mu.Unlock()
	if !active {
		if time.Now().Before(until) {
			return flash, -1
		}
		return "", -1
	}
	arrow := "↓"
	if up && down {
		arrow = "⇅"
	} else if up {
		arrow = "↑"
	}
	pct := 100.0
	if total > 0 {
		pct = float64(done) * 100 / float64(total)
	}
	s := fmt.Sprintf("%s %d %s · %s · %.0f%% %s", arrow, files, plural(files, "file"), humanPair(done, total), pct, bar(pct, 10))
	switch {
	case reconnecting:
		s += " · reconnecting…"
	case paused:
		s += " · paused"
	case verifying && pct >= 100:
		s += " · verifying…"
	default:
		if rate > 0 {
			s += fmt.Sprintf(" · %s/s", human(int64(rate)))
			if left := total - done; left > 0 {
				s += " · " + clock(time.Duration(float64(left)/rate)*time.Second) + " left"
			}
		}
	}
	return s, int(pct)
}

func (a *agent) ticker() {
	t := time.NewTicker(500 * time.Millisecond)
	lastCheck := time.Now()
	lastPct := -2
	for range t.C {
		s, pct := a.title()
		a.mu.Lock()
		changed := s != a.lastTitle
		a.lastTitle = s
		manager := a.manager
		st := a.status
		a.mu.Unlock()
		if changed {
			a.send("title", s)
		}
		if pct != lastPct {
			a.send("progress", strconv.Itoa(pct))
			lastPct = pct
		}
		if manager {
			a.sendRows()
		}
		// re-check a broken helper now and then, so a fix shows up by itself
		if st != "ready" && time.Since(lastCheck) > 15*time.Second {
			lastCheck = time.Now()
			go func() { a.check(); a.resumeInterrupted() }()
		}
	}
}

var stateLabel = map[string]string{
	"queued": "queued", "running": "copying", "paused": "paused", "verifying": "verifying",
	"done": "done", "failed": "failed", "cancelled": "cancelled", "interrupted": "interrupted",
}

func (a *agent) sendRows() {
	var b strings.Builder
	jobs := a.eng.list()
	a.mu.Lock()
	sel := a.selected
	a.mu.Unlock()
	var lines [][]string
	for i := len(jobs) - 1; i >= 0; i-- { // newest first
		j := jobs[i]
		arrow := "↓"
		if j.Dir == dirUp {
			arrow = "↑"
		}
		done := j.done.Load()
		pct := 100.0
		if j.Total > 0 {
			pct = float64(done) * 100 / float64(j.Total)
		}
		speed, eta := "", ""
		if j.State == "running" {
			if r := j.rate.rate(); r > 0 {
				speed = human(int64(r)) + "/s"
			}
			eta = j.eta()
		}
		st := stateLabel[j.State]
		if j.Err != "" {
			st += ": " + j.Err
		}
		if j.State == "running" && j.reconn.Load() > 0 {
			st = "reconnecting"
		}
		lines = append(lines, []string{"job", j.ID, arrow, j.Name, fmt.Sprintf("%d", j.fileCount()),
			humanPair(done, j.Total), fmt.Sprintf("%.0f%%", pct), speed, eta, st, j.Created.Format("Jan 2 15:04")})
		fmt.Fprint(&b, lines[len(lines)-1])
	}
	var files [][]string
	if j := a.eng.find(sel); j != nil {
		for i, f := range j.Files {
			if f.Dir {
				continue
			}
			d := j.Size(i)
			pct := 100.0
			if f.Size > 0 {
				pct = float64(d) * 100 / float64(f.Size)
			}
			files = append(files, []string{"file", f.Rel, humanPair(d, f.Size), fmt.Sprintf("%.0f%%", pct)})
			if len(files) >= 500 {
				files = append(files, []string{"file", fmt.Sprintf("… %d more", j.fileCount()-500), "", ""})
				break
			}
		}
		fmt.Fprint(&b, files)
	}
	a.mu.Lock()
	same := b.String() == a.lastRows
	a.lastRows = b.String()
	a.mu.Unlock()
	if same {
		return
	}
	a.send("jobs")
	for _, l := range lines {
		a.send(l...)
	}
	a.send("end")
	a.send("files", sel)
	for _, l := range files {
		a.send(l...)
	}
	a.send("end")
}

func (j *Job) Size(i int) int64 {
	if i < len(j.fileDone) {
		return j.fileDone[i].Load()
	}
	return 0
}

// --- pairing ---

func (a *agent) pair(text string) {
	t, err := parseToken(text)
	if err != nil {
		a.notify(err.Error())
		return
	}
	c, err := (&client{addr: a.addr, tok: &t}).dial(10 * time.Second)
	if err != nil {
		a.notify("Pairing with " + a.host + " failed: " + err.Error())
		return
	}
	c.Close()
	a.mu.Lock()
	a.tok = &t
	a.eng.cl.tok = &t
	a.mu.Unlock()
	a.send("savekey", t.String())
	a.flashTitle("✓ paired with the transfer helper")
	a.check()
	a.resumeInterrupted()
	a.diagnose()
}

// --- diagnose and fix ---

type check struct{ id, state, text, fix string }

func (a *agent) diagnose() {
	a.check()
	a.mu.Lock()
	hello, info, st, lastErr, tok := a.hello, a.info, a.status, a.lastErr, a.tok
	a.mu.Unlock()
	var cs []check
	add := func(id string, ok bool, text, fix string) {
		state := "ok"
		if !ok {
			state = "fail"
		} else {
			fix = ""
		}
		cs = append(cs, check{id, state, text, fix})
	}
	if hello == nil {
		add("reach", false, fmt.Sprintf("Helper not reachable at %s (%s)", a.addr, lastErr), "Install / start…")
	} else {
		add("reach", true, "Helper reachable at "+a.addr, "")
		add("version", hello.Proto == protoVersion,
			fmt.Sprintf("Helper version %s (protocol %d), viewer %s (protocol %d)", hello.Version, hello.Proto, version, protoVersion), "Update helper")
		why := "this viewer has no pairing key for it yet"
		if tok != nil {
			why = lastErr
		}
		add("pair", info != nil, map[bool]string{true: "Paired (key in the system keychain)", false: "Not paired: " + why}[info != nil], "Pair…")
	}
	if info != nil {
		add("session", info.Session == "ok", "Clipboard access: "+info.Session+" (user "+info.User+" on "+info.Host+", "+info.OS+")", "Reinstall…")
		add("autostart", info.Autostart == "ok", "Start at logon: "+info.Autostart, "Repair")
		add("firewall", info.Firewall == "ok", "Firewall: "+info.Firewall, "Repair")
		upd := info.Version == version
		cs = append(cs, check{"update", map[bool]string{true: "ok", false: "warn"}[upd],
			"Helper build " + info.Version + ", viewer build " + version, map[bool]string{true: "", false: "Update helper"}[upd]})
	}
	a.send("diag", st)
	for _, c := range cs {
		a.send("check", c.id, c.state, c.text, c.fix)
	}
	a.send("end")
}

func (a *agent) remoteOS() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.info != nil {
		return strings.SplitN(a.info.OS, "/", 2)[0]
	}
	if a.hello != nil {
		return strings.SplitN(a.hello.OS, "/", 2)[0]
	}
	return "windows"
}

func bootstrapCmd(osName string, pairOnly bool) string {
	if osName == "darwin" {
		if pairOnly {
			return `"$HOME/Library/Application Support/vncxfer/vncxfer" pair`
		}
		return "curl -fsSL " + releaseBase + "install.sh | sh"
	}
	if pairOnly {
		return `"%LOCALAPPDATA%\vncxfer\vncxfer.exe" pair`
	}
	return `powershell -ep bypass -c "irm ` + releaseBase + `install.ps1 | iex"`
}

func (a *agent) fix(id string) {
	defer a.diagnose()
	switch id {
	case "reach", "session":
		a.send("bootstrap", a.remoteOS(), bootstrapCmd(a.remoteOS(), false))
	case "pair":
		a.send("bootstrap", a.remoteOS(), bootstrapCmd(a.remoteOS(), true))
	case "autostart", "firewall":
		c, err := a.authedConn()
		if err != nil {
			a.notify(err.Error())
			return
		}
		defer c.Close()
		c.c.SetDeadline(time.Now().Add(2 * time.Minute))
		if _, _, err := c.call(&Msg{Op: "repair"}, nil, 0); err != nil {
			a.notify("Repair: " + err.Error())
		}
	case "version", "update":
		if err := a.pushUpdate(); err != nil {
			a.notify("Update: " + err.Error() + "\nUse Install / start instead.")
			a.send("bootstrap", a.remoteOS(), bootstrapCmd(a.remoteOS(), false))
		}
	}
}

// helperBinary finds a helper build for the remote OS shipped next to the
// agent ("vncxfer-windows-amd64.exe", "vncxfer-darwin-universal"), or the
// agent itself when the remote runs the same OS.
func helperBinary(remote string) (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	dir := filepath.Dir(exe)
	osName, arch, _ := strings.Cut(remote, "/")
	names := []string{"vncxfer-" + osName + "-" + arch, "vncxfer-" + osName + "-universal"}
	if osName == "windows" {
		names = []string{"vncxfer-windows-" + arch + ".exe"}
	}
	for _, n := range names {
		for _, d := range []string{dir, filepath.Join(dir, "vncxfer-helpers")} {
			if _, err := os.Stat(filepath.Join(d, n)); err == nil {
				return filepath.Join(d, n), nil
			}
		}
	}
	if osName == runtime.GOOS && (arch == runtime.GOARCH || osName == "darwin") {
		return exe, nil
	}
	return "", errors.New("no helper build for " + remote + " is shipped with this viewer")
}

func (a *agent) pushUpdate() error {
	a.mu.Lock()
	info := a.info
	a.mu.Unlock()
	if info == nil {
		return errors.New("helper not paired")
	}
	p, err := helperBinary(info.OS)
	if err != nil {
		return err
	}
	img, err := os.ReadFile(p)
	if err != nil {
		return err
	}
	c, err := a.authedConn()
	if err != nil {
		return err
	}
	defer c.Close()
	h := sha256.Sum256(img)
	if _, _, err := c.call(&Msg{Op: "update", Hash: h[:]}, img, 0); err != nil {
		return err
	}
	a.flashTitle("⟳ helper updated, restarting (up to a minute)…")
	for i := 0; i < 150; i++ {
		time.Sleep(time.Second)
		a.mu.Lock()
		a.status = "checking"
		a.mu.Unlock()
		a.check()
		if a.ready() {
			return nil
		}
	}
	return errors.New("helper did not come back after the update")
}
