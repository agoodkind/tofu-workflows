// Package maintenance coordinates offline Terrakube maintenance drains.
package maintenance

import (
	"errors"
	"os"

	"github.com/spf13/cobra"
)

type operation string

const (
	maintenanceRecordEnv           = "TERRAKUBE_MAINTENANCE_RECORD"
	verifiedChangeEnv              = "TERRAKUBE_VERIFIED_CHANGE"
	begin                operation = "begin"
	statusCommand        operation = "status"
	verify               operation = "verify"
	resume               operation = "resume"
)

var errRecordPath = errors.New(
	"set TERRAKUBE_MAINTENANCE_RECORD to a persistent path on the operator machine",
)

// NewCmd creates commands for operator maintenance.
//
// The operator controls admission from outside the cluster.
//
// Example: display the active maintenance record.
//
//	tofu-workflows maintenance status
func NewCmd() *cobra.Command {
	root := &cobra.Command{
		Use:   "maintenance",
		Short: "Coordinate offline Terrakube maintenance drains and verification",
	}

	for _, verb := range []operation{statusCommand, begin, verify, resume} {
		sub := &cobra.Command{
			Use:  string(verb),
			Args: cobra.NoArgs,
			RunE: func(cmd *cobra.Command, _ []string) error {
				path := os.Getenv(maintenanceRecordEnv)
				if path == "" {
					return errRecordPath
				}

				return operate(cmd.Context(), verb, path, cmd.OutOrStdout(), runTool)
			},
		}
		root.AddCommand(sub)
	}

	return root
}
