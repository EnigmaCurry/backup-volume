// Copyright 2026 - offen.software <hioffen@posteo.de>
// SPDX-License-Identifier: MPL-2.0

package main

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
)

const readinessPollInterval = time.Second

// readinessTarget is one restarted container or service that can be checked
// for readiness while the backup waits before uploading.
type readinessTarget struct {
	Kind  string
	Name  string
	ID    string
	Ready func(context.Context) (ready bool, status string)
}

type restartedContainer struct {
	ID   string
	Name string
}

type restartedSwarmService struct {
	ID       string
	Name     string
	Replicas uint64
}

type readinessFailure struct {
	Kind   string
	Name   string
	ID     string
	Status string
}

type containerInspectClient interface {
	ContainerInspect(context.Context, string) (types.ContainerJSON, error)
}

type swarmReadinessClient interface {
	containerInspectClient
	ContainerList(context.Context, container.ListOptions) ([]types.Container, error)
}

// containerReadyState reports whether a container is running and, when it
// defines a Docker healthcheck, whether that healthcheck is healthy.
func containerReadyState(info types.ContainerJSON) (bool, string) {
	if info.State == nil {
		return false, "no container state"
	}
	if !info.State.Running {
		status := info.State.Status
		if status == "" {
			status = "not running"
		}
		return false, status
	}
	if info.State.Health == nil {
		return true, "running (no healthcheck)"
	}
	switch info.State.Health.Status {
	case types.Healthy, "", types.NoHealthcheck:
		return true, "healthy"
	default:
		return false, fmt.Sprintf("health=%s", info.State.Health.Status)
	}
}

func containerReadinessTargets(cli containerInspectClient, containers []restartedContainer) []readinessTarget {
	targets := make([]readinessTarget, 0, len(containers))
	for _, c := range containers {
		c := c
		targets = append(targets, readinessTarget{
			Kind: "Container",
			Name: c.Name,
			ID:   c.ID,
			Ready: func(ctx context.Context) (bool, string) {
				info, err := cli.ContainerInspect(ctx, c.ID)
				if err != nil {
					return false, fmt.Sprintf("inspect failed: %v", err)
				}
				return containerReadyState(info)
			},
		})
	}
	return targets
}

func swarmServiceReadinessTargets(cli swarmReadinessClient, services []restartedSwarmService) []readinessTarget {
	targets := make([]readinessTarget, 0, len(services))
	for _, svc := range services {
		svc := svc
		if svc.Replicas == 0 {
			continue
		}
		targets = append(targets, readinessTarget{
			Kind: "Service",
			Name: svc.Name,
			ID:   svc.ID,
			Ready: func(ctx context.Context) (bool, string) {
				return swarmServiceReadyState(ctx, cli, svc)
			},
		})
	}
	return targets
}

func waitForContainersReady(
	ctx context.Context,
	cli containerInspectClient,
	containers []restartedContainer,
	timeout time.Duration,
	pollInterval time.Duration,
	logger *slog.Logger,
) {
	waitForTargetsReady(ctx, containerReadinessTargets(cli, containers), timeout, pollInterval, logger)
}

func waitForSwarmServicesReady(
	ctx context.Context,
	cli swarmReadinessClient,
	services []restartedSwarmService,
	timeout time.Duration,
	pollInterval time.Duration,
	logger *slog.Logger,
) {
	waitForTargetsReady(ctx, swarmServiceReadinessTargets(cli, services), timeout, pollInterval, logger)
}

func waitForRestartedReady(
	ctx context.Context,
	cli swarmReadinessClient,
	containers []restartedContainer,
	services []restartedSwarmService,
	timeout time.Duration,
	pollInterval time.Duration,
	logger *slog.Logger,
) {
	targets := containerReadinessTargets(cli, containers)
	targets = append(targets, swarmServiceReadinessTargets(cli, services)...)
	waitForTargetsReady(ctx, targets, timeout, pollInterval, logger)
}

func swarmServiceReadyState(
	ctx context.Context,
	cli swarmReadinessClient,
	svc restartedSwarmService,
) (bool, string) {
	containers, err := cli.ContainerList(ctx, container.ListOptions{
		Filters: filters.NewArgs(filters.KeyValuePair{
			Key:   "label",
			Value: fmt.Sprintf("com.docker.swarm.service.id=%s", svc.ID),
		}),
	})
	if err != nil {
		return false, fmt.Sprintf("list tasks failed: %v", err)
	}
	if uint64(len(containers)) < svc.Replicas {
		return false, fmt.Sprintf("%d/%d task(s) running", len(containers), svc.Replicas)
	}
	for _, c := range containers {
		info, err := cli.ContainerInspect(ctx, c.ID)
		if err != nil {
			return false, fmt.Sprintf("inspect task %s failed: %v", c.ID, err)
		}
		if ready, status := containerReadyState(info); !ready {
			return false, fmt.Sprintf("task %s: %s", c.ID, status)
		}
	}
	return true, fmt.Sprintf("%d/%d task(s) ready", len(containers), svc.Replicas)
}

func checkReadinessTargets(ctx context.Context, targets []readinessTarget) []readinessFailure {
	var failures []readinessFailure
	for _, target := range targets {
		ready, status := target.Ready(ctx)
		if ready {
			continue
		}
		failures = append(failures, readinessFailure{
			Kind:   target.Kind,
			Name:   target.Name,
			ID:     target.ID,
			Status: status,
		})
	}
	return failures
}

// waitForTargetsReady waits until every target reports ready, the timeout
// expires, or the context is cancelled. A timeout is logged as a warning and
// does not fail the backup: an unrelated unhealthy container must not discard
// a completed archive, and a storage endpoint that is still unready will fail
// during the copy phase.
func waitForTargetsReady(
	ctx context.Context,
	targets []readinessTarget,
	timeout time.Duration,
	pollInterval time.Duration,
	logger *slog.Logger,
) {
	if len(targets) == 0 || timeout <= 0 {
		return
	}
	if pollInterval <= 0 {
		pollInterval = readinessPollInterval
	}

	unready := checkReadinessTargets(ctx, targets)
	if len(unready) == 0 {
		return
	}
	logger.Info(fmt.Sprintf(
		"Waiting up to %s for %d restarted container(s)/service(s) to become ready.",
		timeout,
		len(unready),
	))

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			logger.Warn(fmt.Sprintf(
				"Stopped waiting for restarted containers/services to become ready: %v",
				ctx.Err(),
			))
			return
		case <-timer.C:
			unready = checkReadinessTargets(ctx, targets)
			if len(unready) == 0 {
				logger.Info("All restarted containers and services are ready.")
				return
			}
			logger.Warn(fmt.Sprintf(
				"Timed out after %s waiting for restarted containers/services to become ready; continuing with backup.",
				timeout,
			))
			for _, failure := range unready {
				logger.Warn(fmt.Sprintf(
					"%s %s (%s) is not ready: %s",
					failure.Kind,
					failure.Name,
					failure.ID,
					failure.Status,
				))
			}
			return
		case <-ticker.C:
			unready = checkReadinessTargets(ctx, targets)
			if len(unready) == 0 {
				logger.Info("All restarted containers and services are ready.")
				return
			}
		}
	}
}
