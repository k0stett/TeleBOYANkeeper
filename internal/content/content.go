package content

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

type Repository struct {
	dir string
}

func New(dir string) *Repository {
	return &Repository{dir: filepath.Clean(dir)}
}

func (r *Repository) Dir() string { return r.dir }

func (r *Repository) Ensure() error {
	return os.MkdirAll(r.dir, 0o750)
}

// WritePNG durably places an already normalized PNG in the content directory.
// The deterministic name makes retries idempotent while remaining unique per
// channel message and image content.
func (r *Repository) WritePNG(messageID int64, pixelHash string, data []byte) (string, error) {
	if messageID <= 0 {
		return "", fmt.Errorf("invalid message ID %d", messageID)
	}
	if len(pixelHash) < 16 {
		return "", fmt.Errorf("invalid pixel hash")
	}
	if err := r.Ensure(); err != nil {
		return "", fmt.Errorf("create content directory: %w", err)
	}
	filename := fmt.Sprintf("%d-%s.png", messageID, pixelHash[:16])
	target := filepath.Join(r.dir, filename)

	temp, err := os.CreateTemp(r.dir, ".teleboyankeeper-*.tmp")
	if err != nil {
		return "", fmt.Errorf("create temporary image: %w", err)
	}
	tempName := temp.Name()
	defer os.Remove(tempName)
	if err := temp.Chmod(0o640); err != nil {
		_ = temp.Close()
		return "", fmt.Errorf("set image permissions: %w", err)
	}
	if _, err := temp.Write(data); err != nil {
		_ = temp.Close()
		return "", fmt.Errorf("write image: %w", err)
	}
	if err := temp.Sync(); err != nil {
		_ = temp.Close()
		return "", fmt.Errorf("sync image: %w", err)
	}
	if err := temp.Close(); err != nil {
		return "", fmt.Errorf("close image: %w", err)
	}
	if err := os.Rename(tempName, target); err != nil {
		return "", fmt.Errorf("publish image: %w", err)
	}
	return filename, nil
}

func (r *Repository) Read(filename string) ([]byte, error) {
	path, err := r.safePath(filename)
	if err != nil {
		return nil, err
	}
	return os.ReadFile(path)
}

// Remove deletes one managed image and treats an already absent file as an
// idempotent success.
func (r *Repository) Remove(filename string) error {
	path, err := r.safePath(filename)
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func (r *Repository) CheckWritable() error {
	if err := r.Ensure(); err != nil {
		return err
	}
	f, err := os.CreateTemp(r.dir, ".health-*.tmp")
	if err != nil {
		return err
	}
	name := f.Name()
	if err := f.Close(); err != nil {
		_ = os.Remove(name)
		return err
	}
	return os.Remove(name)
}

func (r *Repository) CheckReadable() error {
	info, err := os.Stat(r.dir)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("content path is not a directory")
	}
	dir, err := os.Open(r.dir)
	if err != nil {
		return err
	}
	defer dir.Close()
	// Read at most one directory entry. os.ReadDir would allocate a name and
	// FileInfo for the complete archive on every healthcheck.
	_, err = dir.Readdirnames(1)
	if err != nil && err != io.EOF {
		return err
	}
	return nil
}

func (r *Repository) safePath(filename string) (string, error) {
	if filename == "" || filepath.Base(filename) != filename || strings.Contains(filename, "..") {
		return "", fmt.Errorf("unsafe content filename %q", filename)
	}
	return filepath.Join(r.dir, filename), nil
}
