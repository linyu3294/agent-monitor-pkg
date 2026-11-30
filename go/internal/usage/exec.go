// Command execution for the usage gatherers.
//
// Every command run here is a read-only status query owned by the CLI itself
// (`claude auth status`, `codewhale metrics`, `cursor-agent about`). Nothing
// in this package reads a credential file or calls a provider API, so a value
// the CLI does not compute locally is simply unknown.
package usage

import (
	"context"
	"errors"
	"os/exec"
	"strings"

	"github.com/agent-monitor/agent-monitor/internal/session"
)

// bin resolves the CLI binary for src, honoring a test override. A missing CLI
// returns "", which each gather treats as "nothing to report" rather than an
// error worth surfacing as a failure.
func (o Options) bin(src session.Source, def string) string {
	if b := o.Bins[src]; b != "" {
		return b
	}
	p, err := exec.LookPath(def)
	if err != nil {
		return ""
	}
	return p
}

// run executes bin with args and returns stdout, bounded by the options
// timeout.
//
// Some CLIs print their answer and exit non-zero (for example `claude auth
// status` when logged out), so a non-zero exit keeps whatever stdout was
// produced; only a completely empty result becomes an error.
func (o Options) run(ctx context.Context, bin string, args ...string) ([]byte, error) {
	if bin == "" {
		return nil, errors.New("binary not found")
	}
	ctx, cancel := context.WithTimeout(ctx, o.timeout())
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	out, err := cmd.Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			if len(out) > 0 {
				return out, nil
			}
			if msg := firstLine(string(ee.Stderr)); msg != "" {
				return nil, errors.New(msg)
			}
		}
		return nil, err
	}
	return out, nil
}

// firstLine returns the first non-empty line, trimmed — CLI errors carry the
// useful sentence first and a stack or usage dump after it.
func firstLine(s string) string {
	for _, line := range strings.Split(s, "\n") {
		if t := strings.TrimSpace(line); t != "" {
			return t
		}
	}
	return ""
}
