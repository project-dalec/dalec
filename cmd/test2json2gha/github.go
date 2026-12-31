package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"iter"
	"log/slog"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
)

const (
	groupHeader = "::group::"
	groupFooter = "::endgroup::\n"
)

// consoleFormatter writes annotations using the github actions console format
// It creates a group for each test.
// Note, the console format does not support nested groupings, so subtests are in their own group.
//
// See https://docs.github.com/en/actions/writing-workflows/choosing-what-your-workflow-does/workflow-commands-for-github-actions
type consoleFormatter struct {
	modName string
	verbose bool
}

func (c *consoleFormatter) FormatResults(results iter.Seq[*TestResult], out io.Writer) error {
	var rdrs []io.Reader

	for tr := range results {
		if tr.name == "" {
			continue
		}

		if !c.verbose && !tr.failed && !tr.timeout {
			// Skip non-failed tests if not verbose
			continue
		}

		pkg := strings.TrimPrefix(tr.pkg, c.modName)
		pkg = strings.TrimPrefix(pkg, "/")

		group := pkg
		if group != "" {
			group += "."
		}
		group += tr.name

		var hdr io.Reader = strings.NewReader(groupHeader + group + "\n")
		if tr.timeout {
			hdr = io.MultiReader(hdr, strings.NewReader("::warning::Test timed out\n"))
		}
		output := tr.Reader()
		footer := strings.NewReader(groupFooter)

		rdrs = append(rdrs, io.MultiReader(hdr, output, footer))
	}

	_, err := io.Copy(out, io.MultiReader(rdrs...))
	if err != nil {
		return fmt.Errorf("failed to write console results: %w", err)
	}
	return nil
}

type errorAnnotationFormatter struct{}

func (c *errorAnnotationFormatter) FormatResults(results iter.Seq[*TestResult], out io.Writer) error {
	if err := writeErrorAnnotations(results, out); err != nil {
		return fmt.Errorf("failed to write error annotations: %w", err)
	}
	return nil
}

func writeErrorAnnotations(results iter.Seq[*TestResult], out io.Writer) error {
	w := bufio.NewWriter(out)
	r := bufio.NewReader(nil)

	for tr := range results {
		if (!tr.failed && !tr.timeout) || tr.name == "" {
			continue
		}

		for _, span := range tr.errors {
			r.Reset(span.reader(tr.output))
			if err := writeMarkedError(w, r); err != nil {
				return err
			}
		}

		if err := writeDiagnostics(w, r, tr); err != nil {
			return err
		}
	}

	return w.Flush()
}

var (
	// GitHub Actions escapes command data and properties differently.
	annotationMessage = sync.OnceValue(func() *strings.Replacer {
		return strings.NewReplacer("%", "%25", "\r", "%0D", "\n", "%0A")
	})

	annotationProperty = sync.OnceValue(func() *strings.Replacer {
		return strings.NewReplacer("%", "%25", "\r", "%0D", "\n", "%0A", ":", "%3A", ",", "%2C")
	})

	// Match the call-site prefix printed by testing, including full paths.
	testOutputLocation = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile(`^ {4,}((?:[a-zA-Z]:[\\/])?[^:\r\n]+):([0-9]+): `)
	})
)

func writeMarkedError(w *bufio.Writer, r *bufio.Reader) error {
	// Read just the first line (or buffer-sized fragment) for the call site.
	// Reading from the whole span also handles a prefix split across events.
	chunk, readErr := r.ReadSlice('\n')
	file, line := getTestOutputLoc(chunk)
	if file == "" {
		if _, err := w.WriteString("::error::"); err != nil {
			return err
		}
	} else {
		if _, err := fmt.Fprintf(w, "::error file=%s,line=%d::", annotationProperty().Replace(file), line); err != nil {
			return err
		}
	}

	for {
		if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, bufio.ErrBufferFull) {
			return readErr
		}

		if _, err := annotationMessage().WriteString(w, string(chunk)); err != nil {
			return err
		}

		if errors.Is(readErr, io.EOF) {
			return w.WriteByte('\n')
		}

		chunk, readErr = r.ReadSlice('\n')
	}
}

// writeDiagnostics adds an unlocated annotation for panic traces, and for
// tests without marked errors also includes useful ordinary test log lines.
func writeDiagnostics(w *bufio.Writer, r *bufio.Reader, tr *TestResult) error {
	var started, panicTrace bool
	for _, span := range tr.logs {
		r.Reset(span.reader(tr.output))

		var keep, continuedLine bool
		for {
			chunk, readErr := r.ReadSlice('\n')
			if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, bufio.ErrBufferFull) {
				return readErr
			}

			if !continuedLine {
				panicTrace = panicTrace || bytes.HasPrefix(chunk, []byte("panic:"))
				keep = panicTrace
				if !keep && len(tr.errors) == 0 {
					file, _ := getTestOutputLoc(chunk)
					keep = strings.HasSuffix(file, "_test.go")
				}
			}

			if keep && len(chunk) != 0 {
				if !started {
					if _, err := w.WriteString("::error::"); err != nil {
						return err
					}
					started = true
				}
				if _, err := annotationMessage().WriteString(w, string(chunk)); err != nil {
					return err
				}
			}

			if errors.Is(readErr, io.EOF) {
				break
			}

			continuedLine = errors.Is(readErr, bufio.ErrBufferFull)
		}
	}

	if !started {
		if len(tr.errors) != 0 {
			return nil
		}
		if _, err := w.WriteString("::error::"); err != nil {
			return err
		}
		if _, err := annotationMessage().WriteString(w, tr.name); err != nil {
			return err
		}
	}

	return w.WriteByte('\n')
}

func getTestOutputLoc(s []byte) (file string, line int) {
	match := testOutputLocation().FindSubmatch(s)
	if match == nil {
		return "", 0
	}

	file = strings.TrimSpace(string(match[1]))
	line, err := strconv.Atoi(string(match[2]))
	if err != nil || line <= 0 || file == "" || file == "???" {
		return "", 0
	}

	return file, line
}

func getSummaryFile() io.WriteCloser {
	// https://docs.github.com/en/actions/writing-workflows/choosing-what-your-workflow-does/workflow-commands-for-github-actions#adding-a-job-summary
	v := os.Getenv("GITHUB_STEP_SUMMARY")
	if v == "" {
		return &nopWriteCloser{io.Discard}
	}

	f, err := os.OpenFile(v, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		slog.Error("Error opening step summary file", "error", err)
		return &nopWriteCloser{io.Discard}
	}
	return f
}
