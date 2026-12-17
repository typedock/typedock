package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

// ExitError signals a specific process exit code for CLI commands.
// Convention: 0 = ok / noop, 1 = error, 2 = dry-run diff or check warnings.
type ExitError struct {
	Code int
	Err  error
}

func (e *ExitError) Error() string {
	if e == nil || e.Err == nil {
		return ""
	}
	return e.Err.Error()
}

func (e *ExitError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// ExitCode resolves the exit status for err (0 for nil, ExitError.Code if set, else 1).
func ExitCode(err error) int {
	if err == nil {
		return 0
	}
	var exitErr *ExitError
	if errors.As(err, &exitErr) {
		return exitErr.Code
	}
	return 1
}

// SplitGlobalAndCLIArgs separates process args preceding `-cli <cmd>` from the subcommand
// name and its dedicated arguments so subcommand FlagSets can parse arbitrary flags.
func SplitGlobalAndCLIArgs(args []string) (globalArgs []string, cliCmd string, cliArgs []string, hasCLI bool) {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "-cli" || arg == "--cli" {
			if i+1 < len(args) {
				return args[:i], args[i+1], args[i+2:], true
			}
			return args[:i], "", nil, true
		}
		if strings.HasPrefix(arg, "-cli=") {
			return args[:i], strings.TrimPrefix(arg, "-cli="), args[i+1:], true
		}
		if strings.HasPrefix(arg, "--cli=") {
			return args[:i], strings.TrimPrefix(arg, "--cli="), args[i+1:], true
		}
	}
	return args, "", nil, false
}

// WriteJSON encodes v as formatted JSON followed by a newline.
func WriteJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return fmt.Errorf("encode json: %w", err)
	}
	return nil
}
