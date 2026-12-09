package config

import (
	"strings"
	"testing"
)

func TestDockerRemotePaths(t *testing.T) {
	mapping := `{identity_file: /daemon/identity, known_hosts_file: /daemon/known, passphrase_file: /daemon/pass, keys_dir: /daemon/keys, security_dir: /daemon/security, cache_dir: /daemon/cache, uid: 123, gid: 456}`
	document := func(location string) string {
		return "version: 1\nrepositories:\n  backup: {location: " + location + ", docker_remote: " + mapping + "}\nworkflows: {}\n"
	}
	cfg, err := loadText(t, document(`"user@host:repo"`))
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Repositories["backup"].DockerRemote; got == nil || got.IdentityFile != "/daemon/identity" || got.UID != 123 || got.GID != 456 {
		t.Fatalf("mapping = %+v", got)
	}
	if _, err := loadText(t, document("./repo")); err == nil || !strings.Contains(err.Error(), "SSH") {
		t.Fatalf("local repository mapping: %v", err)
	}
}
