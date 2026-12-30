package runtime

import (
	"io"
	"os"
	"testing"
)

func TestLoadArchive(t *testing.T) {
	path := "/workspace/soloist-probe/soloist_arm32.tar.gz"
	if _, err := os.Stat(path); err != nil {
		t.Skip(err)
	}
	f, hash, err := LoadArchive(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	b, err := io.ReadAll(f)
	if err != nil {
		t.Fatal(err)
	}
	if len(b) < 20<<20 {
		t.Fatalf("binary too small: %d", len(b))
	}
	if hash == "" {
		t.Fatal("empty hash")
	}
	t.Logf("loaded %d bytes sha %s", len(b), hash)
}
