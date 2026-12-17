package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestOAuthOriginAndCredentialNamespace(t *testing.T) {
	const config = "control-portal:\n  password: secret\nserver:\n  public-url: \"\u0024{IGNORED}\"\n"
	parse := func(origin string) (Config, error) {
		return Parse([]byte(config+"mcp-oauth:\n  origin: \""+origin+"\"\n"), os.LookupEnv)
	}
	for _, origin := range []string{"", "https://example.org", "https://a.example.org:8443", "https://127.0.0.1:8080", "https://[::1]"} {
		if c, err := parse(origin); err != nil || c.MCPOAuth.Origin != origin {
			t.Fatal("valid origin rejected", origin, err)
		}
	}
	for _, origin := range []string{"http://localhost", "https://", "https://EXAMPLE.org", "https://x:443", "https://x:0009", "https://x:65536", "https://x:", "https://x/", "https://x/path", "https://x?", "https://x#", "https://bad@host", "https://a..b", "https://-bad.example", "https://example.org.", "https://127.1", "https://[::1%25zone]"} {
		if _, err := parse(origin); err == nil {
			t.Fatal("invalid origin accepted", origin)
		}
	}
	path := filepath.Join(t.TempDir(), "config.yaml")
	key := "ma_" + strings.Repeat("A", 43)
	raw := []byte(config + "client-keys:\n  legacy: " + key + "\n")
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	c, err := Parse(raw, os.LookupEnv)
	if err != nil {
		t.Fatal(err)
	}
	keys := NewClientKeyFile(path, os.LookupEnv, c)
	if err := keys.Refresh(); err != nil {
		t.Fatal(err)
	}
	for _, prefix := range []string{"ma_", "mr_", "mc_", "mx_", "mb_", "ms_"} {
		if err := keys.Create(t.Context(), "new", Secret(prefix+strings.Repeat("B", 42)+"A")); err == nil {
			t.Fatal("reserved credential accepted")
		}
	}
	if err := os.WriteFile(path, []byte(config+"client-keys:\n  new: "+key+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := keys.Refresh(); err == nil || string(keys.Current().ClientKeys["legacy"]) != key {
		t.Fatal("role collision replaced a valid snapshot")
	}
}
