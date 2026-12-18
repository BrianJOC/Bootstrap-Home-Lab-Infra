// internal/tui/sshkey.go
package tui

import (
	"io"
	"os"
	"path/filepath"

	"golang.org/x/crypto/ssh"
)

// detectSSHKey returns the first private key the SSH client can parse.
func detectSSHKey(sshDir string) string {
	for _, name := range []string{"id_ed25519", "id_rsa", "id_ed25519_sk"} {
		p := filepath.Join(sshDir, name)
		if usableSSHKey(p) {
			return p
		}
	}
	return ""
}

func usableSSHKey(path string) bool {
	const maxKeySize = 64 << 10
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0444 == 0 {
		return false
	}
	if info.Size() == 0 || info.Size() > maxKeySize {
		return false
	}
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	data, err := io.ReadAll(io.LimitReader(file, maxKeySize+1))
	if file.Close() != nil || err != nil || len(data) > maxKeySize {
		return false
	}
	_, err = ssh.ParsePrivateKey(data)
	return err == nil
}
