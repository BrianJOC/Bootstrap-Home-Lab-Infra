// internal/tui/sshkey_test.go
package tui

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
)

// An empty wizard probes ~/.ssh. Never load the operator's private keys in tests.
func TestMain(m *testing.M) {
	home, err := os.MkdirTemp("", "tui-home-")
	if err != nil {
		panic(err)
	}
	defer os.RemoveAll(home)
	if err := os.Setenv("HOME", home); err != nil {
		panic(err)
	}
	m.Run()
}

func testKeyPEM(t *testing.T) []byte {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return privateKeyPEM(t, key)
}

func privateKeyPEM(t *testing.T, key any) []byte {
	t.Helper()
	block, err := ssh.MarshalPrivateKey(key, "")
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(block)
}

func TestDetectSSHKey_Ed25519Found(t *testing.T) {
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "id_ed25519")
	if err := os.WriteFile(keyPath, testKeyPEM(t), 0600); err != nil {
		t.Fatal(err)
	}
	if got := detectSSHKey(dir); got != keyPath {
		t.Errorf("detectSSHKey = %q, want %q", got, keyPath)
	}
}

func TestDetectSSHKey_RsaFallback(t *testing.T) {
	dir := t.TempDir()
	rsaPath := filepath.Join(dir, "id_rsa")
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rsaPath, privateKeyPEM(t, key), 0600); err != nil {
		t.Fatal(err)
	}
	if got := detectSSHKey(dir); got != rsaPath {
		t.Errorf("detectSSHKey = %q, want %q", got, rsaPath)
	}
	if err := os.WriteFile(filepath.Join(dir, "id_ed25519"), []byte("corrupt"), 0600); err != nil {
		t.Fatal(err)
	}
	if got := detectSSHKey(dir); got != rsaPath {
		t.Error("a corrupt candidate hid a usable fallback")
	}
}

func TestDetectSSHKeyRejectsInvalidAndOversized(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "id_ed25519")
	if err := os.WriteFile(path, []byte("corrupt"), 0600); err != nil {
		t.Fatal(err)
	}
	if detectSSHKey(dir) != "" {
		t.Error("suggested invalid key")
	}
	if err := os.WriteFile(path, testKeyPEM(t), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, (64<<10)+1); err != nil {
		t.Fatal(err)
	}
	if detectSSHKey(dir) != "" {
		t.Error("suggested oversized file with valid prefix")
	}
}

func TestKeyRecheckedOnSubmissionAndEdit(t *testing.T) {
	rc := completePreload(t)
	m := newWizardModel(InitialModePreamble, rc, nil)
	m.setSize(120, 32)
	before := m.view()
	if err := os.WriteFile(rc.SSHKeyPath, []byte("corrupt"), 0600); err != nil {
		t.Fatal(err)
	}
	if m.view() != before {
		t.Error("render re-read the key")
	}
	if _, cmd := m.update(typeKey("s")); cmd != nil || m.state != connection || m.fields[m.cursor].key != "ssh_key_path" {
		t.Fatal("submission accepted invalid private key")
	}
	editSetup(m, rc.SSHKeyPath)
	if !m.editing || !strings.Contains(m.errMsg, "private key") {
		t.Fatal("invalid key accepted on edit")
	}
	if err := os.WriteFile(rc.SSHKeyPath, testKeyPEM(t), 0600); err != nil {
		t.Fatal(err)
	}
	m.update(pressEnter())
	if m.editing || m.state != review {
		t.Fatal("key repair at same path ignored")
	}
}

func TestDetectSSHKey_NoneFound(t *testing.T) {
	dir := t.TempDir()
	if got := detectSSHKey(dir); got != "" {
		t.Errorf("detectSSHKey = %q, want empty", got)
	}
}
