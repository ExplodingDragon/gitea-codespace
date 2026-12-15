// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

// Command adapter starts Selkies in the Dev Container's remote user session.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
)

type options struct {
	Session  any            `json:"session"`
	Settings map[string]any `json:"settings"`
}

type launchConfig struct {
	Arguments   []string          `json:"arguments"`
	Environment map[string]string `json:"environment,omitempty"`
	Application []string          `json:"application,omitempty"`
}

var settingName = regexp.MustCompile(`^[a-z][a-z0-9_-]*$`)

func readOptions(input io.Reader) (options, error) {
	var request struct {
		ProtocolVersion   int     `json:"protocolVersion"`
		Initialize        bool    `json:"initialize"`
		TemplateOptions   options `json:"templateOptions"`
		RepositoryOptions options `json:"repositoryOptions"`
	}
	decoder := json.NewDecoder(input)
	decoder.DisallowUnknownFields()
	decoder.UseNumber()
	if err := decoder.Decode(&request); err != nil {
		return options{}, fmt.Errorf("decode Selkies options: %w", err)
	}
	if request.ProtocolVersion != 1 {
		return options{}, fmt.Errorf("unsupported Web IDE protocol %d", request.ProtocolVersion)
	}

	merged := options{Session: "builtin", Settings: make(map[string]any)}
	for _, source := range []options{request.TemplateOptions, request.RepositoryOptions} {
		if source.Session != nil {
			merged.Session = source.Session
		}
		normalized := make(map[string]any, len(source.Settings))
		for name, value := range source.Settings {
			if !settingName.MatchString(name) {
				return options{}, fmt.Errorf("invalid Selkies setting name %q", name)
			}
			switch value.(type) {
			case string, bool, json.Number:
			default:
				return options{}, fmt.Errorf("settings.%s must be a string, number or boolean", name)
			}
			// Selkies accepts both spellings. Merge aliases before applying the repository override.
			key := strings.ReplaceAll(name, "_", "-")
			if _, duplicate := normalized[key]; duplicate {
				return options{}, fmt.Errorf("duplicate Selkies setting %q", key)
			}
			normalized[key] = value
		}
		maps.Copy(merged.Settings, normalized)
	}
	return merged, nil
}

func (o options) launch(address, adapter string) (launchConfig, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return launchConfig{}, fmt.Errorf("invalid Web IDE address: %w", err)
	}
	// Keep the single Gateway listener even when the image sets SELKIES_* defaults.
	fixed := map[string]string{
		"addr": host, "port": port, "public": "false", "unix-socket": "", "subfolder": "",
		"enable-https": "false", "https-port": "0", "enable-basic-auth": "false", "master-token": "", "tokens-file": "",
		"mode": "websockets", "enable-dual-mode": "false", "quarantine-xdg": "off",
		"desktop": "false", "wm": "false",
	}
	cfg := launchConfig{Arguments: []string{"session"}, Environment: make(map[string]string)}
	switch session := o.Session.(type) {
	case string:
		desktop := strings.TrimSpace(session)
		if desktop == "" || strings.ContainsAny(desktop, " \t\n\r\x00") {
			return launchConfig{}, fmt.Errorf("session must name a desktop; use an argument array for an application")
		}
		if desktop == "builtin" {
			fixed["desktop"] = "true"
		} else {
			cfg.Arguments = append(cfg.Arguments, "--session="+desktop)
		}
	case []any:
		for _, arg := range session {
			value, ok := arg.(string)
			if !ok || strings.ContainsRune(value, 0) {
				return launchConfig{}, fmt.Errorf("session arguments must be strings without NUL bytes")
			}
			cfg.Application = append(cfg.Application, value)
		}
		if len(cfg.Application) == 0 || strings.TrimSpace(cfg.Application[0]) == "" {
			return launchConfig{}, fmt.Errorf("session must specify an application")
		}
		// Only this fixed command is parsed by Selkies. The application argv stays in JSON.
		fixed["wm"] = "true"
		cfg.Arguments = append(cfg.Arguments, "--session="+adapter+" app")
	default:
		return launchConfig{}, fmt.Errorf("session must be a desktop name or an application argument array")
	}
	for _, name := range slices.Sorted(maps.Keys(o.Settings)) {
		if _, managed := fixed[name]; managed || name == "session" || name == "wayland-session" || name == "runtime-dir" {
			return launchConfig{}, fmt.Errorf("settings.%s is managed by the Selkies provider", name)
		}
		value := fmt.Sprint(o.Settings[name])
		if strings.ContainsRune(value, 0) {
			return launchConfig{}, fmt.Errorf("settings.%s contains a NUL byte", name)
		}
		// The session starts gpu-probe without forwarding its command-line flags.
		// Both the probe and the streaming server read these environment variables.
		switch name {
		case "auto-gpu":
			cfg.Environment["SELKIES_AUTO_GPU"] = value
		case "render-dri":
			cfg.Environment["SELKIES_RENDER_DRI"] = value
		default:
			cfg.Arguments = append(cfg.Arguments, "--"+name+"="+value)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(fixed)) {
		cfg.Arguments = append(cfg.Arguments, "--"+name+"="+fixed[name])
	}
	return cfg, nil
}

