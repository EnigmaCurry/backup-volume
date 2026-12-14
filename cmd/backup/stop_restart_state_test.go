// Copyright 2026 - offen.software <hioffen@posteo.de>
// SPDX-License-Identifier: MPL-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/docker/docker/api/types"
	ctr "github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/swarm"
	"github.com/docker/docker/errdefs"
	"github.com/gofrs/flock"
)

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func testStopState(t *testing.T) *stopState {
	t.Helper()
	return newStopState(&Config{
		BackupStateDir: t.TempDir(),
		source:         "from environment",
	}, discardLogger())
}

func TestStopStateRoundTrip(t *testing.T) {
	s := testStopState(t)
	now := time.Now().UTC().Truncate(time.Second)
	entries := []stoppedEntry{
		{Kind: "container", ID: "abc123", Name: "app", StoppedAt: now},
		{Kind: "service", ID: "svc456", Name: "web", Replicas: 3, StoppedAt: now},
	}
	for _, e := range entries {
		if err := s.add(e); err != nil {
			t.Fatalf("unexpected error adding entry: %v", err)
		}
	}

	if s.path() != filepath.Join(s.dir, "stopped-environment.json") {
		t.Errorf("unexpected state file path %s", s.path())
	}
	info, err := os.Stat(s.path())
	if err != nil {
		t.Fatalf("expected state file to exist: %v", err)
	}
	if info.Mode().Perm() != 0600 {
		t.Errorf("expected state file mode 0600, got %v", info.Mode().Perm())
	}

	got := s.load()
	if len(got) != len(entries) {
		t.Fatalf("expected %d entries, got %d", len(entries), len(got))
	}
	for i, e := range entries {
		if got[i] != e {
			t.Errorf("expected entry %+v, got %+v", e, got[i])
		}
	}
}

func TestStopStateConfdSource(t *testing.T) {
	s := newStopState(&Config{
		BackupStateDir: t.TempDir(),
		source:         "01conf.env",
	}, discardLogger())
	if filepath.Base(s.path()) != "stopped-01conf.env.json" {
		t.Errorf("unexpected state file name %s", filepath.Base(s.path()))
	}
}

func TestStopStateAtomicRewrite(t *testing.T) {
	s := testStopState(t)
	for i := 0; i < 5; i++ {
		if err := s.add(stoppedEntry{Kind: "container", ID: fmt.Sprintf("c%d", i), Name: "app"}); err != nil {
			t.Fatalf("unexpected error adding entry: %v", err)
		}
	}
	if got := len(s.load()); got != 5 {
		t.Fatalf("expected 5 entries after rewrites, got %d", got)
	}
	// Adding the same ID again replaces its record instead of duplicating it.
	if err := s.add(stoppedEntry{Kind: "container", ID: "c0", Name: "app-renamed"}); err != nil {
		t.Fatalf("unexpected error re-adding entry: %v", err)
	}
	got := s.load()
	if len(got) != 5 {
		t.Fatalf("expected 5 entries after re-adding an ID, got %d", len(got))
	}
	if got[len(got)-1].Name != "app-renamed" {
		t.Errorf("expected re-added entry to replace the old one, got %+v", got[len(got)-1])
	}
	leftovers, err := filepath.Glob(filepath.Join(s.dir, ".stopped-*.tmp"))
	if err != nil {
		t.Fatalf("unexpected error checking for temp files: %v", err)
	}
	if len(leftovers) != 0 {
		t.Errorf("expected no leftover temp files, found %v", leftovers)
	}
}

func TestStopStateCorruptFile(t *testing.T) {
	s := testStopState(t)
	garbage := []byte("{this is not json")
	if err := os.WriteFile(s.path(), garbage, 0600); err != nil {
		t.Fatalf("unexpected error writing corrupt file: %v", err)
	}
	if got := s.load(); got != nil {
		t.Fatalf("expected no entries from a corrupt file, got %v", got)
	}
	if _, err := os.Stat(s.path()); !os.IsNotExist(err) {
		t.Errorf("expected corrupt file to be moved away, stat returned %v", err)
	}
	quarantined, err := os.ReadFile(s.path() + ".corrupt")
	if err != nil {
		t.Fatalf("expected corrupt file to be quarantined: %v", err)
	}
	if string(quarantined) != string(garbage) {
		t.Errorf("expected quarantined content to be preserved, got %q", quarantined)
	}
	// The store is usable again after quarantine.
	if err := s.add(stoppedEntry{Kind: "container", ID: "abc", Name: "app"}); err != nil {
		t.Fatalf("unexpected error adding after quarantine: %v", err)
	}
	if got := len(s.load()); got != 1 {
		t.Fatalf("expected 1 entry after quarantine, got %d", got)
	}
}

