// Copyright 2022 - offen.software <hioffen@posteo.de>
// SPDX-License-Identifier: MPL-2.0

// Portions of this file are taken from package `targz`, Copyright (c) 2014 Fredrik Wallgren
// Licensed under the MIT License: https://github.com/walle/targz/blob/57fe4206da5abf7dd3901b4af3891ec2f08c7b08/LICENSE

package main

import (
	"archive/tar"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/enigmacurry/backup-volume/internal/errwrap"
	"github.com/klauspost/compress/zstd"
	"github.com/klauspost/pgzip"
)

// archiveProgress logs periodic progress while files are written to the
// archive, so a long-running compression does not look like it is hung.
type archiveProgress struct {
	logger     *slog.Logger
	totalFiles int
	filesDone  int
	bytesDone  int64
	lastLog    time.Time
}

const archiveProgressInterval = 10 * time.Second

func newArchiveProgress(logger *slog.Logger, totalFiles int) *archiveProgress {
	return &archiveProgress{
		logger:     logger,
		totalFiles: totalFiles,
		lastLog:    time.Now(),
	}
}

func (p *archiveProgress) addBytes(n int) {
	p.bytesDone += int64(n)
	p.maybeLog()
}

func (p *archiveProgress) fileDone() {
	p.filesDone++
	p.maybeLog()
}

func (p *archiveProgress) maybeLog() {
	if p.logger == nil || time.Since(p.lastLog) < archiveProgressInterval {
		return
	}
	p.lastLog = time.Now()
	p.logger.Info(
		"Archive progress",
		"files", fmt.Sprintf("%d/%d", p.filesDone, p.totalFiles),
		"bytes", formatBytes(uint64(p.bytesDone), false),
	)
}

type progressReader struct {
	reader   io.Reader
	progress *archiveProgress
}

func (r *progressReader) Read(b []byte) (int, error) {
	n, err := r.reader.Read(b)
	r.progress.addBytes(n)
	return n, err
}

func createArchive(files []string, inputFilePath, outputFilePath string, compression string, compressionConcurrency int, logger *slog.Logger) error {
	_, outputFilePath, err := makeAbsolute(stripTrailingSlashes(inputFilePath), outputFilePath)
	if err != nil {
		return errwrap.Wrap(err, "error transposing given file paths")
	}
	if err := os.MkdirAll(filepath.Dir(outputFilePath), 0755); err != nil {
		return errwrap.Wrap(err, "error creating output file path")
	}

	if err := compress(files, outputFilePath, compression, compressionConcurrency, logger); err != nil {
		return errwrap.Wrap(err, "error creating archive")
	}

	return nil
}

func stripTrailingSlashes(path string) string {
	if len(path) > 0 && path[len(path)-1] == '/' {
		path = path[0 : len(path)-1]
	}

	return path
}

func makeAbsolute(inputFilePath, outputFilePath string) (string, string, error) {
	inputFilePath, err := filepath.Abs(inputFilePath)
	if err == nil {
		outputFilePath, err = filepath.Abs(outputFilePath)
	}

	return inputFilePath, outputFilePath, err
}

func compress(paths []string, outFilePath, algo string, concurrency int, logger *slog.Logger) error {
	file, err := os.Create(outFilePath)
	if err != nil {
		return errwrap.Wrap(err, "error creating out file")
	}

	prefix := path.Dir(outFilePath)
	compressWriter, err := getCompressionWriter(file, algo, concurrency)
	if err != nil {
		return errwrap.Wrap(err, "error getting compression writer")
	}
	tarWriter := tar.NewWriter(compressWriter)
	progress := newArchiveProgress(logger, len(paths))

	for _, p := range paths {
		if err := writeTarball(p, tarWriter, prefix, progress); err != nil {
			return errwrap.Wrap(err, fmt.Sprintf("error writing %s to archive", p))
		}
	}

	err = tarWriter.Close()
	if err != nil {
		return errwrap.Wrap(err, "error closing tar writer")
	}

	err = compressWriter.Close()
	if err != nil {
		return errwrap.Wrap(err, "error closing compression writer")
	}

	err = file.Close()
	if err != nil {
		return errwrap.Wrap(err, "error closing file")
	}

	return nil
}

