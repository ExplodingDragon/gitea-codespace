// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package docker

import (
	"context"
	"errors"
	"testing"

	"github.com/moby/moby/client"
	"github.com/stretchr/testify/require"
)

type startAPIClient struct {
	client.APIClient
	started []string
}

func (c *startAPIClient) ContainerStart(_ context.Context, id string, _ client.ContainerStartOptions) (client.ContainerStartResult, error) {
	c.started = append(c.started, id)
	return client.ContainerStartResult{}, nil
}

func TestContainerStartPreparesFilesBeforeStartingProcess(t *testing.T) {
	t.Parallel()
	api := &startAPIClient{}
	preparationErr := errors.New("cannot prepare trust")
	engine := &Engine{BeforeContainerStart: func(_ context.Context, received client.APIClient, id string) error {
		require.Same(t, api, received)
		if id == "failed" {
			return preparationErr
		}
		require.Empty(t, api.started)
		return nil
	}}
	wrapped := &startingAPIClient{APIClient: api, engine: engine}
	// Docker CLI and Compose decorate this same client for container creation.
	decorated := &mutatingAPIClient{APIClient: wrapped}
	_, err := decorated.ContainerStart(t.Context(), "primary", client.ContainerStartOptions{})
	require.NoError(t, err)
	_, err = decorated.ContainerStart(t.Context(), "failed", client.ContainerStartOptions{})
	require.ErrorIs(t, err, preparationErr)
	require.Equal(t, []string{"primary"}, api.started)
}
