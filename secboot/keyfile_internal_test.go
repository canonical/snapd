//go:build !nosecboot

package secboot

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestHasOldSealedKeyPrefixEmptyFileHasContext(t *testing.T) {
	// A present-but-empty sealed key file (e.g. one cleared by accident)
	// must produce an error identifying the file rather than a bare io.EOF.
	keyfile := filepath.Join(t.TempDir(), "ubuntu-data.recovery.sealed-key")
	if err := os.WriteFile(keyfile, nil, 0644); err != nil {
		t.Fatal(err)
	}

	_, err := hasOldSealedKeyPrefix(keyfile)
	if err == nil {
		t.Fatal("expected an error when reading an empty key file")
	}
	msg := err.Error()
	if !strings.Contains(msg, "cannot read key prefix from") ||
		!strings.Contains(msg, "ubuntu-data.recovery.sealed-key") ||
		!strings.Contains(msg, "EOF") {
		t.Fatalf("error lacks context for the key file read: %v", err)
	}
}