func TestStopStateRemove(t *testing.T) {
	s := testStopState(t)
	for _, id := range []string{"a", "b", "c"} {
		if err := s.add(stoppedEntry{Kind: "container", ID: id, Name: id}); err != nil {
			t.Fatalf("unexpected error adding entry: %v", err)
		}
	}
	if err := s.remove("a", "c"); err != nil {
		t.Fatalf("unexpected error removing entries: %v", err)
	}
	got := s.load()
	if len(got) != 1 || got[0].ID != "b" {
		t.Fatalf("expected only entry b to remain, got %v", got)
	}
	if err := s.remove("b"); err != nil {
		t.Fatalf("unexpected error removing last entry: %v", err)
	}
	if _, err := os.Stat(s.path()); !os.IsNotExist(err) {
		t.Errorf("expected state file to be removed when empty, stat returned %v", err)
	}
	if got := s.load(); got != nil {
		t.Fatalf("expected no entries after removing the file, got %v", got)
	}
}

func TestStopStateNilIsNoop(t *testing.T) {
	var s *stopState
	if err := s.add(stoppedEntry{Kind: "container", ID: "a"}); err != nil {
		t.Errorf("expected nil state add to be a noop, got %v", err)
	}
	if err := s.remove("a"); err != nil {
		t.Errorf("expected nil state remove to be a noop, got %v", err)
	}
	s.release()
}

type mockReconcileClient struct {
	containers map[string]types.ContainerJSON
	services   map[string]swarm.Service
	inspectErr error
	startErr   error
	updateErr  error
	started    []string
	updated    []string
}

func (m *mockReconcileClient) ContainerInspect(_ context.Context, id string) (types.ContainerJSON, error) {
	if m.inspectErr != nil {
		return types.ContainerJSON{}, m.inspectErr
	}
	c, ok := m.containers[id]
	if !ok {
		return types.ContainerJSON{}, errdefs.NotFound(fmt.Errorf("no such container: %s", id))
	}
	return c, nil
}

func (m *mockReconcileClient) ContainerStart(_ context.Context, id string, _ ctr.StartOptions) error {
	if m.startErr != nil {
		return m.startErr
	}
	m.started = append(m.started, id)
	return nil
}

func (m *mockReconcileClient) ServiceInspectWithRaw(_ context.Context, id string, _ types.ServiceInspectOptions) (swarm.Service, []byte, error) {
	if m.inspectErr != nil {
		return swarm.Service{}, nil, m.inspectErr
	}
	s, ok := m.services[id]
	if !ok {
		return swarm.Service{}, nil, errdefs.NotFound(fmt.Errorf("no such service: %s", id))
	}
	return s, nil, nil
}

func (m *mockReconcileClient) ServiceUpdate(_ context.Context, id string, _ swarm.Version, _ swarm.ServiceSpec, _ types.ServiceUpdateOptions) (swarm.ServiceUpdateResponse, error) {
	if m.updateErr != nil {
		return swarm.ServiceUpdateResponse{}, m.updateErr
	}
	m.updated = append(m.updated, id)
	return swarm.ServiceUpdateResponse{}, nil
}

func containerJSON(running bool) types.ContainerJSON {
	return types.ContainerJSON{
		ContainerJSONBase: &types.ContainerJSONBase{
			State: &types.ContainerState{Running: running},
		},
	}
}

func replicatedService(id string, replicas uint64) swarm.Service {
	return swarm.Service{
		ID: id,
		Spec: swarm.ServiceSpec{
			Mode: swarm.ServiceMode{
				Replicated: &swarm.ReplicatedService{Replicas: &replicas},
			},
		},
	}
}

