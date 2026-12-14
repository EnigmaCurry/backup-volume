package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestWriteTarballProgressSkipsMissingAndCountsRegularFiles(t *testing.T) {
	dir := t.TempDir()
	body := []byte("hello archive")
	keep := filepath.Join(dir, "keep.txt")
	if err := os.WriteFile(keep, body, 0644); err != nil {
		t.Fatal(err)
	}
	empty := filepath.Join(dir, "empty.txt")
	if err := os.WriteFile(empty, nil, 0644); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(dir, "gone.txt")
	sub := filepath.Join(dir, "subdir")
	if err := os.Mkdir(sub, 0755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink("keep.txt", link); err != nil {
		t.Fatal(err)
	}

	progress := newArchiveProgress(nil, 5)

	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	stderr := withStderr(t, func() {
		for _, p := range []string{missing, sub, link, empty, keep} {
			if err := writeTarball(p, tw, "", progress); err != nil {
				t.Fatalf("writeTarball(%s): %v", p, err)
			}
		}
	})

	if progress.filesDone != 2 {
		t.Fatalf("filesDone = %d, want 2 regular files", progress.filesDone)
	}
	if progress.bytesDone != int64(len(body)) {
		t.Fatalf("bytesDone = %d, want %d", progress.bytesDone, len(body))
	}
	if !strings.Contains(stderr, "gone.txt") || !strings.Contains(stderr, "was removed while archiving") {
		t.Fatalf("stderr = %q", stderr)
	}

	entries := archivedFiles(t, tw, &buf)
	if len(entries) != 4 {
		t.Fatalf("tar entries = %d, want directory, symlink, empty file, and keep.txt", len(entries))
	}
	var found bool
	for _, e := range entries {
		if strings.HasSuffix(e.name, "gone.txt") {
			t.Fatalf("skipped file was written to the archive: %s", e.name)
		}
		if strings.HasSuffix(e.name, "keep.txt") {
			found = true
			if e.size != int64(len(body)) || !bytes.Equal(e.body, body) {
				t.Fatalf("keep.txt = size %d body %q", e.size, e.body)
			}
		}
	}
	if !found {
		t.Fatal("keep.txt was not archived")
	}
}

func TestWriteTarballLogsProgressWhileReading(t *testing.T) {
	dir := t.TempDir()
	body := []byte("hello archive")
	path := filepath.Join(dir, "keep.txt")
	if err := os.WriteFile(path, body, 0644); err != nil {
		t.Fatal(err)
	}

	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	progress := newArchiveProgress(logger, 1)
	progress.lastLog = time.Now().Add(-archiveProgressInterval - time.Second)

	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	if err := writeTarball(path, tw, "", progress); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if progress.filesDone != 1 || progress.bytesDone != int64(len(body)) {
		t.Fatalf("files=%d bytes=%d", progress.filesDone, progress.bytesDone)
	}
	// Bytes are counted as they are read, before the file is marked done.
	if !strings.Contains(logs.String(), "Archive progress") || !strings.Contains(logs.String(), "files=0/1") {
		t.Fatalf("log = %q", logs.String())
	}
	if !strings.Contains(logs.String(), formatBytes(uint64(len(body)), false)) {
		t.Fatalf("log = %q, want byte count %s", logs.String(), formatBytes(uint64(len(body)), false))
	}
}

func TestWriteTarballOpenNotExistWritesNoHeader(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "vanished.txt")
	if err := os.WriteFile(path, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	withOpenArchiveFile(t, func(string) (*os.File, error) {
		return nil, os.ErrNotExist
	})

	progress := newArchiveProgress(nil, 1)
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	stderr := withStderr(t, func() {
		if err := writeTarball(path, tw, "", progress); err != nil {
			t.Fatal(err)
		}
	})
	if progress.filesDone != 0 || progress.bytesDone != 0 {
		t.Fatalf("skipped file counted as archived: files=%d bytes=%d", progress.filesDone, progress.bytesDone)
	}
	if !strings.Contains(stderr, "was removed while archiving") {
		t.Fatalf("stderr = %q", stderr)
	}
	if entries := archivedFiles(t, tw, &buf); len(entries) != 0 {
		t.Fatalf("open ENOENT left %d tar entries", len(entries))
	}
}

func TestWriteTarballOpenErrorStillFails(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "blocked.txt")
	if err := os.WriteFile(path, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	withOpenArchiveFile(t, func(string) (*os.File, error) {
		return nil, os.ErrPermission
	})

	progress := newArchiveProgress(nil, 1)
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	err := writeTarball(path, tw, "", progress)
	if err == nil {
		t.Fatal("expected open permission error to fail the archive")
	}
	if !errors.Is(err, os.ErrPermission) {
		t.Fatalf("error = %v, want permission", err)
	}
	if progress.filesDone != 0 || progress.bytesDone != 0 {
		t.Fatalf("failed file counted as archived: files=%d bytes=%d", progress.filesDone, progress.bytesDone)
	}
	if entries := archivedFiles(t, tw, &buf); len(entries) != 0 {
		t.Fatalf("failed open left %d tar entries", len(entries))
	}
}

func TestWriteTarballShrinkPadsWithoutCountingPadding(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "live.log")
	original := bytes.Repeat([]byte("a"), 100)
	if err := os.WriteFile(path, original, 0644); err != nil {
		t.Fatal(err)
	}
	withOpenArchiveFile(t, func(name string) (*os.File, error) {
		if err := os.Truncate(name, 40); err != nil {
			return nil, err
		}
		return os.Open(name)
	})

	progress := newArchiveProgress(nil, 1)
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	stderr := withStderr(t, func() {
		if err := writeTarball(path, tw, "", progress); err != nil {
			t.Fatal(err)
		}
	})
	if progress.filesDone != 1 {
		t.Fatalf("filesDone = %d, want 1", progress.filesDone)
	}
	if progress.bytesDone != 40 {
		t.Fatalf("bytesDone = %d, want 40 bytes read and not the zero padding", progress.bytesDone)
	}
	if !strings.Contains(stderr, "shrank by 60") {
		t.Fatalf("stderr = %q", stderr)
	}

	entries := archivedFiles(t, tw, &buf)
	if len(entries) != 1 {
		t.Fatalf("entries = %d", len(entries))
	}
	want := append(bytes.Repeat([]byte("a"), 40), make([]byte, 60)...)
	if entries[0].size != 100 || !bytes.Equal(entries[0].body, want) {
		t.Fatalf("archived size %d body %q", entries[0].size, entries[0].body)
	}
}

