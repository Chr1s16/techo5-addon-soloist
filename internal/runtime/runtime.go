// Package runtime manages the bundled armhf glibc runtime and the Soloist binary.
package runtime

import (
	"bytes"
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const DefaultSoloistURL = "https://soloist-builds.spotifycdn.com/soloist_release_arm32.tar.gz"

// Paths holds the resolved runtime locations.
//
// The glibc runtime lives in the state folder, which is on flash and executable.
// TECHO5 mounts the scratch folder noexec, so the loader and its libraries cannot
// run from TECHO5_ADDON_TMP. The Soloist binary itself is kept in a memfd (RAM)
// and passed to the loader as /proc/self/fd/<n>; SoloistArchive is the compressed
// copy kept in state so a restart works when the CDN is unreachable.
type Paths struct {
	Loader   string // <state>/rt/lib/ld-linux-armhf.so.3
	LibDir   string // <state>/rt/lib
	Shim     string // <state>/rt/lib/libpulse.so.0
	Soloist  string // unused path kept for callers that name the binary; execution uses the memfd
	Archive  string // <state>/soloist_arm32.tar.gz
	DataDir  string // <state>/data
	CacheDir string // <tmp>/cache
	ShimSock string // <tmp>/shim.sock
}

// ExtractGlibc unpacks glibc-armhf.tar.gz into destDir (typically TECHO5_ADDON_TMP/rt).
func ExtractGlibc(archivePath, destDir string) error {
	f, err := os.Open(archivePath)
	if err != nil {
		return fmt.Errorf("open glibc runtime %s: %w", archivePath, err)
	}
	defer f.Close()

	gz, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("gzip reader %s: %w", archivePath, err)
	}
	defer gz.Close()

	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return err
	}
	cleanDest := filepath.Clean(destDir) + string(os.PathSeparator)

	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("read glibc tar: %w", err)
		}
		name := filepath.Clean(strings.TrimPrefix(hdr.Name, "./"))
		if name == "." || name == "" {
			continue
		}
		target := filepath.Join(destDir, name)
		if !strings.HasPrefix(target, cleanDest) {
			return fmt.Errorf("unsafe tar path: %s", hdr.Name)
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			mode := os.FileMode(hdr.Mode) & 0o777
			if mode == 0 {
				mode = 0o755
			}
			out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
			if err != nil {
				return err
			}
			if _, err := io.Copy(out, tr); err != nil {
				out.Close()
				return err
			}
			if err := out.Close(); err != nil {
				return err
			}
		case tar.TypeSymlink:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			_ = os.Remove(target)
			if err := os.Symlink(hdr.Linkname, target); err != nil {
				return err
			}
		}
	}
	return nil
}

// DownloadSoloist fetches the arm32 Soloist release tarball over HTTPS and atomically extracts
// the ELF ARM "soloist" binary to destPath.
func DownloadSoloist(ctx context.Context, rawURL, destPath string) (string, error) {
	if rawURL == "" {
		rawURL = DefaultSoloistURL
	}
	if !strings.HasPrefix(rawURL, "https://") && !strings.HasPrefix(rawURL, "http://") {
		return "", fmt.Errorf("invalid Soloist download URL scheme")
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "techo5-addon-soloist/0.1")

	client := &http.Client{Timeout: 5 * time.Minute}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("download soloist: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("download soloist: HTTP %d", resp.StatusCode)
	}

	gz, err := gzip.NewReader(resp.Body)
	if err != nil {
		return "", fmt.Errorf("soloist archive not gzip: %w", err)
	}
	defer gz.Close()

	if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
		return "", err
	}

	tmpPath := destPath + ".tmp"
	tr := tar.NewReader(gz)
	found := false
	var hashHex string

	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			_ = os.Remove(tmpPath)
			return "", fmt.Errorf("read soloist tar: %w", err)
		}
		base := filepath.Base(hdr.Name)
		if hdr.Typeflag != tar.TypeReg || base != "soloist" {
			continue
		}

		// Verify ELF 32-bit little-endian ARM header (0x7f 'E' 'L' 'F', class=1, data=1, machine=0x28).
		var elfHdr [20]byte
		if _, err := io.ReadFull(tr, elfHdr[:]); err != nil {
			return "", fmt.Errorf("soloist binary too short: %w", err)
		}
		if elfHdr[0] != 0x7f || elfHdr[1] != 'E' || elfHdr[2] != 'L' || elfHdr[3] != 'F' ||
			elfHdr[4] != 1 || elfHdr[5] != 1 || elfHdr[18] != 0x28 || elfHdr[19] != 0x00 {
			return "", fmt.Errorf("archive soloist is not a 32-bit ARM ELF binary")
		}

		out, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
		if err != nil {
			return "", err
		}
		h := sha256.New()
		mw := io.MultiWriter(out, h)
		if _, err := mw.Write(elfHdr[:]); err != nil {
			out.Close()
			_ = os.Remove(tmpPath)
			return "", err
		}
		if _, err := io.Copy(mw, tr); err != nil {
			out.Close()
			_ = os.Remove(tmpPath)
			return "", err
		}
		if err := out.Close(); err != nil {
			_ = os.Remove(tmpPath)
			return "", err
		}
		hashHex = hex.EncodeToString(h.Sum(nil))[:16]
		found = true
		break
	}

	if !found {
		_ = os.Remove(tmpPath)
		return "", fmt.Errorf("archive did not contain a soloist binary")
	}
	if err := os.Rename(tmpPath, destPath); err != nil {
		_ = os.Remove(tmpPath)
		return "", err
	}
	return hashHex, nil
}

