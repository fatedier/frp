package framework

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/onsi/ginkgo/v2"

	"github.com/fatedier/frp/test/e2e/pkg/process"
)

type processDiagnostic struct {
	role           string
	index          int
	binaryPath     string
	args           []string
	configPath     string
	renderedConfig string
	proc           *process.Process
	startErr       error
}

func configPathFromArgs(args []string) string {
	path, expectPath := "", false
	for _, arg := range args {
		switch {
		case arg == "--":
			return path
		case expectPath:
			path, expectPath = arg, false
		case arg == "-c" || arg == "--config":
			expectPath = true
		case strings.HasPrefix(arg, "--config="):
			path = strings.TrimPrefix(arg, "--config=")
		case strings.HasPrefix(arg, "-c") && len(arg) > 2:
			path = strings.TrimPrefix(arg[2:], "=")
		}
	}
	return path
}

func resolvedPath(path string) (string, error) {
	path, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	return filepath.Abs(path)
}

// Only snapshot CLI configs in the spec directory. Open through the directory
// root so a replaced symlink cannot redirect the read after validation.
func (f *Framework) configSnapshot(path string) string {
	if f.TempDirectory == "" || path == "" {
		return ""
	}
	dir, dirErr := resolvedPath(f.TempDirectory)
	path, pathErr := resolvedPath(path)
	if dirErr != nil || pathErr != nil {
		return ""
	}
	rel, err := filepath.Rel(dir, path)
	if err != nil || rel == "." || !filepath.IsLocal(rel) {
		return ""
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return ""
	}
	defer root.Close()
	info, err := root.Stat(rel)
	if err != nil || !info.Mode().IsRegular() {
		return ""
	}
	data, err := root.ReadFile(rel)
	if err != nil {
		return ""
	}
	return string(data)
}

func (f *Framework) isSpecFailed() bool {
	if f.specFailed != nil {
		return f.specFailed()
	}
	return ginkgo.CurrentSpecReport().Failed()
}

func (f *Framework) diagnosticWriter() io.Writer {
	if f.diagWriter != nil {
		return f.diagWriter
	}
	return ginkgo.GinkgoWriter
}

func (f *Framework) writeProcessDiagnostics(failed bool) {
	const specDiagnosticBudget = 256 << 10
	const budgetMarker = "\n[spec diagnostic budget exceeded]\n"

	reason := "spec failed"
	if !failed {
		reason = "debug"
	} else if TestContext.Debug {
		reason = "debug, spec failed"
	}

	var out bytes.Buffer
	fmt.Fprintf(&out, "=== E2E Process Diagnostics (%s) ===\n", reason)
	for _, d := range f.processDiagnostics {
		d.writeTo(&out)
		if out.Len() > specDiagnosticBudget {
			out.Truncate(headEnd(out.String(), specDiagnosticBudget-len(budgetMarker)))
			out.WriteString(budgetMarker)
			break
		}
	}
	_, _ = f.diagnosticWriter().Write(out.Bytes())
}

func (d processDiagnostic) writeTo(out *bytes.Buffer) {
	fmt.Fprintf(out, "--- %s #%d ---\nbinary: %s\nargs: %q\n", d.role, d.index, d.binaryPath, d.args)
	if d.configPath != "" {
		fmt.Fprintf(out, "config: %s\n", d.configPath)
	}
	fmt.Fprintf(out, "exit: exited=%t, exitErr=%v", d.proc.Exited(), d.proc.ExitErr())
	if d.startErr != nil {
		fmt.Fprintf(out, ", startErr=%v", d.startErr)
	}
	out.WriteByte('\n')
	if d.configPath != "" {
		fmt.Fprintf(out, "[config]\n%s\n", diagnosticExcerpt(d.renderedConfig, 12<<10, 4<<10))
	}
	fmt.Fprintf(out, "[stdout]\n%s\n", diagnosticExcerpt(d.proc.StdOutput(), 8<<10, 24<<10))
	fmt.Fprintf(out, "[stderr]\n%s\n", diagnosticExcerpt(d.proc.ErrorOutput(), 8<<10, 24<<10))
}

func headEnd(s string, end int) int {
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return end
}

func diagnosticExcerpt(s string, head, tail int) string {
	s = strings.ToValidUTF8(s, "\ufffd")
	if len(s) <= head+tail {
		return s
	}
	end := headEnd(s, head)
	start := len(s) - tail
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return fmt.Sprintf("%s\n... [truncated %d bytes] ...\n%s", s[:end], start-end, s[start:])
}
