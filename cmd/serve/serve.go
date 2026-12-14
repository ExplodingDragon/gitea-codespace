// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

// Package serve defines the Codespace Manager command.
package serve

import (
	"os"
	"os/signal"
	"syscall"

	"github.com/spf13/cobra"

	"gitea.dev/codespace/internal/cluster"
	"gitea.dev/codespace/internal/healthcheck"
	"k8s.io/client-go/tools/clientcmd"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
)

// NewCommand creates the manager service command.
func NewCommand() *cobra.Command {
	var options cluster.ServerOptions
	var kubeconfig string
	command := &cobra.Command{
		Use:   "serve",
		Short: "Run the Codespace manager and administration server",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error {
			ctrl.SetLogger(zap.New(zap.WriteTo(command.ErrOrStderr())))
			rules := clientcmd.NewDefaultClientConfigLoadingRules()
			rules.ExplicitPath = kubeconfig
			config, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, &clientcmd.ConfigOverrides{}).ClientConfig()
			if err != nil {
				return err
			}
			// Let API Priority and Fairness regulate the Manager unless kubeconfig
			// explicitly supplies a client-side rate limit.
			if config.RateLimiter == nil && config.QPS == 0 {
				config.QPS = -1
			}
			ctx, cancel := signal.NotifyContext(command.Context(), os.Interrupt, syscall.SIGTERM)
			defer cancel()
			return cluster.Run(ctx, config, options)
		},
	}
	flags := command.Flags()
	flags.IntVar(&options.EventMaxPerSecond, "event-max-per-second", 5, "Maximum accepted events per Codespace in any one-second interval")
	flags.StringVar(&kubeconfig, "kubeconfig", "", "Kubernetes client configuration (defaults to in-cluster credentials)")
	flags.StringVar(&options.Namespace, "namespace", "codespace-system", "Management namespace")
	flags.StringVar(&options.ManagerURL, "manager-url", "https://codespace-manager.codespace-system.svc:8443", "Manager Service URL used by Agents")
	flags.StringVar(&options.ComponentURL, "component-url", "https://codespace-manager.codespace-system.svc:8445", "Manager Service URL used by gateways, image mirrors and build caches")
	flags.StringVar(&options.PlatformImage, "platform-image", "", "Explicitly tagged or digest-pinned image used by all managed Codespace workloads")
	flags.StringSliceVar(&options.ImagePullSecrets, "image-pull-secret", nil, "Management-namespace image pull Secret copied to managed site namespaces")
	flags.StringVar(&options.IdentitySecretName, "identity-secret", "gitea-codespace-internal-ca", "Kubernetes Secret that persists the Manager internal certificate authority")
	flags.StringVar(&options.HealthAddress, "health-address", healthcheck.Address(), "Health and readiness listen address")
	flags.StringVar(&options.AdminAddress, "admin-address", ":18080", "Administration HTTP listen address")
	flags.StringVar(&options.AdminTokenFile, "admin-token-file", "/var/run/codespace/admin/token", "Projected administrator token file")
	flags.StringVar(&options.AgentAddress, "agent-address", ":8443", "Agent mTLS listen address")
	flags.StringVar(&options.ComponentAddress, "component-address", ":8445", "Component control API mTLS listen address")
	flags.StringVar(&options.PodName, "pod-name", os.Getenv("POD_NAME"), "current Manager Pod name used for leader Service routing")
	return command
}
