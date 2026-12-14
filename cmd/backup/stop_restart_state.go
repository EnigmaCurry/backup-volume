// Copyright 2026 - offen.software <hioffen@posteo.de>
// SPDX-License-Identifier: MPL-2.0

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/docker/docker/api/types"
	ctr "github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/swarm"
	"github.com/docker/docker/client"
	"github.com/docker/docker/errdefs"
	"github.com/enigmacurry/backup-volume/internal/errwrap"
	"github.com/gofrs/flock"
)

// stoppedEntry records a container or service that a backup run stopped (or
// scaled down), so that it can be restarted even if the run never finished.
type stoppedEntry struct {
	Kind      string    `json:"kind"` // "container" or "service"
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Replicas  uint64    `json:"replicas,omitempty"` // services only
	StoppedAt time.Time `json:"stoppedAt"`
}

// stopState persists the stopped-container record for one configuration in
// ${BACKUP_STATE_DIR}/stopped-<source>.json. Writes are atomic (tmp file,
// fsync, rename), so a crash leaves either the old or the new file, never a
// torn one. A run-scoped flock on stopped-<source>.lock tells reconciliation
// whether a live run owns the record; the lock is released automatically on
// process death, so a crash never leaves a stale lock.
type stopState struct {
	dir      string
	source   string
	logger   *slog.Logger
	mu       sync.Mutex
	fileLock *flock.Flock
}

func newStopState(c *Config, logger *slog.Logger) *stopState {
	source := c.source
	if source == "from environment" {
		source = "environment"
	}
	return &stopState{
		dir:    c.BackupStateDir,
		source: source,
		logger: logger,
	}
}

func (s *stopState) path() string {
	return filepath.Join(s.dir, fmt.Sprintf("stopped-%s.json", s.source))
}

func (s *stopState) lockPath() string {
	return filepath.Join(s.dir, fmt.Sprintf("stopped-%s.lock", s.source))
}

// acquire takes the run-scoped state lock, blocking until it is available.
// Runs are already serialized by the global lockfile, so the only other
// holder is a short-lived reconciliation at startup.
func (s *stopState) acquire() error {
	if err := os.MkdirAll(s.dir, 0700); err != nil {
		return errwrap.Wrap(err, "error creating state directory")
	}
	fileLock := flock.New(s.lockPath())
	if err := fileLock.Lock(); err != nil {
		return errwrap.Wrap(err, "error locking state file")
	}
	s.fileLock = fileLock
	return nil
}

// tryLock takes the state lock without blocking. ok is false when a live run
// owns the record, in which case the caller must not touch it.
func (s *stopState) tryLock() (unlock func(), ok bool, err error) {
	if err := os.MkdirAll(s.dir, 0700); err != nil {
		return func() {}, false, errwrap.Wrap(err, "error creating state directory")
	}
	fileLock := flock.New(s.lockPath())
	locked, err := fileLock.TryLock()
	if err != nil {
		return func() {}, false, errwrap.Wrap(err, "error locking state file")
	}
	if !locked {
		return func() {}, false, nil
	}
	return func() {
		if err := fileLock.Unlock(); err != nil {
			s.logger.Warn(fmt.Sprintf("Error releasing state lock: %v", err))
		}
	}, true, nil
}

func (s *stopState) release() {
	if s == nil || s.fileLock == nil {
		return
	}
	if err := s.fileLock.Unlock(); err != nil {
		s.logger.Warn(fmt.Sprintf("Error releasing state lock: %v", err))
	}
	s.fileLock = nil
}

// load reads the recorded entries. A missing file means nothing was stopped.
// An unreadable or corrupt file is moved aside for inspection and treated as
// empty: guessing what it contained could restart the wrong thing.
func (s *stopState) load() []stoppedEntry {
	data, err := os.ReadFile(s.path())
	if err != nil {
		if !os.IsNotExist(err) {
			s.logger.Warn(fmt.Sprintf("Error reading stopped-container state, moving it aside: %v", err))
			s.quarantine()
		}
		return nil
	}
	var entries []stoppedEntry
	if err := json.Unmarshal(data, &entries); err != nil {
		s.logger.Warn(fmt.Sprintf("Stopped-container state is corrupt, moving it aside: %v", err))
		s.quarantine()
		return nil
	}
	return entries
}

