package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

const agentLabel = "com.theprsi.vncxfer"

func installDir() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "Library", "Application Support", "vncxfer")
}
func installedExe() string { return filepath.Join(installDir(), "vncxfer") }
func logPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "Library", "Logs", "vncxfer.log")
}
func plistPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "Library", "LaunchAgents", agentLabel+".plist")
}
func guiDomain() string { return "gui/" + strconv.Itoa(os.Getuid()) }

func sessionStatus() string {
	out, _ := exec.Command("launchctl", "managername").Output()
	if m := strings.TrimSpace(string(out)); m != "Aqua" {
		return "running outside the desktop session (" + m + "); the clipboard needs the logged-in GUI session"
	}
	return "ok"
}

func autostartStatus() string {
	b, err := os.ReadFile(plistPath())
	if err != nil {
		return "no LaunchAgent"
	}
	if !strings.Contains(string(b), installedExe()) {
		return "LaunchAgent points elsewhere"
	}
	if exec.Command("launchctl", "print", guiDomain()+"/"+agentLabel).Run() != nil {
		return "LaunchAgent not loaded"
	}
	return "ok"
}

const socketfilterfw = "/usr/libexec/ApplicationFirewall/socketfilterfw"

func firewallStatus() string {
	out, _ := exec.Command(socketfilterfw, "--getglobalstate").Output()
	if !strings.Contains(string(out), "enabled") {
		return "ok"
	}
	out, _ = exec.Command(socketfilterfw, "--getappblocked", installedExe()).Output()
	if strings.Contains(string(out), "permitted") {
		return "ok"
	}
	return "macOS firewall is on and does not allow vncxfer"
}

func plist() string {
	q := func(s string) string {
		return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
	}
	return `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key><string>` + agentLabel + `</string>
	<key>ProgramArguments</key><array><string>` + q(installedExe()) + `</string><string>serve</string></array>
	<key>RunAtLoad</key><true/>
	<key>KeepAlive</key><dict><key>SuccessfulExit</key><false/></dict>
	<key>LimitLoadToSessionType</key><string>Aqua</string>
	<key>ProcessType</key><string>Interactive</string>
	<key>StandardErrorPath</key><string>` + q(logPath()) + `</string>
</dict>
</plist>
`
}

func installAutostart() error {
	os.MkdirAll(filepath.Dir(plistPath()), 0o755)
	if err := os.WriteFile(plistPath(), []byte(plist()), 0o644); err != nil {
		return err
	}
	exec.Command("launchctl", "bootout", guiDomain()+"/"+agentLabel).Run()
	if out, err := exec.Command("launchctl", "bootstrap", guiDomain(), plistPath()).CombinedOutput(); err != nil {
		return fmt.Errorf("launchctl bootstrap: %v %s", err, out)
	}
	return nil
}

func fixFirewall() error {
	if firewallStatus() == "ok" {
		return nil
	}
	return fmt.Errorf("run: sudo %s --add %q && sudo %s --unblockapp %q", socketfilterfw, installedExe(), socketfilterfw, installedExe())
}

func startHelper() error {
	return exec.Command("launchctl", "kickstart", "-k", guiDomain()+"/"+agentLabel).Run()
}

func stopHelpers() {} // kickstart -k replaces the running instance

func uninstall() error {
	exec.Command("launchctl", "bootout", guiDomain()+"/"+agentLabel).Run()
	return os.Remove(plistPath())
}

func detachConsole() {}

func restartSelf() {
	if autostartStatus() == "ok" {
		exec.Command("launchctl", "kickstart", "-k", guiDomain()+"/"+agentLabel).Run()
	}
	os.Exit(0) // launchd (KeepAlive) starts the new binary
}
