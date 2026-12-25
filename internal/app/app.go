// Package app is the command line: it installs, runs, updates and queries the
// local service.
package app

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"

	"tokenusage/internal/cliui"
	"tokenusage/internal/config"
	"tokenusage/internal/platform"
)

var (
	Version   = "1.2.0"
	Commit    = "dev"
	BuildDate = "unknown"
)

type CLI struct {
	Stdout io.Writer
	Stderr io.Writer
	locale cliui.Locale
}

// Run carries out one command and returns the process's exit code.
func (c CLI) Run(args []string) int {
	platform.SetPrivateUmask()
	language, args, err := extractLanguage(args)
	if err == nil {
		c.locale, err = cliui.Detect(language, os.Getenv("TOKEN_USAGE_LANG"), platform.UserLocale())
	}
	if err != nil {
		fmt.Fprintln(c.Stderr, cliui.English.Text("error.prefix"), err)
		return 2
	}
	// Without a command, or with only options, the dashboard is opened.
	command := "open"
	if len(args) > 0 {
		switch first := args[0]; {
		case first == "-h" || first == "--help":
			command = "help"
		case first == "-v" || first == "--version":
			command = "version"
		case !strings.HasPrefix(first, "-"):
			command, args = first, args[1:]
		}
	}
	switch command {
	case "open":
		err = c.open(args)
	case "serve":
		err = c.serve(args, false)
	case "daemon":
		err = c.serve(args, true)
	case "install":
		err = c.install(args)
	case "uninstall":
		err = c.uninstall(args)
	case "scan":
		err = c.scan(args)
	case "summary":
		err = c.summary(args)
	case "_apply-update":
		err = c.applyUpdate(args)
	case "doctor":
		err = c.doctor(args)
	case "config":
		err = c.config(args)
	case "version":
		fmt.Fprintf(c.Stdout, "token-usage %s (%s, %s) %s/%s\n", Version, Commit, BuildDate, runtime.GOOS, runtime.GOARCH)
	case "help":
		fmt.Fprintln(c.Stdout, c.tr("usage"))
	default:
		fmt.Fprintln(c.Stderr, c.tr("error.unknownCommand", command))
		fmt.Fprintln(c.Stderr)
		fmt.Fprintln(c.Stdout, c.tr("usage"))
		return 2
	}
	switch {
	case err == nil, errors.Is(err, flag.ErrHelp): // -h has printed the options
		return 0
	case command == "open" || command == "install":
		fmt.Fprintln(c.Stderr, c.tr("error.prefix"), err)
		c.pauseIfOwnConsole()
	default:
		fmt.Fprintln(c.Stderr, c.tr("error.prefix"), err)
	}
	return 1
}

// pauseIfOwnConsole keeps a console window opened by double-click on screen
// until the error has been read; in a terminal it returns at once.
func (c CLI) pauseIfOwnConsole() {
	if !platform.OwnsConsole() {
		return
	}
	fmt.Fprint(c.Stderr, c.tr("pause.close"))
	_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
}

func (c CLI) tr(key string, args ...any) string {
	return c.locale.Text(key, args...)
}

// flags are the options of one command, described on the error output.
func (c CLI) flags(command string) *flag.FlagSet {
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	flags.SetOutput(c.Stderr)
	return flags
}

func (c CLI) printJSON(value any) error {
	encoder := json.NewEncoder(c.Stdout)
	encoder.SetIndent("", "  ")
	encoder.SetEscapeHTML(false)
	return encoder.Encode(value)
}

func extractLanguage(args []string) (string, []string, error) {
	remaining := make([]string, 0, len(args))
	explicit := ""
	for index := 0; index < len(args); index++ {
		value, given := strings.CutPrefix(args[index], "--lang=")
		if args[index] == "--lang" {
			given = true
			value = ""
			if index++; index < len(args) {
				value = args[index]
			}
		}
		switch {
		case !given:
			remaining = append(remaining, args[index])
		case value == "":
			return "", nil, errors.New(cliui.English.Text("error.langMissing"))
		default:
			explicit = value
		}
	}
	return explicit, remaining, nil
}

func (c CLI) config(args []string) error {
	usage := c.tr("config.usage")
	flags := c.flags("config")
	flags.Usage = func() { fmt.Fprintln(c.Stderr, usage) }
	if err := flags.Parse(args); err != nil {
		return err
	}
	if args = flags.Args(); len(args) == 0 {
		return errors.New(usage)
	}
	if args[0] != "add-home" {
		return errors.New(c.tr("config.unknown", args[0]))
	}
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	if flags.NArg() != 1 {
		return errors.New(usage)
	}
	paths, err := config.ResolvePaths()
	if err != nil {
		return err
	}
	added, err := config.AddHome(paths, flags.Arg(0))
	if err != nil {
		return err
	}
	fmt.Fprintln(c.Stdout, c.tr("config.homeAdded"), added)
	fmt.Fprintln(c.Stdout, c.tr("config.scanHint"))
	return nil
}
