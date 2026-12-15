// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package main

import (
	"slices"
	"strings"
	"testing"
)

func TestRepositoryOverrides(t *testing.T) {
	opts, err := readOptions(strings.NewReader(`{
		"protocolVersion":1, "initialize":false,
		"templateOptions":{"session":"xfce","settings":{"video_bitrate":8000,"audio-enabled":true,"framerate":"30,8-60"}},
		"repositoryOptions":{"session":["idea",".","a b","$HOME",""],"settings":{"video-bitrate":4000,"audio-enabled":false}}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := opts.launch("127.0.0.1:13337", "/provider/lib/adapter")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(cfg.Application, []string{"idea", ".", "a b", "$HOME", ""}) {
		t.Fatalf("application arguments: %q", cfg.Application)
	}
	for _, arg := range []string{"--session=/provider/lib/adapter app", "--wm=true", "--desktop=false", "--video-bitrate=4000", "--audio-enabled=false", "--framerate=30,8-60"} {
		if !slices.Contains(cfg.Arguments, arg) {
			t.Errorf("missing %q in %q", arg, cfg.Arguments)
		}
	}
}

func TestDesktopSession(t *testing.T) {
	for _, tt := range []struct {
		options string
		want    []string
	}{
		{`{}`, []string{"--desktop=true"}},
		{`{"session":"xfce"}`, []string{"--session=xfce", "--desktop=false", "--wm=false"}},
	} {
		opts, err := readOptions(strings.NewReader(`{"protocolVersion":1,"templateOptions":` + tt.options + `}`))
		if err != nil {
			t.Fatal(err)
		}
		cfg, err := opts.launch("127.0.0.1:54321", "/provider/lib/adapter")
		if err != nil {
			t.Fatal(err)
		}
		for _, arg := range append(tt.want, "--addr=127.0.0.1", "--port=54321", "--enable-basic-auth=false", "--enable-https=false", "--mode=websockets", "--quarantine-xdg=off") {
			if !slices.Contains(cfg.Arguments, arg) {
				t.Errorf("missing %q in %q", arg, cfg.Arguments)
			}
		}
	}
}