func prepare(root, configPath string) error {
	opts, err := readOptions(os.Stdin)
	if err != nil {
		return err
	}
	cfg, err := opts.launch(os.Getenv("CODESPACE_WEB_IDE_ADDRESS"), filepath.Join(root, "lib/adapter"))
	if err != nil {
		return err
	}
	if len(cfg.Application) > 0 {
		if _, err := exec.LookPath(cfg.Application[0]); err != nil {
			return fmt.Errorf("find Selkies application: %w", err)
		}
		fmt.Printf("[selkies] Preparing application %q\n", cfg.Application[0])
	} else {
		fmt.Printf("[selkies] Preparing desktop %q\n", opts.Session)
	}
	check := exec.Command(filepath.Join(root, "program/AppRun"), "--version")
	check.Stdout, check.Stderr = os.Stdout, os.Stderr
	if err := check.Run(); err != nil {
		return fmt.Errorf("check Selkies installation: %w", err)
	}
	file, err := os.CreateTemp(filepath.Dir(configPath), ".config-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if err := errors.Join(json.NewEncoder(file).Encode(cfg), file.Close()); err != nil {
		return err
	}
	return os.Rename(file.Name(), configPath)
}

func run(mode string) error {
	root, data := os.Getenv("CODESPACE_WEB_IDE_PROGRAM_DIR"), os.Getenv("CODESPACE_WEB_IDE_DATA_DIR")
	if root == "" || data == "" {
		return fmt.Errorf("web IDE program and data directories are required")
	}
	configPath := filepath.Join(data, "config.json")
	if mode == "prepare" {
		return prepare(root, configPath)
	}
	content, err := os.ReadFile(configPath)
	if err != nil {
		return err
	}
	var cfg launchConfig
	if err := json.Unmarshal(content, &cfg); err != nil {
		return err
	}
	switch mode {
	case "serve":
		for name, value := range cfg.Environment {
			if err := os.Setenv(name, value); err != nil {
				return err
			}
		}
		appRun := filepath.Join(root, "program/AppRun")
		return syscall.Exec(appRun, append([]string{appRun}, cfg.Arguments...), os.Environ())
	case "app":
		// Selkies starts external sessions in HOME. Only change the application's working directory.
		if err := os.Chdir(os.Getenv("CODESPACE_WEB_IDE_WORKSPACE")); err != nil {
			return err
		}
		if len(cfg.Application) == 0 {
			return fmt.Errorf("no Selkies application configured")
		}
		path, err := exec.LookPath(cfg.Application[0])
		if err != nil {
			return err
		}
		return syscall.Exec(path, cfg.Application, os.Environ())
	default:
		return fmt.Errorf("unknown command %q", mode)
	}
}

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: adapter prepare|serve|app")
		os.Exit(1)
	}
	if err := run(os.Args[1]); err != nil {
		fmt.Fprintln(os.Stderr, "Selkies:", err)
		if os.Args[1] != "prepare" {
			_ = exec.Command("gitea-codespace-event", "webide.error", "Selkies: "+err.Error()).Run()
		}
		os.Exit(1)
	}
}
