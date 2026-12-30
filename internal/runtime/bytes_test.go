package runtime

import (
	"io"
	"os"
	"testing"
)

func TestLoadArchiveBytes(t *testing.T) {
	b, err := os.ReadFile("/workspace/soloist-probe/soloist_arm32.tar.gz")
	if err != nil {
		t.Skip(err)
	}
	f, _, err := LoadArchiveBytes(b)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	d, err := io.ReadAll(f)
	if err != nil {
		t.Fatal(err)
	}
	if len(d) != 28231980 {
		t.Fatalf("size %d", len(d))
	}
}