func getCompressionWriter(file *os.File, algo string, concurrency int) (io.WriteCloser, error) {
	switch algo {
	case "none":
		return &passThroughWriteCloser{file}, nil
	case "gz":
		w, err := pgzip.NewWriterLevel(file, 5)
		if err != nil {
			return nil, errwrap.Wrap(err, "gzip error")
		}

		if concurrency == 0 {
			concurrency = runtime.GOMAXPROCS(0)
		}

		if err := w.SetConcurrency(1<<20, concurrency); err != nil {
			return nil, errwrap.Wrap(err, "error setting concurrency")
		}

		return w, nil
	case "zst":
		compressWriter, err := zstd.NewWriter(file)
		if err != nil {
			return nil, errwrap.Wrap(err, "zstd error")
		}
		return compressWriter, nil
	default:
		return nil, errwrap.Wrap(nil, fmt.Sprintf("unsupported compression algorithm: %s", algo))
	}
}

// openArchiveFile opens regular files while an archive is written.
// Tests replace it to simulate a file that disappears or changes size
// after its size has already been recorded in the tar header.
var openArchiveFile = os.Open

func writeTarball(path string, tarWriter *tar.Writer, prefix string, progress *archiveProgress) error {
	fileInfo, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			// The file was removed after the list of files to archive was
			// collected. Nothing has been written for it yet, so skip it.
			fmt.Fprintf(os.Stderr, "warning: %s was removed while archiving, skipping\n", path)
			return nil
		}
		return errwrap.Wrap(err, fmt.Sprintf("error getting file info for %s", path))
	}

	if fileInfo.Mode()&os.ModeSocket == os.ModeSocket {
		return nil
	}

	var link string
	if fileInfo.Mode()&os.ModeSymlink == os.ModeSymlink {
		var err error
		if link, err = os.Readlink(path); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				fmt.Fprintf(os.Stderr, "warning: %s was removed while archiving, skipping\n", path)
				return nil
			}
			return errwrap.Wrap(err, fmt.Sprintf("error resolving symlink %s", path))
		}
	}

	header, err := tar.FileInfoHeader(fileInfo, link)
	if err != nil {
		return errwrap.Wrap(err, "error getting file info header")
	}
	header.Name = strings.TrimPrefix(path, prefix)

	// Open regular files before writing their header, so that a file that
	// disappears in between can be skipped without leaving a half-written
	// entry in the tar stream.
	var file *os.File
	if fileInfo.Mode().IsRegular() {
		file, err = openArchiveFile(path)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				fmt.Fprintf(os.Stderr, "warning: %s was removed while archiving, skipping\n", path)
				return nil
			}
			return errwrap.Wrap(err, fmt.Sprintf("error opening %s", path))
		}
		defer file.Close()
	}

	if err := tarWriter.WriteHeader(header); err != nil {
		return errwrap.Wrap(err, "error writing file info header")
	}

	if file == nil {
		return nil
	}

	// A file can change size while it is being archived (e.g. a live
	// database being checkpointed). Copy exactly the size that was recorded
	// in the header so that a shrinking or growing file does not abort the
	// whole archive: pad short reads with zeros, the same way GNU tar does.
	// The progress reader counts bytes actually read from the file, including
	// within a single large file. Zero padding is not data read from the source.
	written, err := io.CopyN(tarWriter, &progressReader{reader: file, progress: progress}, header.Size)
	if err != nil && !errors.Is(err, io.EOF) {
		return errwrap.Wrap(err, fmt.Sprintf("error copying %s to tar writer", path))
	}
	if written < header.Size {
		fmt.Fprintf(
			os.Stderr,
			"warning: %s shrank by %d byte(s) while being archived, padding with zeros\n",
			path,
			header.Size-written,
		)
		if _, err := io.CopyN(tarWriter, zeroReader{}, header.Size-written); err != nil {
			return errwrap.Wrap(err, fmt.Sprintf("error padding %s in tar writer", path))
		}
	}
	progress.fileDone()

	return nil
}

// zeroReader yields an infinite stream of zero bytes.
type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 0
	}
	return len(p), nil
}

type passThroughWriteCloser struct {
	target io.WriteCloser
}

func (p *passThroughWriteCloser) Write(b []byte) (int, error) {
	return p.target.Write(b)
}

func (p *passThroughWriteCloser) Close() error {
	return nil
}