// FetchArchive downloads the Soloist release tarball (still compressed) to destPath.
// The compressed archive is about 12.7 MB, against about 28 MB for the unpacked binary.
func FetchArchive(ctx context.Context, rawURL, destPath string) error {
	if rawURL == "" {
		rawURL = DefaultSoloistURL
	}
	if !strings.HasPrefix(rawURL, "https://") && !strings.HasPrefix(rawURL, "http://") {
		return fmt.Errorf("invalid Soloist download URL scheme")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "techo5-addon-soloist/0.1")
	client := &http.Client{Timeout: 5 * time.Minute}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("download soloist: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("download soloist: HTTP %d", resp.StatusCode)
	}
	if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
		return err
	}
	tmp := destPath + ".tmp"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	// A release tarball is around 13 MB; refuse anything far larger.
	n, err := io.Copy(out, io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		out.Close()
		os.Remove(tmp)
		return fmt.Errorf("download soloist: %w", err)
	}
	if err := out.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if n < 1024 {
		os.Remove(tmp)
		return fmt.Errorf("download soloist: archive too small (%d bytes)", n)
	}
	if err := os.Rename(tmp, destPath); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

// LoadArchive unpacks the soloist binary from a compressed release tarball into a memfd.
// The returned file is positioned at the start and is executable through /proc/self/fd.
func LoadArchive(archivePath string) (*os.File, string, error) {
	f, err := os.Open(archivePath)
	if err != nil {
		return nil, "", err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return nil, "", fmt.Errorf("soloist archive not gzip: %w", err)
	}
	defer gz.Close()
	return loadTar(tar.NewReader(gz))
}

func loadTar(tr *tar.Reader) (*os.File, string, error) {
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, "", fmt.Errorf("read soloist tar: %w", err)
		}
		if hdr.Typeflag != tar.TypeReg || filepath.Base(hdr.Name) != "soloist" {
			continue
		}
		var elfHdr [20]byte
		if _, err := io.ReadFull(tr, elfHdr[:]); err != nil {
			return nil, "", fmt.Errorf("soloist binary too short: %w", err)
		}
		if elfHdr[0] != 0x7f || elfHdr[1] != 'E' || elfHdr[2] != 'L' || elfHdr[3] != 'F' ||
			elfHdr[4] != 1 || elfHdr[5] != 1 || elfHdr[18] != 0x28 || elfHdr[19] != 0x00 {
			return nil, "", fmt.Errorf("archive soloist is not a 32-bit ARM ELF binary")
		}
		mf, err := Memfd("soloist")
		if err != nil {
			return nil, "", err
		}
		h := sha256.New()
		mw := io.MultiWriter(mf, h)
		if _, err := mw.Write(elfHdr[:]); err != nil {
			mf.Close()
			return nil, "", err
		}
		if _, err := io.Copy(mw, tr); err != nil {
			mf.Close()
			return nil, "", err
		}
		if _, err := mf.Seek(0, io.SeekStart); err != nil {
			mf.Close()
			return nil, "", err
		}
		return mf, hex.EncodeToString(h.Sum(nil))[:16], nil
	}
	return nil, "", fmt.Errorf("archive did not contain a soloist binary")
}

// FreeMB reports free space on the filesystem holding path, in MiB.
func FreeMB(path string) int64 {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return -1
	}
	return int64(st.Bavail) * int64(st.Bsize) >> 20
}

// EnsureGlibc unpacks the glibc archive into destDir unless destDir already holds
// the same archive (compared by SHA-256 stamp). Extraction goes to a sibling
// directory and is renamed into place, so a power loss does not leave a half tree
// that looks complete.
func EnsureGlibc(archivePath, destDir string) error {
	sum, err := fileSHA256(archivePath)
	if err != nil {
		return err
	}
	stamp := destDir + ".sha256"
	if b, err := os.ReadFile(stamp); err == nil && strings.TrimSpace(string(b)) == sum {
		if _, err := os.Stat(filepath.Join(destDir, "lib", "ld-linux-armhf.so.3")); err == nil {
			return nil
		}
	}
	tmp := destDir + ".new"
	_ = os.RemoveAll(tmp)
	if err := ExtractGlibc(archivePath, tmp); err != nil {
		_ = os.RemoveAll(tmp)
		return err
	}
	_ = os.RemoveAll(destDir)
	if err := os.Rename(tmp, destDir); err != nil {
		_ = os.RemoveAll(tmp)
		return err
	}
	return os.WriteFile(stamp, []byte(sum+"\n"), 0o644)
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// FetchArchiveBytes downloads the compressed Soloist release tarball into memory.
// The scratch folder is kept small, so the download is not staged there.
func FetchArchiveBytes(ctx context.Context, rawURL string) ([]byte, error) {
	if rawURL == "" {
		rawURL = DefaultSoloistURL
	}
	if !strings.HasPrefix(rawURL, "https://") && !strings.HasPrefix(rawURL, "http://") {
		return nil, fmt.Errorf("invalid Soloist download URL scheme")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "techo5-addon-soloist/0.1")
	client := &http.Client{Timeout: 5 * time.Minute}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("download soloist: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("download soloist: HTTP %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return nil, fmt.Errorf("download soloist: %w", err)
	}
	if len(b) < 1024 {
		return nil, fmt.Errorf("download soloist: archive too small (%d bytes)", len(b))
	}
	return b, nil
}

// LoadArchiveBytes unpacks the soloist binary from compressed tarball bytes into a memfd.
func LoadArchiveBytes(b []byte) (*os.File, string, error) {
	gz, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		return nil, "", fmt.Errorf("soloist archive not gzip: %w", err)
	}
	defer gz.Close()
	return loadTar(tar.NewReader(gz))
}
