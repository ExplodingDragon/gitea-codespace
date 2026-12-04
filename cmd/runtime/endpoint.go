// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package runtime

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
	"text/tabwriter"

	codespacev1 "gitea.dev/codespace-proto-go/codespace/v1"
	"gitea.dev/codespace/internal/runtimecmd"
	"gitea.dev/codespace/internal/runtimeendpoint"
	"github.com/spf13/cobra"
)

type listEndpointsFunc func(context.Context) ([]*codespacev1.RuntimeEndpoint, error)
type setEndpointFunc func(context.Context, *codespacev1.RuntimeEndpoint) error
type deleteEndpointFunc func(context.Context, string) error

func newEndpointCommand() *cobra.Command {
	return newEndpointCommandWithRun(runtimecmd.ListEndpoints, runtimecmd.SetEndpoint, runtimecmd.DeleteEndpoint)
}

func newEndpointCommandWithRun(list listEndpointsFunc, set setEndpointFunc, remove deleteEndpointFunc) *cobra.Command {
	command := &cobra.Command{Use: "endpoint", Args: cobra.NoArgs}
	var format string
	command.PersistentFlags().StringVar(&format, "format", "table", "Output format: table or json")
	_ = command.RegisterFlagCompletionFunc("format", cobra.FixedCompletions([]string{"table", "json"}, cobra.ShellCompDirectiveNoFileComp))
	command.PersistentPreRunE = func(*cobra.Command, []string) error {
		if format != "table" && format != "json" {
			return fmt.Errorf("output format must be table or json")
		}
		return nil
	}
	command.AddCommand(&cobra.Command{Use: "list", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		endpoints, err := list(cmd.Context())
		if err != nil {
			return err
		}
		return writeEndpoints(cmd.OutOrStdout(), format, endpoints)
	}})
	var label string
	var public bool
	setCommand := &cobra.Command{Use: "set <port|id>", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		endpoints, err := list(cmd.Context())
		if err != nil {
			return err
		}
		endpoint, err := selectEndpoint(endpoints, args[0], true)
		if err != nil {
			return err
		}
		if cmd.Flags().Changed("label") {
			endpoint.Label = strings.TrimSpace(label)
		}
		if cmd.Flags().Changed("public") {
			endpoint.Public = public
		}
		if err := runtimeendpoint.ValidateLabel(endpoint.Label); err != nil {
			return err
		}
		if err := set(cmd.Context(), endpoint); err != nil {
			return err
		}
		updated, err := list(cmd.Context())
		if err != nil {
			return fmt.Errorf("port was saved but could not be read back; run list to confirm: %w", err)
		}
		if format == "json" {
			return writeEndpoints(cmd.OutOrStdout(), format, updated)
		}
		current, err := selectEndpoint(updated, endpoint.EndpointId, false)
		if err != nil {
			return fmt.Errorf("port was saved but is no longer listed: %w", err)
		}
		return writeEndpoints(cmd.OutOrStdout(), format, []*codespacev1.RuntimeEndpoint{current})
	}}
	setCommand.Flags().StringVar(&label, "label", "", "Port label (new ports default to Port <number>)")
	setCommand.Flags().BoolVar(&public, "public", false, "Allow unauthenticated access; new ports are private")
	command.AddCommand(setCommand)
	command.AddCommand(&cobra.Command{Use: "delete <port|id>", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		endpoints, err := list(cmd.Context())
		if err != nil {
			return err
		}
		endpoint, err := selectEndpoint(endpoints, args[0], false)
		if err != nil {
			return err
		}
		if err := remove(cmd.Context(), endpoint.EndpointId); err != nil {
			return err
		}
		if format != "json" {
			_, err = fmt.Fprintln(cmd.OutOrStdout(), "Unpublished", endpoint.EndpointId)
			return err
		}
		updated, err := list(cmd.Context())
		if err != nil {
			return fmt.Errorf("port was removed but could not be read back; run list to confirm: %w", err)
		}
		return writeEndpoints(cmd.OutOrStdout(), format, updated)
	}})
	var direct bool
	urlCommand := &cobra.Command{Use: "url <port|id>", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		endpoints, err := list(cmd.Context())
		if err != nil {
			return err
		}
		endpoint, err := selectEndpoint(endpoints, args[0], false)
		if err != nil {
			return err
		}
		address := endpoint.Url
		if address == "" {
			return fmt.Errorf("port address is not available")
		}
		if !direct {
			address, err = runtimeendpoint.OpenURL(address, endpoint.EndpointId)
			if err != nil {
				return err
			}
		}
		if format == "json" {
			return json.NewEncoder(cmd.OutOrStdout()).Encode(address)
		}
		_, err = fmt.Fprintln(cmd.OutOrStdout(), address)
		return err
	}}
	urlCommand.Flags().BoolVar(&direct, "direct", false, "Print the application's direct address")
	command.AddCommand(urlCommand)
	return command
}