func TestWriteTarballGrowthDoesNotAbort(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "live.log")
	original := []byte("0123456789")
	if err := os.WriteFile(path, original, 0644); err != nil {
		t.Fatal(err)
	}
	withOpenArchiveFile(t, func(name string) (*os.File, error) {
		f, err := os.OpenFile(name, os.O_WRONLY|os.O_APPEND, 0)
		if err != nil {
			return nil, err
		}
		if _, err := f.Write([]byte("EXTRA")); err != nil {
			f.Close()
			return nil, err
		}
		if err := f.Close(); err != nil {
			return nil, err
		}
		return os.Open(name)
	})

	progress := newArchiveProgress(nil, 1)
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	stderr := withStderr(t, func() {
		if err := writeTarball(path, tw, "", progress); err != nil {
			t.Fatal(err)
		}
	})
	if stderr != "" {
		t.Fatalf("stderr = %q, want no warning for a file that grew", stderr)
	}
	if progress.filesDone != 1 || progress.bytesDone != int64(len(original)) {
		t.Fatalf("files=%d bytes=%d, want 1 file and %d bytes", progress.filesDone, progress.bytesDone, len(original))
	}
	entries := archivedFiles(t, tw, &buf)
	if len(entries) != 1 || entries[0].size != int64(len(original)) || !bytes.Equal(entries[0].body, original) {
		t.Fatalf("archived %+v", entries)
	}
}

