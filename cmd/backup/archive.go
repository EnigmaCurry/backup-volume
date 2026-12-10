// Copyright 2022 - offen.software <hioffen@posteo.de>
// SPDX-License-Identifier: MPL-2.0

// Portions of this file are taken from package `targz`, Copyright (c) 2014 Fredrik Wallgren
// Licensed under the MIT License: https://github.com/walle/targz/blob/57fe4206da5abf7dd3901b4af3891ec2f08c7b08/LICENSE

package main

import (
	"archive/tar"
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

func writeTarball(path string, tarWriter *tar.Writer, prefix string, progress *archiveProgress) error {
	fileInfo, err := os.Lstat(path)
	if err != nil {
		return errwrap.Wrap(err, fmt.Sprintf("error getting file info for %s", path))
	}

	if fileInfo.Mode()&os.ModeSocket == os.ModeSocket {
		return nil
	}

	var link string
	if fileInfo.Mode()&os.ModeSymlink == os.ModeSymlink {
		var err error
		if link, err = os.Readlink(path); err != nil {
			return errwrap.Wrap(err, fmt.Sprintf("error resolving symlink %s", path))
		}
	}

	header, err := tar.FileInfoHeader(fileInfo, link)
	if err != nil {
		return errwrap.Wrap(err, "error getting file info header")
	}
	header.Name = strings.TrimPrefix(path, prefix)

	err = tarWriter.WriteHeader(header)
	if err != nil {
		return errwrap.Wrap(err, "error writing file info header")
	}

	if !fileInfo.Mode().IsRegular() {
		return nil
	}

	file, err := os.Open(path)
	if err != nil {
		return errwrap.Wrap(err, fmt.Sprintf("error opening %s", path))
	}
	defer file.Close()

	_, err = io.Copy(tarWriter, &progressReader{reader: file, progress: progress})
	if err != nil {
		return errwrap.Wrap(err, fmt.Sprintf("error copying %s to tar writer", path))
	}
	progress.fileDone()

	return nil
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
