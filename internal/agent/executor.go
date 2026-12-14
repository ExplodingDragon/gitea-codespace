// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"

	"gitea.dev/codespace/devcontainer"
	"gitea.dev/codespace/internal/devcontainerruntime"
)

// Executor persists the completed runtime outcome before acknowledging a
// lifecycle operation.
type Executor struct {
	Journal *Journal
	PodUID  string
	Stdout  io.Writer
	Stderr  io.Writer
}

type savedPlatformOutcome struct {
	WebIDEStarted bool `json:"web_ide_started"`
}

const (
	environmentStatePath     = "state/environment.json"
	platformOutcomePath      = "state/platform.json"
	maxEnvironmentStateBytes = 4 * 1024 * 1024
	maxPlatformOutcomeBytes  = 1024
)

func (e *Executor) Apply(ctx context.Context, request devcontainerruntime.Request) (*devcontainerruntime.Outcome, error) {
	if e.Journal == nil || e.PodUID == "" || request.OwnerID != e.Journal.record.Identity.ResourceUID {
		return nil, fmt.Errorf("runtime execution identity does not match the volume")
	}
	if request.Action != "create" {
		state, err := e.Journal.readEnvironment()
		if err != nil {
			return nil, err
		}
		request.Environment = state
	}
	if err := request.Validate(); err != nil {
		return nil, err
	}
	if request.Action == "inspect" {
		return devcontainerruntime.Apply(ctx, request, e.Stdout, e.Stderr)
	}
	stage := request.Action
	if stage == "resume" {
		stage += "/" + e.PodUID
	}
	ready := request.Ready
	readyCalled := false
	var outcome *devcontainerruntime.Outcome
	err := e.Journal.RunOnce(ctx, request.OperationVersion, stage, func(ctx context.Context) error {
		if request.Action == "resume" {
			if err := removeRuntimeGitOverrides(ctx, request.HostUser, request.Environment.Workspace, request.GiteaURL); err != nil {
				return err
			}
		}
		request.Ready = func(outcome *devcontainerruntime.Outcome) error {
			if err := e.saveOutcome(outcome); err != nil {
				return err
			}
			readyCalled = true
			if ready != nil {
				return ready(outcome)
			}
			return nil
		}
		request.RunLifecycle = func(ctx context.Context, lifecycle devcontainer.LifecycleStage, run func(context.Context) error) error {
			return e.Journal.runActiveStep(ctx, request.OperationVersion, fmt.Sprintf("lifecycle/%s", lifecycle), run)
		}
		request.RunTemplateLifecycle = func(ctx context.Context, action string, run func(context.Context) error) error {
			return e.Journal.runActiveStep(ctx, request.OperationVersion, "template-lifecycle/"+action, run)
		}
		var err error
		outcome, err = devcontainerruntime.Apply(ctx, request, e.Stdout, e.Stderr)
		if err != nil {
			return err
		}
		return e.saveOutcome(outcome)
	})
	if err != nil {
		return nil, err
	}
	if outcome == nil {
		outcome, err = e.readSavedOutcome()
		if err != nil {
			return nil, err
		}
	}
	// Completed journal stages still need to publish access for this Agent process.
	if !readyCalled && ready != nil {
		if err := ready(outcome); err != nil {
			return nil, err
		}
	}
	return outcome, nil
}

func (e *Executor) saveOutcome(outcome *devcontainerruntime.Outcome) error {
	state := outcome.Environment
	if err := state.Validate(); err != nil {
		return err
	}
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	if len(data) > maxEnvironmentStateBytes {
		return fmt.Errorf("dev container recovery state exceeds the size limit")
	}
	// Request.Secrets and cache credentials remain outside recovery State.
	if err := e.Journal.write(environmentStatePath, data); err != nil {
		return err
	}
	data, err = json.Marshal(savedPlatformOutcome{WebIDEStarted: outcome.WebIDEStarted})
	if err != nil {
		return err
	}
	return e.Journal.write(platformOutcomePath, data)
}

func (j *Journal) readEnvironment() (*devcontainer.State, error) {
	data, err := j.read(environmentStatePath, maxEnvironmentStateBytes)
	if err != nil {
		return nil, fmt.Errorf("read saved Dev Container: %w", err)
	}
	state := &devcontainer.State{}
	if err := json.Unmarshal(data, state); err != nil {
		return nil, fmt.Errorf("decode saved Dev Container: %w", err)
	}
	if err := state.Validate(); err != nil {
		return nil, err
	}
	if state.OwnerID != j.record.Identity.ResourceUID {
		return nil, fmt.Errorf("saved Dev Container belongs to another Codespace")
	}
	return state, nil
}

func (e *Executor) readSavedOutcome() (*devcontainerruntime.Outcome, error) {
	environment, err := e.Journal.readEnvironment()
	if err != nil {
		return nil, err
	}
	data, err := e.Journal.read(platformOutcomePath, maxPlatformOutcomeBytes)
	if err != nil {
		return nil, fmt.Errorf("read saved platform outcome: %w", err)
	}
	platform := savedPlatformOutcome{}
	if err := json.Unmarshal(data, &platform); err != nil {
		return nil, fmt.Errorf("decode saved platform outcome: %w", err)
	}
	return &devcontainerruntime.Outcome{Environment: environment, WebIDEStarted: platform.WebIDEStarted}, nil
}
