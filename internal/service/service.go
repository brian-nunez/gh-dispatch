// Package service installs, uninstalls, and inspects user-level background services
// (launchd on macOS, systemd --user on Linux) without requiring root privileges.
package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

const (
	// LaunchdLabel is the macOS LaunchAgent label.
	LaunchdLabel = "com.gh-dispatch.agent"
	// SystemdUnit is the Linux systemd user service unit name.
	SystemdUnit = "gh-dispatch.service"

	osDarwin = "darwin"
	osLinux  = "linux"
	dirPerm  = 0o750
	filePerm = 0o600
)

// ErrUnsupportedOS is returned when service management is invoked on an unsupported OS.
var ErrUnsupportedOS = errors.New("unsupported operating system for user service management")

// Status describes the installation and runtime state of the user service.
type Status struct {
	Platform    string `json:"platform"`
	Installed   bool   `json:"installed"`
	ServicePath string `json:"service_path"`
	Detail      string `json:"detail,omitempty"`
}

// Path returns the user-level service definition path for goos and home.
func Path(goos, home string) (string, error) {
	switch goos {
	case osDarwin:
		return filepath.Join(home, "Library", "LaunchAgents", LaunchdLabel+".plist"), nil
	case osLinux:
		return filepath.Join(home, ".config", "systemd", "user", SystemdUnit), nil
	default:
		return "", fmt.Errorf("%w: %s", ErrUnsupportedOS, goos)
	}
}

// RenderUnit renders the launchd plist (macOS) or systemd user unit (Linux).
func RenderUnit(goos, binPath, configDir, logDir string) (string, error) {
	switch goos {
	case osDarwin:
		pathEnv := os.Getenv("PATH")
		if pathEnv == "" {
			pathEnv = "/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"
		}

		return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key>
  <string>%s</string>
  <key>ProgramArguments</key>
  <array>
    <string>%s</string>
    <string>--config-dir</string>
    <string>%s</string>
    <string>watch</string>
  </array>
  <key>EnvironmentVariables</key>
  <dict>
    <key>PATH</key>
    <string>%s</string>
  </dict>
  <key>RunAtLoad</key>
  <true/>
  <key>KeepAlive</key>
  <true/>
  <key>StandardOutPath</key>
  <string>%s</string>
  <key>StandardErrorPath</key>
  <string>%s</string>
</dict>
</plist>
`, LaunchdLabel, binPath, configDir, pathEnv, filepath.Join(logDir, "gh-dispatch.out.log"), filepath.Join(logDir, "gh-dispatch.err.log")), nil

	case osLinux:
		return fmt.Sprintf(`[Unit]
Description=gh-dispatch GitHub event watcher and agent dispatcher
After=network-online.target

[Service]
Type=simple
ExecStart=%q --config-dir %q watch
Restart=on-failure
RestartSec=10

[Install]
WantedBy=default.target
`, binPath, configDir), nil

	default:
		return "", fmt.Errorf("%w: %s", ErrUnsupportedOS, goos)
	}
}

// Install writes and enables the user-level background service for the current OS.
func Install(ctx context.Context, binPath, configDir, stateDir string) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}

	svcPath, err := Path(runtime.GOOS, home)
	if err != nil {
		return "", err
	}

	if mkErr := os.MkdirAll(filepath.Dir(svcPath), dirPerm); mkErr != nil {
		return "", fmt.Errorf("create service directory: %w", mkErr)
	}

	if mkErr := os.MkdirAll(stateDir, dirPerm); mkErr != nil {
		return "", fmt.Errorf("create state directory: %w", mkErr)
	}

	content, err := RenderUnit(runtime.GOOS, binPath, configDir, stateDir)
	if err != nil {
		return "", err
	}

	if wrErr := os.WriteFile(svcPath, []byte(content), filePerm); wrErr != nil {
		return "", fmt.Errorf("write service file %s: %w", svcPath, wrErr)
	}

	return svcPath, enableService(ctx, svcPath)
}

func enableService(ctx context.Context, svcPath string) error {
	switch runtime.GOOS {
	case osDarwin:
		runBestEffort(ctx, "launchctl", "unload", svcPath)

		out, err := exec.CommandContext(ctx, "launchctl", "load", "-w", svcPath).CombinedOutput()
		if err != nil {
			return fmt.Errorf("launchctl load failed: %w (%s)", err, strings.TrimSpace(string(out)))
		}
	case osLinux:
		runBestEffort(ctx, "systemctl", "--user", "daemon-reload")

		out, err := exec.CommandContext(ctx, "systemctl", "--user", "enable", "--now", SystemdUnit).
			CombinedOutput()
		if err != nil {
			return fmt.Errorf(
				"systemctl --user enable failed: %w (%s)",
				err,
				strings.TrimSpace(string(out)),
			)
		}
	}

	return nil
}

// Uninstall disables and removes the user-level background service.
func Uninstall(ctx context.Context) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}

	svcPath, err := Path(runtime.GOOS, home)
	if err != nil {
		return "", err
	}

	switch runtime.GOOS {
	case osDarwin:
		runBestEffort(ctx, "launchctl", "unload", "-w", svcPath)
	case osLinux:
		runBestEffort(ctx, "systemctl", "--user", "disable", "--now", SystemdUnit)
	}

	if rmErr := os.Remove(svcPath); rmErr != nil && !os.IsNotExist(rmErr) {
		return svcPath, fmt.Errorf("remove service file %s: %w", svcPath, rmErr)
	}

	if runtime.GOOS == osLinux {
		runBestEffort(ctx, "systemctl", "--user", "daemon-reload")
	}

	return svcPath, nil
}

// Inspect returns the current installation and runtime status of the user service.
func Inspect(ctx context.Context) (Status, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return Status{}, fmt.Errorf("resolve home directory: %w", err)
	}

	svcPath, err := Path(runtime.GOOS, home)
	if err != nil {
		return Status{Platform: runtime.GOOS, Installed: false, ServicePath: "", Detail: ""}, err
	}

	st := Status{
		Platform:    runtime.GOOS,
		Installed:   false,
		ServicePath: svcPath,
		Detail:      "",
	}
	if _, statErr := os.Stat(svcPath); statErr == nil {
		st.Installed = true
	}

	if st.Installed {
		st.Detail = queryServiceDetail(ctx)
	}

	return st, nil
}

func runBestEffort(ctx context.Context, bin string, args ...string) {
	if err := exec.CommandContext(ctx, bin, args...).Run(); err != nil {
		return
	}
}

func queryServiceDetail(ctx context.Context) string {
	var cmd *exec.Cmd

	switch runtime.GOOS {
	case osDarwin:
		cmd = exec.CommandContext(ctx, "launchctl", "list", LaunchdLabel)
	case osLinux:
		cmd = exec.CommandContext(ctx, "systemctl", "--user", "is-active", SystemdUnit)
	default:
		return ""
	}

	out, err := cmd.CombinedOutput()
	if err != nil && len(out) == 0 {
		return err.Error()
	}

	return strings.TrimSpace(string(out))
}
