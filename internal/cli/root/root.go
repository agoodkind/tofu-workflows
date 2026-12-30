// Package root builds and executes the top-level tofu-workflows Cobra command.
package root

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/agoodkind/tofu-workflows/internal/cli"
	"github.com/agoodkind/tofu-workflows/internal/cli/maintenance"
	"github.com/agoodkind/tofu-workflows/internal/cli/queue"
	"github.com/agoodkind/tofu-workflows/internal/cli/release"
	"github.com/agoodkind/tofu-workflows/internal/cli/workspace"
	"github.com/spf13/cobra"
)

// Run executes the tofu-workflows root command with signal handling and
// returns a process exit code.
//
// Errors returned by the executed command are written to the factory's error
// stream before returning exit code 1.
//
// Example: invoke Run from main to execute [os.Args] with process streams.
//
//	// In main():
//	code := root.Run()
//	fmt.Println(code) // 0 on success, 1 on failure
func Run() int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	factory := cli.NewSystemFactory()
	cmd := NewRoot(factory)

	if err := cmd.ExecuteContext(ctx); err != nil {
		_, _ = fmt.Fprintf(factory.IOStreams.Err, "Error: %v\n", err)

		return 1
	}

	return 0
}

// NewRoot constructs the top-level tofu-workflows Cobra command wired to the
// provided factory.
//
// The root command registers the queue, release, and workspace noun commands
// and disables Cobra's default completion command.
//
// Example: build the root command with buffered streams and print help.
//
//	var out bytes.Buffer
//	factory := &cli.Factory{IOStreams: &cli.IOStreams{In: strings.NewReader(""), Out: &out, Err: &out}}
//	cmd := root.NewRoot(factory)
//	cmd.SetArgs([]string{"--help"})
//	err := cmd.Execute()
//	fmt.Println(err, strings.Contains(out.String(), "workspace")) // <nil> true
func NewRoot(factory *cli.Factory) *cobra.Command {
	root := &cobra.Command{
		Use:   "tofu-workflows",
		Short: "Validate OpenTofu workspaces and manage Terrakube deployment queues",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return cmd.Help()
		},
		SilenceErrors: true,
	}
	root.CompletionOptions.DisableDefaultCmd = true
	root.SetIn(factory.IOStreams.In)
	root.SetOut(factory.IOStreams.Out)
	root.SetErr(factory.IOStreams.Err)

	root.AddCommand(
		maintenance.NewCmd(),
		queue.NewCmd(factory),
		release.NewCmd(factory),
		workspace.NewCmd(factory),
	)

	return root
}
