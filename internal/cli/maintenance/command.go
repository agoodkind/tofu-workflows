package maintenance

import (
	"encoding/base64"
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
	inspectArgs                    = 3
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
		Short: "Check plans and coordinate Terrakube maintenance",
	}
	check := &cobra.Command{
		Use:   "inspect <workspace> <policy-base64> <report|enforce>",
		Short: "Read a JSON plan from standard input",
		Args:  cobra.ExactArgs(inspectArgs),
		RunE: func(cmd *cobra.Command, args []string) error {
			raw, err := base64.StdEncoding.DecodeString(args[1])
			if err != nil || (args[2] != "report" && args[2] != "enforce") {
				return errInvalid
			}

			return inspect(raw, args[0], cmd.InOrStdin(), cmd.OutOrStdout(), args[2] == "enforce")
		},
	}
	root.AddCommand(check)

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
