package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestBaseDomain(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config")
	for input, want := range map[string]string{
		"":                             "nook.invalid",
		"BASE_DOMAIN=":                 "nook.invalid",
		"BASE_DOMAIN=apps.example.org": "apps.example.org",
	} {
		if err := os.WriteFile(path, []byte(input+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if got := load(path).BaseDomain; got != want {
			t.Errorf("%q gave domain %q, want %q", input, got, want)
		}
	}
}
