// vncxfer: clipboard and file transfer for the TigerVNC viewer.
//
//	vncxfer serve                 remote helper (started at logon)
//	vncxfer install [--pair]      install for this user: autostart, firewall, start
//	vncxfer doctor [--fix]        check (and repair) the helper on this machine
//	vncxfer pair                  show the pairing token and put it on the clipboard
//	vncxfer uninstall
//	vncxfer agent ...             the viewer's transfer engine (started by vncviewer)
//	vncxfer info|get|put|resume <host> [paths]   CLI client, token in $VNCXFER_PAIR
package main

import (
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	cmd, args := os.Args[1], os.Args[2:]
	fs := flag.NewFlagSet(cmd, flag.ExitOnError)
	listen := fs.String("listen", "", "serve: listen on this address only (default: tailnet and LAN addresses)")
	port := fs.Int("port", defaultPort, "helper port")
	fix := fs.Bool("fix", false, "doctor: repair what is broken")
	doPair := fs.Bool("pair", false, "install: show the pairing token afterwards")
	viewer := fs.String("viewer", "", "agent: viewer control address")
	host := fs.String("host", "", "agent: remote host")
	streams := fs.Int("streams", 8, "parallel streams")
	fs.Parse(args)
	var err error
	switch cmd {
	case "serve":
		detachConsole()
		if f, e := os.OpenFile(logPath(), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); e == nil && runtime.GOOS == "windows" {
			log.SetOutput(f)
		}
		err = runServe(*listen, *port)
	case "agent":
		err = runAgent(*viewer, *host, *port)
	case "pair":
		err = pairCmd()
	case "token":
		var id *identity
		if id, err = loadOrCreateIdentity(); err == nil {
			fmt.Println(id.tok.String())
		}
	case "install":
		err = install(*doPair, *port)
	case "uninstall":
		err = uninstall()
	case "doctor":
		err = doctor(*fix, *port)
	case "version":
		fmt.Printf("vncxfer %s (protocol %d, %s/%s)\n", version, protoVersion, runtime.GOOS, runtime.GOARCH)
	case "info", "get", "put", "resume":
		err = cli(cmd, fs.Args(), *port, *streams)
	default:
		usage()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "vncxfer:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: vncxfer serve|install [--pair]|doctor [--fix]|pair|uninstall|version|info|get|put|resume <host> [paths]")
	os.Exit(2)
}

func pairCmd() error {
	id, err := loadOrCreateIdentity()
	if err != nil {
		return err
	}
	t := id.tok.String()
	fmt.Println("Pairing token (keep it private):")
	fmt.Println(t)
	if err := clipWriteText(t); err != nil {
		fmt.Println("Could not put it on the clipboard:", err)
		return nil
	}
	fmt.Println("\nIt is on the clipboard now; a TigerVNC viewer connected to this desktop picks it up by itself.")
	fmt.Println("The clipboard is cleared in 20 seconds.")
	time.Sleep(20 * time.Second)
	if clipText() == t {
		clipWriteText("")
	}
	return nil
}

func copySelf() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	exe, _ = filepath.EvalSymlinks(exe)
	dst := installedExe()
	if a, b := filepath.Clean(exe), filepath.Clean(dst); strings.EqualFold(a, b) {
		return nil
	}
	img, err := os.ReadFile(exe)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	stopHelpers()
	if _, err := os.Stat(dst); err == nil {
		tmp := dst + ".new"
		if err := os.WriteFile(tmp, img, 0o755); err != nil {
			return err
		}
		os.Remove(dst + ".old")
		if err := os.Rename(dst, dst+".old"); err != nil {
			return err
		}
		return os.Rename(tmp, dst)
	}
	return os.WriteFile(dst, img, 0o755)
}

func install(pair bool, port int) error {
	if s := sessionStatus(); s != "ok" {
		fmt.Println("warning:", s)
	}
	step := func(name string, err error) {
		if err != nil {
			fmt.Printf("  %-10s FAILED: %v\n", name, err)
		} else {
			fmt.Printf("  %-10s ok\n", name)
		}
	}
	fmt.Println("Installing vncxfer", version, "to", installedExe())
	if err := copySelf(); err != nil {
		return err
	}
	step("binary", nil)
	step("autostart", installAutostart())
	step("start", startHelper())
	// last: it may need a UAC prompt, and the helper is already up meanwhile
	if firewallStatus() != "ok" {
		step("firewall", fixFirewall())
	} else {
		step("firewall", nil)
	}
	if _, err := waitRunning(port, 15*time.Second); err != nil {
		step("listening", err)
	} else {
		step("listening", nil)
	}
	if pair {
		return pairCmd()
	}
	return nil
}

