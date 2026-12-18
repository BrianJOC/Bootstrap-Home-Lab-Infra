// internal/tui/sshkey.go
package tui

import (
	"os"
	"path/filepath"
)

// detectSSHKey returns the first found SSH private key in sshDir, checking
// id_ed25519, id_rsa, id_ed25519_sk in order. Returns "" if none found.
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
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 || info.Mode().Perm()&0444 == 0 {
		return false
	}
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	return file.Close() == nil
}
