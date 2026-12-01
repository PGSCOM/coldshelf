package main

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestServeLANOptions(t *testing.T) {
	t.Parallel()
	tokenPath := filepath.Join(t.TempDir(), "token")
	if err := run([]string{"token", "new", "--out", tokenPath}, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	refused := []struct {
		args []string
		want string
	}{
		{[]string{"--listen", "0.0.0.0:4877"}, "loopback"},
		{[]string{"--listen", "192.168.1.10:4877"}, "loopback"},
		{[]string{"--token-file", tokenPath}, "requires --lan"},
		{[]string{"--tls-self-signed"}, "requires --lan"},
		{[]string{"--lan", "--listen", "192.168.1.10:4877", "--tls-self-signed"}, "--token-file"},
		{[]string{"--lan", "--listen", "192.168.1.10:4877", "--token-file", tokenPath}, "TLS"},
		{[]string{"--lan", "--listen", "192.168.1.10:4877", "--token-file", tokenPath, "--tls-self-signed", "--tls-cert", "c.pem"}, "TLS"},
		{[]string{"--lan", "--listen", "192.168.1.10:4877", "--token-file", tokenPath, "--tls-cert", "c.pem"}, "together"},
		{[]string{"--lan", "--listen", "0.0.0.0:4877", "--token-file", tokenPath, "--tls-self-signed"}, "--allowed-host"},
		{[]string{"--lan", "--listen", ":4877", "--token-file", tokenPath, "--tls-self-signed"}, "--allowed-host"},
		{[]string{"--allowed-host", "https://nas.lan"}, "invalid host"},
	}
	for _, tt := range refused {
		_, err := parseServeOptions(tt.args, io.Discard)
		if err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%v: want error with %q, got %v", tt.args, tt.want, err)
		}
	}
	ok, err := parseServeOptions([]string{"--lan", "--listen", "0.0.0.0:4877", "--token-file", tokenPath, "--tls-self-signed", "--allowed-host", "nas.lan"}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	cfg, fingerprint, err := ok.lan.config("192.168.1.10:4877")
	if err != nil || cfg == nil || fingerprint == "" || cfg.AllowWrites || strings.Join(cfg.AllowedHosts, ",") != "nas.lan,192.168.1.10" {
		t.Fatalf("config: %+v %q %v", cfg, fingerprint, err)
	}
	if plain, _ := parseServeOptions(nil, io.Discard); plain.lan.enabled {
		t.Fatal("LAN mode must be off by default")
	}
}

func TestTokenNewNeverOverwrites(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(path, []byte("keep me\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"token", "new", "--out", path}, io.Discard, io.Discard); err == nil {
		t.Fatal("token new overwrote an existing file")
	}
	if data, _ := os.ReadFile(path); string(data) != "keep me\n" {
		t.Fatalf("existing file changed: %q", data)
	}
	if err := run([]string{"token", "new"}, io.Discard, io.Discard); err == nil {
		t.Fatal("token new without --out accepted")
	}
}