// waitRunning dials the helper on this machine's tailnet/LAN addresses.
func waitRunning(port int, d time.Duration) (*Info, error) {
	end := time.Now().Add(d)
	for {
		for _, ip := range listenIPs() {
			c, err := (&client{addr: net.JoinHostPort(ip, strconv.Itoa(port))}).dial(2 * time.Second)
			if err == nil {
				c.Close()
				return c.info, nil
			}
		}
		if time.Now().After(end) {
			return nil, errors.New("helper is not listening on port " + strconv.Itoa(port))
		}
		time.Sleep(500 * time.Millisecond)
	}
}

func doctor(fix bool, port int) error {
	bad := 0
	report := func(name string, ok bool, text string) {
		mark := "ok  "
		if !ok {
			mark = "FAIL"
			bad++
		}
		fmt.Printf("[%s] %-10s %s\n", mark, name, text)
	}
	exe, _ := os.Executable()
	_, statErr := os.Stat(installedExe())
	report("installed", statErr == nil, installedExe())
	a := autostartStatus()
	report("autostart", a == "ok", a)
	f := firewallStatus()
	report("firewall", f == "ok", f)
	ips := listenIPs()
	report("network", len(ips) > 0, "tailnet/LAN addresses: "+strings.Join(ips, ", "))
	running, err := waitRunning(port, 0)
	if err != nil {
		report("running", false, err.Error())
	} else {
		report("running", running.Proto == protoVersion, fmt.Sprintf("version %s (protocol %d); this binary %s", running.Version, running.Proto, version))
		if id, err := loadOrCreateIdentity(); err == nil {
			for _, ip := range ips {
				c, err := (&client{addr: net.JoinHostPort(ip, strconv.Itoa(port)), tok: &id.tok}).dial(3 * time.Second)
				if err == nil {
					c.Close()
					report("session", c.info.Session == "ok", c.info.Session)
					break
				}
			}
		}
	}
	report("this run", sessionStatus() == "ok", "doctor itself: "+sessionStatus()+" ("+exe+")")
	if bad == 0 || !fix {
		if bad > 0 {
			fmt.Println("\nRun `vncxfer doctor --fix` to repair.")
		}
		return nil
	}
	fmt.Println("\nRepairing:")
	return install(false, port)
}

// --- CLI client (testing and scripting) ---

func cli(cmd string, args []string, port, streams int) error {
	if len(args) < 1 {
		usage()
	}
	addr := args[0]
	if _, _, err := net.SplitHostPort(addr); err != nil {
		addr = net.JoinHostPort(addr, strconv.Itoa(port))
	}
	t, err := parseToken(os.Getenv("VNCXFER_PAIR"))
	if err != nil {
		return fmt.Errorf("set VNCXFER_PAIR to the pairing token: %v", err)
	}
	cl := &client{addr: addr, tok: &t}
	c, err := cl.dial(10 * time.Second)
	if err != nil {
		return err
	}
	if cmd == "info" {
		fmt.Printf("%+v\n", *c.info)
		c.Close()
		return nil
	}
	e := newEngine(cl, addr)
	e.streams = streams
	var j *Job
	switch cmd {
	case "get":
		r, img, err := c.call(&Msg{Op: "clip"}, nil, 128<<20)
		c.Close()
		if err != nil {
			return err
		}
		if r.Kind == "image" {
			p := filepath.Join(transfersDir(), jobName()+".png")
			os.MkdirAll(transfersDir(), 0o755)
			fmt.Println("image →", p)
			return os.WriteFile(p, img, 0o644)
		}
		if r.Kind != "files" {
			return fmt.Errorf("remote clipboard holds %q, not files", r.Kind)
		}
		j = newJob(dirDown, addr, r.Files)
	case "put":
		c.Close()
		ents, err := manifest(args[1:])
		if err != nil {
			return err
		}
		j = newJob(dirUp, addr, ents)
	case "resume":
		c.Close()
		for _, o := range e.list() {
			if o.State == "interrupted" || o.State == "failed" {
				j = o
			}
		}
		if j == nil {
			return errors.New("nothing to resume")
		}
	}
	donec := make(chan struct{})
	e.onEvent = func(x *Job) {
		if x.State == "done" || x.State == "failed" || x.State == "cancelled" {
			select {
			case <-donec:
			default:
				close(donec)
			}
		}
	}
	start := time.Now()
	e.start(j)
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	a := &agent{eng: e}
	for {
		select {
		case <-tick.C:
			s, _ := a.title()
			fmt.Fprintf(os.Stderr, "\r%-110s", s)
			continue
		case <-donec:
		}
		break
	}
	el := time.Since(start)
	moved := j.Total - j.doneAt
	fmt.Fprintln(os.Stderr)
	if j.State != "done" {
		return fmt.Errorf("%s: %s", j.State, j.Err)
	}
	fmt.Printf("%s %d files, %s in %s = %s/s (%d streams), verified; dest %s\n", j.Dir, j.fileCount(), human(moved),
		el.Round(10*time.Millisecond), human(int64(float64(moved)/el.Seconds())), streams, j.Dest)
	return nil
}
