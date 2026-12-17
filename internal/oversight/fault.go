package oversight

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"syscall"
)

// Fault is an error that is safe to show: it holds no path, model text or command output, as those can hold what Filter
// keeps out.
type Fault string

func (f Fault) Error() string { return string(f) }

// Fail is err as a Fault, what was being done and the error's class; nil for a nil err.
func Fail(doing string, err error) error {
	if err == nil {
		return nil
	}
	return Fault(doing + ": " + errorClass(err))
}

func errorClass(err error) string {
	var fault Fault
	var errno syscall.Errno
	var exit *exec.ExitError
	var joined interface{ Unwrap() []error }
	switch {
	case errors.As(err, &joined):
		var classes []string
		for _, e := range joined.Unwrap() {
			classes = append(classes, errorClass(e))
		}
		return strings.Join(classes, "; ")
	case errors.As(err, &fault):
		return fault.Error()
	case errors.Is(err, context.DeadlineExceeded):
		return "timed out"
	case errors.Is(err, context.Canceled):
		return "interrupted"
	case errors.Is(err, exec.ErrNotFound):
		return "program not found"
	case errors.As(err, &errno):
		return errno.Error()
	case errors.As(err, &exit):
		return exit.Error()
	}
	return "failed"
}
