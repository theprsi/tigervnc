//go:build !windows && !darwin

package main

// shortcut: no clipboard or autostart on Linux yet; the CLI client and a
// headless helper still work. Upgrade with xclip/wl-clipboard and a systemd
// user unit if a Linux remote is needed.

import (
	"errors"
	"os"
	"path/filepath"
)

var errUnsupported = errors.New("not supported on this OS yet")

func clipSeq() int64                              { return 0 }
func clipRead() (string, []string, []byte, error) { return "", nil, nil, nil }
func clipWriteFiles([]string) error               { return errUnsupported }
func clipWriteImage([]byte) error                 { return errUnsupported }
func clipWriteText(string) error                  { return errUnsupported }
func clipText() string                            { return "" }
func sessionStatus() string                       { return "no clipboard support on this OS" }
func autostartStatus() string                     { return "not supported on this OS" }
func firewallStatus() string                      { return "ok" }
func installAutostart() error                     { return errUnsupported }
func fixFirewall() error                          { return nil }
func startHelper() error                          { return errUnsupported }
func stopHelpers()                                {}
func uninstall() error                            { return nil }
func detachConsole()                              {}
func restartSelf()                                { os.Exit(0) }
func installDir() string                          { h, _ := os.UserHomeDir(); return filepath.Join(h, ".local", "bin") }
func installedExe() string                        { return filepath.Join(installDir(), "vncxfer") }
func logPath() string                             { return filepath.Join(os.TempDir(), "vncxfer.log") }
