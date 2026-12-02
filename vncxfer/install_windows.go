package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"
)

const taskName = "TigerVNC transfer helper"
const fwRule = "TigerVNC transfer helper (tailnet)"

func installDir() string   { return filepath.Join(os.Getenv("LOCALAPPDATA"), "vncxfer") }
func installedExe() string { return filepath.Join(installDir(), "vncxfer.exe") }
func logPath() string      { return filepath.Join(installDir(), "helper.log") }

func ps(script string) (string, error) {
	cmd := exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-Command", script)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000} // CREATE_NO_WINDOW
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func psq(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

func sessionStatus() string {
	if sessionID() == 0 {
		return "running in session 0 (as a service); it must run in the logged-in desktop session"
	}
	return "ok"
}

func autostartStatus() string {
	out, err := ps("$t = Get-ScheduledTask -TaskName " + psq(taskName) + " -ErrorAction Stop; " +
		"if (-not $t.Triggers[0].Repetition.Interval) { 'norepeat' } else { $t.Actions[0].Execute }")
	if err != nil {
		return "no logon task"
	}
	if out == "norepeat" {
		return "logon task does not restart the helper if it stops"
	}
	if !strings.EqualFold(filepath.Clean(out), filepath.Clean(installedExe())) {
		return "logon task points at " + out
	}
	return "ok"
}

func firewallStatus() string {
	out, err := ps("$r = Get-NetFirewallRule -DisplayName " + psq(fwRule) + " -ErrorAction Stop; " +
		"\"$($r.Enabled) $(($r | Get-NetFirewallPortFilter).LocalPort)\"")
	if err != nil {
		return "no inbound rule for port 5960"
	}
	if !strings.HasPrefix(out, "True") {
		return "inbound rule disabled"
	}
	return "ok"
}

func installAutostart() error {
	exe := installedExe()
	script := fmt.Sprintf(`$u = [Security.Principal.WindowsIdentity]::GetCurrent().Name
$a = New-ScheduledTaskAction -Execute %s -Argument 'serve'
$t = New-ScheduledTaskTrigger -AtLogOn -User $u
# re-run every 2 minutes; IgnoreNew makes that a no-op while the helper runs,
# and brings it back within 2 minutes if it died
$t.Repetition = (New-ScheduledTaskTrigger -Once -At (Get-Date) -RepetitionInterval (New-TimeSpan -Minutes 2)).Repetition
$s = New-ScheduledTaskSettingsSet -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries -ExecutionTimeLimit 0 -RestartCount 999 -RestartInterval (New-TimeSpan -Minutes 1) -MultipleInstances IgnoreNew
$p = New-ScheduledTaskPrincipal -UserId $u -LogonType Interactive -RunLevel Limited
Register-ScheduledTask -TaskName %s -Action $a -Trigger $t -Settings $s -Principal $p -Force | Out-Null`, psq(exe), psq(taskName))
	if out, err := ps(script); err != nil {
		if strings.Contains(out, "Access is denied") {
			return fmt.Errorf("the logon task %q was created by an administrator; remove it in an elevated PowerShell (Unregister-ScheduledTask %s) and run the installer again", taskName, psq(taskName))
		}
		return fmt.Errorf("registering the logon task: %v %s", err, out)
	}
	return nil
}

func isAdmin() bool {
	out, _ := ps("([Security.Principal.WindowsPrincipal][Security.Principal.WindowsIdentity]::GetCurrent()).IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)")
	return out == "True"
}

func fixFirewall() error {
	script := fmt.Sprintf("Remove-NetFirewallRule -DisplayName %s -ErrorAction SilentlyContinue; "+
		"New-NetFirewallRule -DisplayName %s -Direction Inbound -Action Allow -Protocol TCP -LocalPort %d "+
		"-RemoteAddress 100.64.0.0/10,fd7a:115c:a1e0::/48 -Program %s -Profile Any | Out-Null",
		psq(fwRule), psq(fwRule), defaultPort, psq(installedExe()))
	if isAdmin() {
		if out, err := ps(script); err != nil {
			return fmt.Errorf("%v %s", err, out)
		}
		return nil
	}
	// not elevated: ask through UAC, visibly
	fmt.Println("Adding the firewall rule needs administrator rights; approve the UAC prompt.")
	_, err := ps("Start-Process powershell.exe -Verb RunAs -Wait -WindowStyle Hidden -ArgumentList '-NoProfile','-Command'," + psq(script))
	if err != nil {
		return err
	}
	if firewallStatus() != "ok" {
		return fmt.Errorf("firewall rule still missing")
	}
	return nil
}

func startHelper() error {
	_, err := ps("Start-ScheduledTask -TaskName " + psq(taskName))
	return err
}

func stopHelpers() {
	// other running helpers (an old version), not this process
	ps(fmt.Sprintf("Get-Process vncxfer -ErrorAction SilentlyContinue | ? { $_.Id -ne %d -and $_.Path -eq %s } | Stop-Process -Force", os.Getpid(), psq(installedExe())))
}

func uninstall() error {
	ps("Unregister-ScheduledTask -TaskName " + psq(taskName) + " -Confirm:$false -ErrorAction SilentlyContinue")
	stopHelpers()
	if isAdmin() {
		ps("Remove-NetFirewallRule -DisplayName " + psq(fwRule) + " -ErrorAction SilentlyContinue")
	} else {
		fmt.Println("Remove the firewall rule as administrator: Remove-NetFirewallRule -DisplayName '" + fwRule + "'")
	}
	return nil
}

var (
	pGetConsoleProcessList = kernel32.NewProc("GetConsoleProcessList")
	pFreeConsole           = kernel32.NewProc("FreeConsole")
)

// detachConsole closes the console window that Windows opens for a console
// program started from the logon task; a terminal the user started is kept.
func detachConsole() {
	var pids [4]uint32
	n, _, _ := pGetConsoleProcessList.Call(uintptr(unsafe.Pointer(&pids[0])), 4)
	if n == 1 {
		pFreeConsole.Call()
	}
}

func restartSelf() {
	if autostartStatus() == "ok" {
		// the task starts the new binary once this instance has exited
		cmd := exec.Command("powershell.exe", "-NoProfile", "-Command", "Start-Sleep 2; Start-ScheduledTask -TaskName "+psq(taskName))
		cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: 0x08000000 | 0x00000008} // no window, detached
		cmd.Start()
	} else {
		exe, _ := os.Executable()
		cmd := exec.Command(exe, "serve")
		cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: 0x08000000 | 0x00000200}
		cmd.Start()
	}
	os.Exit(0)
}
