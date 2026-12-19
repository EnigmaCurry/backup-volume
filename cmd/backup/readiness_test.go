package main

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/docker/docker/api/types"
	ctr "github.com/docker/docker/api/types/container"
)

func testLogger() (*slog.Logger, *bytes.Buffer) {
	var out bytes.Buffer
	return slog.New(slog.NewTextHandler(&out, &slog.HandlerOptions{Level: slog.LevelDebug})), &out
}

func TestContainerReadyState(t *testing.T) {
	tests := []struct {
		name       string
		state      *types.ContainerState
		wantReady  bool
		wantStatus string
	}{
		{
			name:       "nil state",
			state:      nil,
			wantReady:  false,
			wantStatus: "no container state",
		},
		{
			name:       "not running",
			state:      &types.ContainerState{Running: false, Status: "exited"},
			wantReady:  false,
			wantStatus: "exited",
		},
		{
			name:       "running without healthcheck",
			state:      &types.ContainerState{Running: true},
			wantReady:  true,
			wantStatus: "running (no healthcheck)",
		},
		{
			name:       "healthy",
			state:      &types.ContainerState{Running: true, Health: &types.Health{Status: types.Healthy}},
			wantReady:  true,
			wantStatus: "healthy",
		},
		{
			name:       "starting",
			state:      &types.ContainerState{Running: true, Health: &types.Health{Status: types.Starting}},
			wantReady:  false,
			wantStatus: "health=starting",
		},
		{
			name:       "unhealthy",
			state:      &types.ContainerState{Running: true, Health: &types.Health{Status: types.Unhealthy}},
			wantReady:  false,
			wantStatus: "health=unhealthy",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			info := types.ContainerJSON{
				ContainerJSONBase: &types.ContainerJSONBase{State: test.state},
			}
			ready, status := containerReadyState(info)
			if ready != test.wantReady || status != test.wantStatus {
				t.Errorf("got (%v, %q), want (%v, %q)", ready, status, test.wantReady, test.wantStatus)
			}
		})
	}
}

type mockInspectClient struct {
	calls int
	fn    func(call int) (types.ContainerJSON, error)
}

func (m *mockInspectClient) ContainerInspect(_ context.Context, _ string) (types.ContainerJSON, error) {
	m.calls++
	return m.fn(m.calls)
}

func containerWithHealth(running bool, health string) types.ContainerJSON {
	state := &types.ContainerState{Running: running}
	if health != "" {
		state.Health = &types.Health{Status: health}
	}
	return types.ContainerJSON{
		ContainerJSONBase: &types.ContainerJSONBase{State: state},
	}
}

func TestWaitForContainersReadyWaitsForStartingContainer(t *testing.T) {
	client := &mockInspectClient{
		fn: func(call int) (types.ContainerJSON, error) {
			if call < 3 {
				return containerWithHealth(true, types.Starting), nil
			}
			return containerWithHealth(true, types.Healthy), nil
		},
	}
	logger, out := testLogger()
	waitForContainersReady(
		context.Background(),
		client,
		[]restartedContainer{{ID: "c1", Name: "minio"}},
		500*time.Millisecond,
		time.Millisecond,
		logger,
	)

	if client.calls < 3 {
		t.Errorf("expected at least 3 inspect calls, got %d", client.calls)
	}
	logs := out.String()
	if !strings.Contains(logs, "Waiting up to") {
		t.Errorf("expected waiting log, got: %s", logs)
	}
	if !strings.Contains(logs, "All restarted containers and services are ready.") {
		t.Errorf("expected ready log, got: %s", logs)
	}
	if strings.Contains(logs, "Timed out") {
		t.Errorf("did not expect timeout log, got: %s", logs)
	}
}

