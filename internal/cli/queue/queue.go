// Package queue wires the Terrakube queue command tree into the CLI factory.
package queue

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"time"

	"github.com/agoodkind/tofu-workflows/internal/cli"
	"github.com/agoodkind/tofu-workflows/internal/terrakubequeue"
	"github.com/agoodkind/tofu-workflows/internal/terrakubequeue/command"
	"github.com/sethvargo/go-githubactions"
	"github.com/spf13/cobra"
)

const (
	planPollInterval = 2 * time.Second
	jobPollInterval  = 15 * time.Second
	requestTimeout   = 30 * time.Second
)

// NewCmd builds the queue noun command wired to production Terrakube queue
// dependencies and the factory's IOStreams.
//
// Subcommands cover deployment advancement, matrix listing, change detection,
// commit submission, and pull request planning.
//
// Example: construct the queue command with buffered streams and print help.
//
//	var out bytes.Buffer
//	factory := &cli.Factory{IOStreams: &cli.IOStreams{In: strings.NewReader(""), Out: &out, Err: &out}}
//	cmd := queue.NewCmd(factory)
//	cmd.SetArgs([]string{"--help"})
//	err := cmd.Execute()
//	fmt.Println(err, strings.Contains(out.String(), "submit")) // <nil> true
func NewCmd(factory *cli.Factory) *cobra.Command {
	client := &http.Client{
		Timeout: requestTimeout,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	service := terrakubequeue.NewService(terrakubequeue.Dependencies{
		Environment: os.Getenv,
		Token:       githubactions.GetIDToken,
		HTTPClient:  client,
		Wait:        func(ctx context.Context) error { return waitForJob(ctx, jobPollInterval) },
		WaitPlan:    func(ctx context.Context) error { return waitForJob(ctx, planPollInterval) },
		Output:      factory.IOStreams.Out,
	})

	cmd := command.New(service)
	cmd.SetIn(factory.IOStreams.In)
	cmd.SetOut(factory.IOStreams.Out)
	cmd.SetErr(factory.IOStreams.Err)

	return cmd
}

func waitForJob(ctx context.Context, interval time.Duration) error {
	timer := time.NewTimer(interval)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		slog.WarnContext(ctx, "queue worker stopped polling", "err", ctx.Err())

		return fmt.Errorf("poll Terrakube job: %w", ctx.Err())
	case <-timer.C:
		return nil
	}
}
