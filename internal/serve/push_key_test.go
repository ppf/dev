package serve

import (
	"bytes"
	"crypto/elliptic"
	"os"
	"path/filepath"
	"testing"
)

func TestPushKey(t *testing.T) {
	dir := t.TempDir()
	first, err := PushKey(dir)
	if err != nil {
		t.Fatal(err)
	}
	if first.Curve != elliptic.P256() {
		t.Error("the key isn't on P-256")
	}
	if st, err := os.Stat(filepath.Join(dir, pushKeyFile)); err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("%s: %v, %v, want mode 0600", pushKeyFile, st.Mode().Perm(), err)
	}
	second, err := PushKey(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !first.Equal(second) {
		t.Error("the second call made another key")
	}

	// A file that can't be read is never replaced: every subscribed device is tied to its key
	broken := filepath.Join(t.TempDir(), pushKeyFile)
	want := []byte(`{"key":"!!"}`)
	if err := os.WriteFile(broken, want, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := PushKey(filepath.Dir(broken)); err == nil {
		t.Error("a broken key file: no error")
	}
	if got, err := os.ReadFile(broken); err != nil || !bytes.Equal(got, want) {
		t.Errorf("the broken file is now %q, %v", got, err)
	}
}
