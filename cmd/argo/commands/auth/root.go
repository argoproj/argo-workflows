package auth

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/argoproj/argo-workflows/v4/cmd/argo/commands/client"
)

func NewAuthCommand() *cobra.Command {
	command := &cobra.Command{
		Use:   "auth",
		Short: "manage authentication settings",
		RunE: func(cmd *cobra.Command, args []string) error {
			return cmd.Help()
		},
	}
	command.AddCommand(NewTokenCommand())
	command.AddCommand(NewLoginCommand())
	command.AddCommand(NewLogoutCommand())
	return command
}

func requireServerKey(subcommand string) (string, error) {
	if client.ArgoServerOpts.URL == "" {
		return "", fmt.Errorf("argo auth %s needs the Argo Server address: use --argo-server or set ARGO_SERVER", subcommand)
	}
	return client.ServerKey(), nil
}