func TestWaitForContainersReadySkipsContainersWithoutHealthcheck(t *testing.T) {
	client := &mockInspectClient{
		fn: func(call int) (types.ContainerJSON, error) {
			return containerWithHealth(true, ""), nil
		},
	}
	logger, out := testLogger()
	waitForContainersReady(
		context.Background(),
		client,
		[]restartedContainer{{ID: "c1", Name: "app"}},
		time.Second,
		time.Millisecond,
		logger,
	)

	if client.calls != 1 {
		t.Errorf("expected a single inspect call, got %d", client.calls)
	}
	if out.Len() != 0 {
		t.Errorf("expected no wait logs for an already-ready container, got: %s", out.String())
	}
}

func TestWaitForContainersReadyLogsTimeoutAndContinues(t *testing.T) {
	client := &mockInspectClient{
		fn: func(call int) (types.ContainerJSON, error) {
			return containerWithHealth(true, types.Unhealthy), nil
		},
	}
	logger, out := testLogger()
	start := time.Now()
	waitForContainersReady(
		context.Background(),
		client,
		[]restartedContainer{{ID: "c1", Name: "minio"}},
		20*time.Millisecond,
		2*time.Millisecond,
		logger,
	)
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("wait took too long, returned after %s", elapsed)
	}

	logs := out.String()
	if !strings.Contains(logs, "Timed out after") {
		t.Errorf("expected timeout warning, got: %s", logs)
	}
	if !strings.Contains(logs, "Container minio (c1) is not ready: health=unhealthy") {
		t.Errorf("expected unready container details, got: %s", logs)
	}
}

type mockSwarmReadinessClient struct {
	containers []types.Container
	inspect    func(id string, call int) (types.ContainerJSON, error)
	calls      map[string]int
}

func (m *mockSwarmReadinessClient) ContainerList(_ context.Context, _ ctr.ListOptions) ([]types.Container, error) {
	return m.containers, nil
}

func (m *mockSwarmReadinessClient) ContainerInspect(_ context.Context, id string) (types.ContainerJSON, error) {
	if m.calls == nil {
		m.calls = map[string]int{}
	}
	m.calls[id]++
	return m.inspect(id, m.calls[id])
}

func TestWaitForSwarmServicesReadyWaitsForTasks(t *testing.T) {
	client := &mockSwarmReadinessClient{
		containers: []types.Container{{ID: "task1"}, {ID: "task2"}},
		inspect: func(id string, call int) (types.ContainerJSON, error) {
			if id == "task2" && call < 2 {
				return containerWithHealth(true, types.Starting), nil
			}
			return containerWithHealth(true, types.Healthy), nil
		},
	}
	logger, out := testLogger()
	waitForSwarmServicesReady(
		context.Background(),
		client,
		[]restartedSwarmService{{ID: "svc1", Name: "web", Replicas: 2}},
		500*time.Millisecond,
		time.Millisecond,
		logger,
	)

	if client.calls["task2"] < 2 {
		t.Errorf("expected task2 to be inspected at least twice, got %d", client.calls["task2"])
	}
	logs := out.String()
	if !strings.Contains(logs, "All restarted containers and services are ready.") {
		t.Errorf("expected ready log, got: %s", logs)
	}
}

func TestWaitForSwarmServicesReadyTimesOutWithMissingTasks(t *testing.T) {
	client := &mockSwarmReadinessClient{
		containers: []types.Container{{ID: "task1"}},
		inspect: func(id string, call int) (types.ContainerJSON, error) {
			return containerWithHealth(true, types.Healthy), nil
		},
	}
	logger, out := testLogger()
	waitForSwarmServicesReady(
		context.Background(),
		client,
		[]restartedSwarmService{{ID: "svc1", Name: "web", Replicas: 2}},
		20*time.Millisecond,
		2*time.Millisecond,
		logger,
	)

	logs := out.String()
	if !strings.Contains(logs, fmt.Sprintf("Service web (svc1) is not ready: 1/2 task(s) running")) {
		t.Errorf("expected missing task warning, got: %s", logs)
	}
}
