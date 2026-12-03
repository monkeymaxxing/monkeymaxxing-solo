package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMMXVaultAutoDiscoversPassphraseViaEnvironment(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("MMX_VAULT_PASSWORD_FILE", "")

	repoDir := filepath.Join(home, "code", "larchmont_systems")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "mmx_project_settings.yml"), []byte("project_name: larchmont_systems\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	passphraseDir := filepath.Join(home, ".config", "mmx")
	if err := os.MkdirAll(passphraseDir, 0o700); err != nil {
		t.Fatal(err)
	}
	passphraseFile := filepath.Join(passphraseDir, "vault-passphrase-larchmont_systems")
	if err := os.WriteFile(passphraseFile, []byte("test-passphrase-not-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Put a stub mmx script on PATH that rejects any flag before the secrets
	// subcommand (matching real mmx) and checks MMX_VAULT_PASSWORD_FILE.
	binDir := t.TempDir()
	fakeMMX := filepath.Join(binDir, "mmx")
	script := `#!/bin/sh
set -eu
if [ "$1" != "secrets" ]; then
  echo "mmx: expected secrets, got $1" >&2
  exit 2
fi
if [ "$2" != "list-keys" ]; then
  echo "mmx: unknown secrets command \"$2\"" >&2
  exit 2
fi
if [ "${MMX_VAULT_PASSWORD_FILE:-}" = "" ]; then
  echo "mmx: MMX_VAULT_PASSWORD_FILE was not set" >&2
  exit 2
fi
printf '{"keys":["existing_key"]}\n'
`
	if err := os.WriteFile(fakeMMX, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))

	names, err := (mmxVault{repositoryDirectory: repoDir}).keyNames()
	if err != nil {
		t.Fatalf("keyNames() failed: %v", err)
	}
	if !names["existing_key"] {
		t.Fatalf("expected existing_key in %v", names)
	}
	if got := defaultVaultPassphraseFile(repoDir); got != passphraseFile {
		t.Fatalf("defaultVaultPassphraseFile = %q, want %q", got, passphraseFile)
	}
	if strings.Contains(passphraseFile, "\n") {
		t.Fatalf("unexpected newline in passphraseFile")
	}
}
