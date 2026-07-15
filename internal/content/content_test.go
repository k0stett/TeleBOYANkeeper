package content

import (
	"bytes"
	"testing"
)

func TestWriteAndRead(t *testing.T) {
	t.Parallel()
	repo := New(t.TempDir())
	want := []byte("png data")
	name, err := repo.WritePNG(123, "0123456789abcdef0123456789abcdef", want)
	if err != nil {
		t.Fatal(err)
	}
	got, err := repo.Read(name)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("read %q, want %q", got, want)
	}
}

func TestRejectsTraversal(t *testing.T) {
	t.Parallel()
	repo := New(t.TempDir())
	if _, err := repo.Read("../secret"); err == nil {
		t.Fatal("expected traversal error")
	}
}