func (s *stopState) quarantine() {
	corrupt := s.path() + ".corrupt"
	if err := os.Rename(s.path(), corrupt); err != nil {
		s.logger.Warn(fmt.Sprintf("Error moving corrupt state file to %s: %v", corrupt, err))
	}
}

// save atomically replaces the record. An empty record removes the file.
func (s *stopState) save(entries []stoppedEntry) error {
	if len(entries) == 0 {
		if err := os.Remove(s.path()); err != nil && !os.IsNotExist(err) {
			return errwrap.Wrap(err, "error removing state file")
		}
		return nil
	}
	data, err := json.Marshal(entries)
	if err != nil {
		return errwrap.Wrap(err, "error marshaling stopped-container state")
	}
	tmp, err := os.CreateTemp(s.dir, ".stopped-*.tmp")
	if err != nil {
		return errwrap.Wrap(err, "error creating temporary state file")
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return errwrap.Wrap(err, "error writing temporary state file")
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return errwrap.Wrap(err, "error syncing temporary state file")
	}
	if err := tmp.Close(); err != nil {
		return errwrap.Wrap(err, "error closing temporary state file")
	}
	// os.CreateTemp uses mode 0600 already; be explicit about it anyway.
	if err := os.Chmod(tmp.Name(), 0600); err != nil {
		return errwrap.Wrap(err, "error setting state file permissions")
	}
	if err := os.Rename(tmp.Name(), s.path()); err != nil {
		return errwrap.Wrap(err, "error replacing state file")
	}
	if dir, err := os.Open(s.dir); err == nil {
		if syncErr := dir.Sync(); syncErr != nil {
			dir.Close()
			return errwrap.Wrap(syncErr, "error syncing state directory")
		}
		dir.Close()
	}
	return nil
}

// add records an entry before the corresponding container is stopped or
// service scaled down (write-ahead). Dying between "recorded" and "stopped"
// is harmless: reconciliation skips anything that is already running.
func (s *stopState) add(entry stoppedEntry) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	entries := s.load()
	kept := entries[:0]
	for _, e := range entries {
		if e.ID != entry.ID {
			kept = append(kept, e)
		}
	}
	return s.save(append(kept, entry))
}

// remove drops the entries with the given IDs after they have been restarted
// successfully. Entries that failed to restart stay on disk for the next
// reconciliation.
func (s *stopState) remove(ids ...string) error {
	if s == nil || len(ids) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	drop := map[string]bool{}
	for _, id := range ids {
		drop[id] = true
	}
	var kept []stoppedEntry
	for _, e := range s.load() {
		if !drop[e.ID] {
			kept = append(kept, e)
		}
	}
	return s.save(kept)
}

// reconcileClient is the subset of the Docker API needed to restart recorded
// containers and services. It exists so the decision logic can be unit tested.
type reconcileClient interface {
	ContainerInspect(context.Context, string) (types.ContainerJSON, error)
	ContainerStart(context.Context, string, ctr.StartOptions) error
	ServiceInspectWithRaw(context.Context, string, types.ServiceInspectOptions) (swarm.Service, []byte, error)
	ServiceUpdate(context.Context, string, swarm.Version, swarm.ServiceSpec, types.ServiceUpdateOptions) (swarm.ServiceUpdateResponse, error)
}

// reconcileStoppedState restarts containers and services that an interrupted
// backup run left stopped. It runs once at container start (and before a
// one-off run), never from the config-reload path: a reload must not bounce
// containers mid-run. It is always on and needs no configuration.
func reconcileStoppedState(c *Config, logger *slog.Logger) {
	state := newStopState(c, logger)
	if _, err := os.Stat(state.path()); os.IsNotExist(err) {
		return
	}
	unlock, ok, err := state.tryLock()
	if err != nil {
		logger.Warn(fmt.Sprintf("Error locking stopped-container state, skipping reconciliation: %v", err))
		return
	}
	if !ok {
		logger.Info("A backup run owns the stopped-container state, skipping reconciliation.")
		return
	}
	defer unlock()

	entries := state.load()
	if len(entries) == 0 {
		return
	}

	cli, err := newReconcileClient()
	if err != nil {
		logger.Error(fmt.Sprintf("Error creating Docker client, cannot restart containers left stopped by an interrupted backup: %v", err))
		return
	}
	defer cli.Close()

	remaining, restarted := reconcileEntries(cli, entries, logger)
	if len(remaining) > 0 {
		// No dependency ordering is attempted; retry leftovers once instead.
		time.Sleep(5 * time.Second)
		var retried int
		remaining, retried = reconcileEntries(cli, remaining, logger)
		restarted += retried
	}
	if err := state.save(remaining); err != nil {
		logger.Warn(fmt.Sprintf("Error updating stopped-container state: %v", err))
	}
	if restarted > 0 {
		logger.Info(fmt.Sprintf("Restarted %d container(s) left stopped by an interrupted backup.", restarted))
	}
}