func TestReconcileEntries(t *testing.T) {
	entries := []stoppedEntry{
		{Kind: "container", ID: "running", Name: "running"},
		{Kind: "container", ID: "stopped", Name: "stopped"},
		{Kind: "container", ID: "gone", Name: "gone"},
		{Kind: "service", ID: "svc-restored", Name: "svc-restored", Replicas: 3},
		{Kind: "service", ID: "svc-down", Name: "svc-down", Replicas: 3},
		{Kind: "service", ID: "svc-gone", Name: "svc-gone", Replicas: 2},
		{Kind: "bogus", ID: "unknown-kind"},
	}
	cli := &mockReconcileClient{
		containers: map[string]types.ContainerJSON{
			"running": containerJSON(true),
			"stopped": containerJSON(false),
		},
		services: map[string]swarm.Service{
			"svc-restored": replicatedService("svc-restored", 3),
			"svc-down":     replicatedService("svc-down", 0),
		},
	}
	remaining, restarted := reconcileEntries(cli, entries, discardLogger())
	if len(remaining) != 0 {
		t.Errorf("expected no remaining entries, got %v", remaining)
	}
	if restarted != 2 {
		t.Errorf("expected 2 restarts (stopped container + scaled-down service), got %d", restarted)
	}
	if len(cli.started) != 1 || cli.started[0] != "stopped" {
		t.Errorf("expected only the stopped container to be started, got %v", cli.started)
	}
	if len(cli.updated) != 1 || cli.updated[0] != "svc-down" {
		t.Errorf("expected only the scaled-down service to be updated, got %v", cli.updated)
	}
}

func TestReconcileEntriesKeepsFailures(t *testing.T) {
	entries := []stoppedEntry{
		{Kind: "container", ID: "stopped", Name: "stopped"},
		{Kind: "service", ID: "svc-down", Name: "svc-down", Replicas: 3},
	}
	cli := &mockReconcileClient{
		containers: map[string]types.ContainerJSON{"stopped": containerJSON(false)},
		services:   map[string]swarm.Service{"svc-down": replicatedService("svc-down", 0)},
		startErr:   errors.New("cannot start"),
		updateErr:  errors.New("cannot update"),
	}
	remaining, restarted := reconcileEntries(cli, entries, discardLogger())
	if restarted != 0 {
		t.Errorf("expected no restarts on failure, got %d", restarted)
	}
	if len(remaining) != 2 {
		t.Errorf("expected failed entries to be kept for retry, got %v", remaining)
	}
}

func TestReconcileEntriesKeepsInspectErrors(t *testing.T) {
	entries := []stoppedEntry{
		{Kind: "container", ID: "a", Name: "a"},
		{Kind: "service", ID: "b", Name: "b", Replicas: 1},
	}
	cli := &mockReconcileClient{inspectErr: errors.New("daemon unreachable")}
	remaining, restarted := reconcileEntries(cli, entries, discardLogger())
	if restarted != 0 || len(remaining) != 2 {
		t.Errorf("expected entries to be kept on inspect errors, got %d restarts and %v", restarted, remaining)
	}
}

func TestReconcileSkipsWhenLockHeld(t *testing.T) {
	c := &Config{BackupStateDir: t.TempDir(), source: "from environment"}
	s := newStopState(c, discardLogger())
	entry := stoppedEntry{Kind: "container", ID: "abc", Name: "app"}
	if err := s.add(entry); err != nil {
		t.Fatalf("unexpected error adding entry: %v", err)
	}

	// Simulate a live run owning the state lock.
	fileLock := flock.New(s.lockPath())
	if err := fileLock.Lock(); err != nil {
		t.Fatalf("unexpected error taking lock: %v", err)
	}
	defer func() {
		if err := fileLock.Unlock(); err != nil {
			t.Errorf("unexpected error releasing lock: %v", err)
		}
	}()

	reconcileStoppedState(c, discardLogger())

	got := s.load()
	if len(got) != 1 || got[0] != entry {
		t.Errorf("expected reconciliation to leave the record untouched while locked, got %v", got)
	}
}

func TestReconcileNoStateFile(t *testing.T) {
	c := &Config{BackupStateDir: t.TempDir(), source: "from environment"}
	// Must be a noop without a state file, and must not require Docker.
	reconcileStoppedState(c, discardLogger())
}
