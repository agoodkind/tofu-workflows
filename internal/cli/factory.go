package cli

import "log/slog"

// Factory carries shared dependencies across CLI subcommands.
type Factory struct {
	IOStreams *IOStreams
	Logger    *slog.Logger
}

// NewSystemFactory returns a Factory wired to process streams and the default
// logger.
//
// Subcommands receive this Factory in NewCmd so tests can substitute custom
// streams and loggers without changing command logic.
//
// Example: build a production factory and inspect its configured streams.
//
//	f := cli.NewSystemFactory()
//	fmt.Println(f.IOStreams != nil && f.Logger != nil) // true
func NewSystemFactory() *Factory {
	return &Factory{
		IOStreams: SystemIOStreams(),
		Logger:    slog.Default(),
	}
}