// newReconcileClient creates a Docker client using the same detection as
// script.init: a mounted Docker socket or an explicit DOCKER_HOST.
func newReconcileClient() (*client.Client, error) {
	_, err := os.Stat("/var/run/docker.sock")
	_, dockerHostSet := os.LookupEnv("DOCKER_HOST")
	if os.IsNotExist(err) && !dockerHostSet {
		return nil, errwrap.Wrap(nil, "neither a Docker socket nor DOCKER_HOST is available")
	}
	cli, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		return nil, errwrap.Wrap(err, "failed to create docker client")
	}
	return cli, nil
}

// reconcileEntries applies the decision table to each entry and returns the
// entries that could not be resolved (kept for a retry) and the number of
// containers/services restarted.
func reconcileEntries(cli reconcileClient, entries []stoppedEntry, logger *slog.Logger) (remaining []stoppedEntry, restarted int) {
	for _, entry := range entries {
		switch entry.Kind {
		case "container":
			info, err := cli.ContainerInspect(context.Background(), entry.ID)
			if err != nil {
				if errdefs.IsNotFound(err) {
					logger.Warn(fmt.Sprintf("Container %s (%s) left stopped by an interrupted backup no longer exists, dropping its record.", entry.Name, entry.ID))
					continue
				}
				logger.Warn(fmt.Sprintf("Error inspecting container %s (%s), keeping its record: %v", entry.Name, entry.ID, err))
				remaining = append(remaining, entry)
				continue
			}
			if info.State != nil && info.State.Running {
				continue
			}
			if err := cli.ContainerStart(context.Background(), entry.ID, ctr.StartOptions{}); err != nil {
				logger.Warn(fmt.Sprintf("Error restarting container %s (%s), keeping its record: %v", entry.Name, entry.ID, err))
				remaining = append(remaining, entry)
				continue
			}
			restarted++
		case "service":
			service, _, err := cli.ServiceInspectWithRaw(context.Background(), entry.ID, types.ServiceInspectOptions{})
			if err != nil {
				if errdefs.IsNotFound(err) {
					logger.Warn(fmt.Sprintf("Service %s (%s) scaled down by an interrupted backup no longer exists, dropping its record.", entry.Name, entry.ID))
					continue
				}
				logger.Warn(fmt.Sprintf("Error inspecting service %s (%s), keeping its record: %v", entry.Name, entry.ID, err))
				remaining = append(remaining, entry)
				continue
			}
			if service.Spec.Mode.Replicated == nil {
				logger.Warn(fmt.Sprintf("Service %s (%s) is no longer in replicated mode, dropping its record.", entry.Name, entry.ID))
				continue
			}
			if service.Spec.Mode.Replicated.Replicas != nil && *service.Spec.Mode.Replicated.Replicas == entry.Replicas {
				continue
			}
			replicas := entry.Replicas
			service.Spec.Mode.Replicated.Replicas = &replicas
			if _, err := cli.ServiceUpdate(context.Background(), service.ID, service.Version, service.Spec, types.ServiceUpdateOptions{}); err != nil {
				logger.Warn(fmt.Sprintf("Error scaling service %s (%s) back up, keeping its record: %v", entry.Name, entry.ID, err))
				remaining = append(remaining, entry)
				continue
			}
			restarted++
		default:
			logger.Warn(fmt.Sprintf("Unknown stopped-container record kind %q, dropping it.", entry.Kind))
		}
	}
	return remaining, restarted
}