func selectEndpoint(endpoints []*codespacev1.RuntimeEndpoint, selector string, create bool) (*codespacev1.RuntimeEndpoint, error) {
	port, numberErr := strconv.ParseUint(selector, 10, 16)
	var matched *codespacev1.RuntimeEndpoint
	for _, endpoint := range endpoints {
		if endpoint.EndpointId != selector && (numberErr != nil || uint64(endpoint.Port) != port) {
			continue
		}
		if matched != nil {
			return nil, fmt.Errorf("port %s matches multiple services; use the ID from list", selector)
		}
		matched = endpoint
	}
	if matched != nil {
		return &codespacev1.RuntimeEndpoint{EndpointId: matched.EndpointId, Port: matched.Port, Label: matched.Label, Public: matched.Public, Url: matched.Url}, nil
	}
	if create && numberErr == nil && port > 0 {
		return &codespacev1.RuntimeEndpoint{EndpointId: runtimeendpoint.PortEndpointID(uint16(port)), Port: uint32(port), Label: "Port " + selector}, nil
	}
	return nil, fmt.Errorf("port %q is not published; use list to select its ID", selector)
}

func writeEndpoints(output io.Writer, format string, endpoints []*codespacev1.RuntimeEndpoint) error {
	type endpointJSON struct {
		ID         string `json:"id"`
		Port       uint32 `json:"port"`
		Label      string `json:"label"`
		Visibility string `json:"visibility"`
		URL        string `json:"url"`
		OpenURL    string `json:"open_url"`
	}
	result := struct {
		Version   int            `json:"version"`
		Endpoints []endpointJSON `json:"endpoints"`
	}{Version: 1, Endpoints: make([]endpointJSON, 0, len(endpoints))}
	for _, endpoint := range endpoints {
		item := endpointJSON{ID: endpoint.EndpointId, Port: endpoint.Port, Label: endpoint.Label, Visibility: "authenticated", URL: endpoint.Url}
		if endpoint.Public {
			item.Visibility = "public"
		}
		if endpoint.Url != "" {
			var err error
			item.OpenURL, err = runtimeendpoint.OpenURL(endpoint.Url, endpoint.EndpointId)
			if err != nil {
				return err
			}
		}
		result.Endpoints = append(result.Endpoints, item)
	}
	if format == "json" {
		return json.NewEncoder(output).Encode(result)
	}
	writer := tabwriter.NewWriter(output, 0, 4, 2, ' ', 0)
	if _, err := fmt.Fprintln(writer, "ID\tPORT\tVISIBILITY\tLABEL\tOPEN URL"); err != nil {
		return err
	}
	for _, endpoint := range result.Endpoints {
		if _, err := fmt.Fprintf(writer, "%s\t%d\t%s\t%s\t%s\n", endpoint.ID, endpoint.Port, endpoint.Visibility, endpoint.Label, endpoint.OpenURL); err != nil {
			return err
		}
	}
	return writer.Flush()
}
