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
	policyStrict                   = "strict"
	policyAdditive                 = "additive"
	modeReport                     = "report"
	modeEnforce                    = "enforce"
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

	var workspace, policyName, mode, safeUpdatesRaw string

	check := &cobra.Command{
		Use:   "inspect [flags]",
		Short: "Read a JSON plan from standard input",
		Args:  cobra.MaximumNArgs(inspectArgs),
		RunE: func(cmd *cobra.Command, args []string) error {
			hasFlags := workspace != "" || policyName != "" || mode != "" || safeUpdatesRaw != ""
			if len(args) == inspectArgs && !hasFlags {
				raw, err := base64.StdEncoding.DecodeString(args[1])
				if err != nil || (args[2] != modeReport && args[2] != modeEnforce) {
					return errInvalid
				}

				return inspect(
					raw,
					args[0],
					cmd.InOrStdin(),
					cmd.OutOrStdout(),
					args[2] == modeEnforce,
				)
			}

			if len(args) != 0 || (mode != modeReport && mode != modeEnforce) {
				return errInvalid
			}

			safeUpdates, err := parseSafeUpdates(safeUpdatesRaw)
			if err != nil {
				return err
			}

			return inspectGeneric(
				workspace,
				policyName,
				safeUpdates,
				cmd.InOrStdin(),
				cmd.OutOrStdout(),
				mode == modeEnforce,
			)
		},
	}
	check.Flags().StringVar(&workspace, "workspace", "", "Workspace name for maintenance output")
	check.Flags().StringVar(&policyName, "policy", "", "Generic policy mode: strict or additive")
	check.Flags().StringVar(&mode, "mode", "", "Execution mode: report or enforce")
	check.Flags().StringVar(
		&safeUpdatesRaw,
		"safe-updates",
		"",
		"Optional base64-encoded JSON map of resource types to allowed in-place update attributes",
	)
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
