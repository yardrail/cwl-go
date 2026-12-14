// Command cwl-inspect parses a CWL document and dumps its resolved intermediate
// representation, for debugging pkg/salad and pkg/cwlcore.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/yardrail/cwl-go/cmd/internal/cwlcli"
	"github.com/yardrail/cwl-go/pkg/cwlcore"
	"github.com/yardrail/cwl-go/pkg/salad"
)

// toolName is how the tool names itself in its usage and version output.
const toolName = "cwl-inspect"

// Exit statuses.
const (
	exitFailure = 1
	exitUsage   = 2
)

// errUsage marks a command line that could not be understood.
var errUsage = errors.New("invalid command line")

func main() {
	args := os.Args
	if len(args) > 0 {
		args = args[1:]
	}

	err := run(args, os.Stdout, os.Stderr)
	if err == nil {
		return
	}

	if errors.Is(err, errUsage) {
		os.Exit(exitUsage)
	}

	os.Exit(exitFailure)
}

// run dumps one document's intermediate representation to stdout.
func run(args []string, stdout, stderr io.Writer) error {
	cfg, err := parseFlags(args, stderr)
	if err != nil {
		return err
	}

	if cfg.help {
		return nil
	}

	if cfg.version {
		fmt.Fprintln(stdout, cwlcli.VersionText(toolName))

		return nil
	}

	if cfg.document == "" {
		fmt.Fprint(stderr, usageText())

		return fmt.Errorf("%w: no document to inspect", errUsage)
	}

	loader, err := cfg.loader()
	if err != nil {
		fmt.Fprintf(stderr, "%s: %s\n", toolName, cwlcli.Explain(err))

		return err
	}

	value, err := cfg.stage.Inspect(cfg.document, loader)
	if err != nil {
		fmt.Fprintf(stderr, "%s: %s\n", cfg.document, cwlcli.Explain(err))

		return err
	}

	return cfg.format.Render(stdout, value)
}

// config is the parsed command line.
type config struct {
	// document is the path or URL to inspect.
	document string
	// stage selects which intermediate representation to dump.
	stage Stage
	// format selects the output encoding.
	format cwlcli.Format
	// enableExt accepts the extensions this implementation supports (cwltool:Loop).
	enableExt bool
	// version asks for the version banner instead of a dump.
	version bool
	// help records that the flag set already printed the usage message.
	help bool
}

// loader builds the loader the command line asks for: it reads file:// and http(s)://, and the
// enable-ext flag enables cwltool:Loop.
func (c *config) loader() (*cwlcore.Loader, error) {
	opts := []cwlcore.LoaderOption{cwlcore.WithFetcher(salad.NewDefaultFetcher())}
	if c.enableExt {
		opts = append(opts, cwlcore.WithExtensions(cwlcore.Loop()))
	}

	return cwlcore.NewLoader(opts...)
}

// parseFlags reads args into a config.
func parseFlags(args []string, stderr io.Writer) (*config, error) {
	cfg := &config{
		stage: StageTyped, format: cwlcli.FormatJSON, document: "", enableExt: false, version: false, help: false,
	}

	fs := flag.NewFlagSet(toolName, flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, usageText()) }

	fs.Var(&cfg.stage, "stage", "which representation to dump: "+Stages())
	fs.Var(&cfg.format, "format", "output encoding: "+cwlcli.Formats())
	fs.BoolVar(&cfg.enableExt, "enable-ext", false, "accept the cwltool:Loop extension on CWL v1.2 documents")
	fs.BoolVar(&cfg.version, "version", false, "print version information and exit")

	err := fs.Parse(args)
	if errors.Is(err, flag.ErrHelp) {
		cfg.help = true

		return cfg, nil
	}

	if err != nil {
		return nil, fmt.Errorf("%w: %w", errUsage, err)
	}

	if fs.NArg() > 1 {
		fmt.Fprint(stderr, usageText())

		return nil, fmt.Errorf("%w: %s inspects one document at a time, got %d", errUsage, toolName, fs.NArg())
	}

	cfg.document = fs.Arg(0)

	return cfg, nil
}
