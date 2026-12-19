package cli

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/typedock/typedock/internal/state"
)

// RunApply executes `-cli apply -file <path> [-dry-run] [-json]`.
// Exit codes:
//   - 0: converged cleanly (apply succeeded or dry-run found no diff)
//   - 2: dry-run detected changes (CI drift check)
//   - 1: parse/validation/apply error
func RunApply(args []string, engine *state.Engine, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("apply", flag.ContinueOnError)
	fs.SetOutput(stderr)
	filePath := fs.String("file", "", "Path to declarative JSON state file (typedock/v1)")
	dryRun := fs.Bool("dry-run", false, "Compute diff without modifying the database")
	jsonOut := fs.Bool("json", false, "Emit machine-readable JSON output")
	if err := fs.Parse(args); err != nil {
		return &ExitError{Code: 1, Err: err}
	}

	path := strings.TrimSpace(*filePath)
	if path == "" && fs.NArg() > 0 {
		path = strings.TrimSpace(fs.Arg(0))
	}
	if path == "" {
		return &ExitError{Code: 1, Err: errors.New("apply requires -file <path>")}
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		return &ExitError{Code: 1, Err: fmt.Errorf("read state file %q: %w", path, err)}
	}
	doc, err := state.ParseDocument(raw)
	if err != nil {
		return &ExitError{Code: 1, Err: err}
	}

	baseDir := filepath.Dir(path)
	res, applyErr := engine.Apply(doc, baseDir, *dryRun)

	if res != nil {
		if *jsonOut {
			if err := WriteJSON(stdout, res); err != nil {
				return &ExitError{Code: 1, Err: err}
			}
		} else {
			if err := writeApplyText(stdout, res); err != nil {
				return &ExitError{Code: 1, Err: err}
			}
		}
	}

	if applyErr != nil {
		if *jsonOut {
			return &ExitError{Code: 1}
		}
		return &ExitError{Code: 1, Err: applyErr}
	}
	if *dryRun && res != nil && res.HasChanges {
		return &ExitError{Code: 2}
	}
	return nil
}

// RunExportState executes `-cli export-state [-out <path>] [-json]`.
func RunExportState(args []string, engine *state.Engine, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("export-state", flag.ContinueOnError)
	fs.SetOutput(stderr)
	outPath := fs.String("out", "", "Write exported JSON state to file instead of stdout")
	jsonOut := fs.Bool("json", true, "Emit JSON output (default true)")
	if err := fs.Parse(args); err != nil {
		return &ExitError{Code: 1, Err: err}
	}
	if !*jsonOut {
		return &ExitError{Code: 1, Err: errors.New("export-state supports JSON output only")}
	}

	omitsLocales, err := engine.ExportOmitsLocales()
	if err != nil {
		return &ExitError{Code: 1, Err: err}
	}
	if omitsLocales {
		if _, err := fmt.Fprintln(stderr, "Warning: typedock/v1 export includes only the default public language. Use a full backup to preserve translations."); err != nil {
			return &ExitError{Code: 1, Err: err}
		}
	}
	doc, err := engine.Export()
	if err != nil {
		return &ExitError{Code: 1, Err: err}
	}
	if target := strings.TrimSpace(*outPath); target != "" {
		if err := WritePrivateJSONFile(target, doc); err != nil {
			return &ExitError{Code: 1, Err: fmt.Errorf("write %q: %w", target, err)}
		}
		return nil
	}
	return WriteJSON(stdout, doc)
}

func writeApplyText(w io.Writer, res *state.Result) error {
	mode := "APPLY"
	if res.DryRun {
		mode = "DRY-RUN"
	}
	for _, c := range res.Changes {
		if c.Action == state.ActionError {
			if _, err := fmt.Fprintf(w, "[%s] error  %s/%s: %s\n", mode, c.Resource, c.Key, c.Error); err != nil {
				return err
			}
			continue
		}
		if _, err := fmt.Fprintf(w, "[%s] %-6s %s/%s\n", mode, c.Action, c.Resource, c.Key); err != nil {
			return err
		}
	}
	_, err := fmt.Fprintf(
		w,
		"Summary (%s): created=%d updated=%d deleted=%d noop=%d errors=%d\n",
		mode, res.Summary.Created, res.Summary.Updated, res.Summary.Deleted, res.Summary.Noop, res.Summary.Errors,
	)
	return err
}
