// Copyright 2024 - offen.software <hioffen@posteo.de>
// SPDX-License-Identifier: MPL-2.0

package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/enigmacurry/backup-volume/internal/errwrap"
	"github.com/otiai10/copy"
)

// createArchive creates a tar archive of the configured backup location and
// saves it to disk.
func (s *script) createArchive() error {
	backupSources := s.c.BackupSources

	if s.c.BackupFromSnapshot {
		s.logger.Warn(
			"Using BACKUP_FROM_SNAPSHOT has been deprecated and will be removed in the next major version.",
		)
		s.logger.Warn(
			"Please use `archive-pre` and `archive-post` commands to prepare your backup sources. Refer to the documentation for an upgrade guide.",
		)
		backupSources = filepath.Join("/tmp", s.c.BackupSources)
		// copy before compressing guard against a situation where backup folder's content are still growing.
		s.registerHook(hookLevelPlumbing, func(error) error {
			s.logger.Info(
				fmt.Sprintf("Removing snapshot `%s`.", backupSources),
			)
			if err := remove(backupSources); err != nil {
				return errwrap.Wrap(err, "error removing snapshot")
			}
			return nil
		})
		s.logger.Info(
			fmt.Sprintf("Copying `%s` to snapshot `%s`.", s.c.BackupSources, backupSources),
		)
		if err := copy.Copy(s.c.BackupSources, backupSources, copy.Options{
			PreserveTimes: true,
			PreserveOwner: true,
		}); err != nil {
			return errwrap.Wrap(err, "error creating snapshot")
		}
		s.logger.Info(
			fmt.Sprintf("Created snapshot of `%s` at `%s`.", s.c.BackupSources, backupSources),
		)
	}

	tarFile := s.file
	s.registerHook(hookLevelPlumbing, func(error) error {
		s.logger.Info(
			fmt.Sprintf("Removing tar file `%s`.", tarFile),
		)
		if err := remove(tarFile); err != nil {
			return errwrap.Wrap(err, "error removing tar file")
		}
		return nil
	})

	backupPath, err := filepath.Abs(stripTrailingSlashes(backupSources))
	if err != nil {
		return errwrap.Wrap(err, "error getting absolute path")
	}

	s.logger.Info(
		fmt.Sprintf("Collecting files to back up from `%s`.", backupPath),
	)

	var filesEligibleForBackup []string
	if err := filepath.WalkDir(backupPath, func(path string, di fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				// The entry was removed while the tree was being walked;
				// there is nothing to archive, so skip it.
				fmt.Fprintf(os.Stderr, "warning: %s was removed while archiving, skipping\n", path)
				return nil
			}
			return err
		}

		if s.c.BackupExcludeRegexp.Re != nil && s.c.BackupExcludeRegexp.Re.MatchString(path) {
			return nil
		}
		filesEligibleForBackup = append(filesEligibleForBackup, path)
		return nil
	}); err != nil {
		return errwrap.Wrap(err, "error walking filesystem tree")
	}

	s.logger.Info(
		fmt.Sprintf("Found %d files to archive.", len(filesEligibleForBackup)),
	)

	s.logger.Info(
		fmt.Sprintf(
			"Creating %s archive of %d files at `%s`.",
			s.c.BackupCompression.String(),
			len(filesEligibleForBackup),
			tarFile,
		),
	)

	if err := createArchive(filesEligibleForBackup, backupSources, tarFile, s.c.BackupCompression.String(), s.c.GzipParallelism.Int(), s.logger); err != nil {
		return errwrap.Wrap(err, "error compressing backup folder")
	}

	s.logger.Info(
		fmt.Sprintf("Created backup of `%s` at `%s`.", backupSources, tarFile),
	)
	return nil
}
