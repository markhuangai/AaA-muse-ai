package config

import (
	"context"
	"os"
	"strings"
	"syscall"
	"testing"
)

func TestOAuthOriginRaceWithKeyAndRestart(t *testing.T) {
	lookup := func(k string) (string, bool) { return "client-sentinel", k == "CLIENT" }
	path, first := keyFixture(t, strings.Replace(fixture, "client-sentinel", "${CLIENT} # retain me", 1), lookup)
	other := NewClientKeyFile(path, lookup, *first.Current())
	origins := []string{"https://broker.test:8443", "https://[::1]:9443"}
	writes := make(chan error, 2)
	key := make(chan error, 1)
	go func() { key <- first.Create(t.Context(), "other", "additional-client-key") }()
	for i, file := range []*ClientKeyFile{first, other} {
		go func() { writes <- file.SaveOAuthOrigin(t.Context(), origins[i]) }()
	}
	wins := 0
	for range 2 {
		if err := <-writes; err == nil {
			wins++
		} else if err.(*ClientKeyError).Cause != "origin_conflict" {
			t.Fatal(err)
		}
	}
	if err := <-key; err != nil || wins != 1 {
		t.Fatalf("wins=%d key error=%v", wins, err)
	}
	disk, err := Load(os.ReadFile, lookup, path)
	if err != nil || disk.MCPOAuth.Origin == "" || disk.ClientKeys["other"] != "additional-client-key" || disk.ClientKeys["local"] != "client-sentinel" {
		t.Fatal("lost concurrent write", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(raw), "${CLIENT} # retain me") || strings.Contains(string(raw), "client-sentinel") {
		t.Fatal("lost YAML reference/comment")
	}
	before, err := os.Stat(path)
	if err != nil || before.Mode().Perm() != 0600 {
		t.Fatal("unsafe permissions")
	}
	for _, file := range []*ClientKeyFile{first, other} {
		if err := file.Refresh(); err != nil || file.Current().MCPOAuth != disk.MCPOAuth {
			t.Fatal("sibling disagrees", err)
		}
		if err := file.SaveOAuthOrigin(t.Context(), disk.MCPOAuth.Origin); err != nil {
			t.Fatal(err)
		}
	}
	after, err := os.Stat(path)
	if err != nil || !os.SameFile(before, after) {
		t.Fatal("identical save rewrote document")
	}
	if err := os.WriteFile(path, []byte(fixture), 0600); err != nil {
		t.Fatal(err)
	}
	if err := first.Refresh(); err != nil || first.Current().MCPOAuth != disk.MCPOAuth {
		t.Fatal("live pin removed")
	}
	if err := first.SaveOAuthOrigin(t.Context(), disk.MCPOAuth.Origin); err == nil {
		t.Fatal("overwrote pending operator change")
	}
}

func TestOAuthOriginDurabilityAndReferences(t *testing.T) {
	const origin = "https://broker.test"
	for _, suffix := range []string{"mcp-oauth: null\n", "mcp-oauth: {}\n", "mcp-oauth:\n  origin: \"\"\n"} {
		path, file := keyFixture(t, fixture+suffix, absent)
		file.rename = func(string, string) error { return syscall.EROFS }
		if err := file.SaveOAuthOrigin(t.Context(), origin); err == nil || file.Current().MCPOAuth.Origin != "" {
			t.Fatal("failed rename enabled OAuth")
		}
		file.rename = os.Rename
		file.sync = func(*os.File) error { return syscall.EIO }
		for range 2 {
			err := file.SaveOAuthOrigin(t.Context(), origin)
			if failure, ok := err.(*ClientKeyError); !ok || failure.Code != "client_key_save_uncertain" || failure.Stage != "sync_directory" || file.Current().MCPOAuth.Origin != origin {
				t.Fatal("wrong durability report", err)
			}
		}
		file.sync = (*os.File).Sync
		if err := file.SaveOAuthOrigin(t.Context(), origin); err != nil {
			t.Fatal(err)
		}
		if disk, err := Load(os.ReadFile, absent, path); err != nil || disk.MCPOAuth.Origin != origin {
			t.Fatal("restart failed", err)
		}
	}
	raw := fixture + "mcp-oauth:\n  origin: ${PUBLIC_HOST}\n"
	valid := true
	path, file := keyFixture(t, raw, func(string) (string, bool) { return origin, valid })
	if err := file.SaveOAuthOrigin(t.Context(), origin); err != nil {
		t.Fatal(err)
	}
	valid = false
	if err := file.SaveOAuthOrigin(t.Context(), origin); err == nil {
		t.Fatal("missing reference ignored")
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != raw {
		t.Fatal("overwrote reference")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := file.SaveOAuthOrigin(ctx, origin); err == nil {
		t.Fatal("canceled save succeeded")
	}
	if err := file.SaveOAuthOrigin(t.Context(), "http://broker.test"); err == nil {
		t.Fatal("accepted insecure origin")
	}
}