func TestCreateArchiveSkipsMissingAndKeepsReadableArchive(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	if err := os.Mkdir(src, 0755); err != nil {
		t.Fatal(err)
	}
	body := []byte("payload")
	keep := filepath.Join(src, "keep.txt")
	if err := os.WriteFile(keep, body, 0644); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(src, "gone.txt")
	out := filepath.Join(dir, "backup.tar")
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	stderr := withStderr(t, func() {
		if err := createArchive([]string{missing, keep}, src, out, "none", 1, logger); err != nil {
			t.Fatal(err)
		}
	})
	if !strings.Contains(stderr, "was removed while archiving") {
		t.Fatalf("stderr = %q", stderr)
	}

	f, err := os.Open(out)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	tr := tar.NewReader(f)
	var got []byte
	var count int
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		count++
		if strings.HasSuffix(hdr.Name, "gone.txt") {
			t.Fatalf("skipped file was archived: %s", hdr.Name)
		}
		if strings.HasSuffix(hdr.Name, "keep.txt") {
			got, err = io.ReadAll(tr)
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	if count != 1 || !bytes.Equal(got, body) {
		t.Fatalf("count=%d body=%q", count, got)
	}
}

func TestCreateArchiveShrinkKeepsGzipReadable(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	if err := os.Mkdir(src, 0755); err != nil {
		t.Fatal(err)
	}
	original := bytes.Repeat([]byte("b"), 80)
	live := filepath.Join(src, "live.log")
	if err := os.WriteFile(live, original, 0644); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "backup.tar.gz")
	withOpenArchiveFile(t, func(name string) (*os.File, error) {
		if err := os.Truncate(name, 10); err != nil {
			return nil, err
		}
		return os.Open(name)
	})
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	stderr := withStderr(t, func() {
		if err := createArchive([]string{live}, src, out, "gz", 1, logger); err != nil {
			t.Fatal(err)
		}
	})
	if !strings.Contains(stderr, "shrank by 70") {
		t.Fatalf("stderr = %q", stderr)
	}

	f, err := os.Open(out)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatalf("gzip reader: %v", err)
	}
	defer gr.Close()
	tr := tar.NewReader(gr)
	hdr, err := tr.Next()
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(tr)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tr.Next(); !errors.Is(err, io.EOF) {
		t.Fatalf("expected a single entry, got %v", err)
	}
	want := append(bytes.Repeat([]byte("b"), 10), make([]byte, 70)...)
	if hdr.Size != 80 || !bytes.Equal(got, want) {
		t.Fatalf("size %d body %q", hdr.Size, got)
	}
}

func TestCreateArchiveOpenErrorAborts(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	if err := os.Mkdir(src, 0755); err != nil {
		t.Fatal(err)
	}
	keep := filepath.Join(src, "keep.txt")
	if err := os.WriteFile(keep, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "backup.tar")
	withOpenArchiveFile(t, func(string) (*os.File, error) {
		return nil, os.ErrPermission
	})
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	err := createArchive([]string{keep}, src, out, "none", 1, logger)
	if err == nil {
		t.Fatal("expected permission error to abort archive creation")
	}
	if !errors.Is(err, os.ErrPermission) {
		t.Fatalf("error = %v", err)
	}
}

func withOpenArchiveFile(t *testing.T, open func(string) (*os.File, error)) {
	t.Helper()
	prev := openArchiveFile
	openArchiveFile = open
	t.Cleanup(func() { openArchiveFile = prev })
}

func withStderr(t *testing.T, fn func()) string {
	t.Helper()
	old := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = w
	defer func() { os.Stderr = old }()

	fn()

	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if _, err := io.Copy(&buf, r); err != nil {
		t.Fatal(err)
	}
	return buf.String()
}

type archivedFile struct {
	name string
	body []byte
	size int64
}

func archivedFiles(t *testing.T, tw *tar.Writer, buf *bytes.Buffer) []archivedFile {
	t.Helper()
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(buf)
	var out []archivedFile
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, archivedFile{name: hdr.Name, body: body, size: hdr.Size})
	}
}
