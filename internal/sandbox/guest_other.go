//go:build !unix

package sandbox

import (
	"errors"
	"fmt"
	"io"
)

// Exec only runs inside a Linux container.
func Exec(_ []string, stderr io.Writer) int {
	fmt.Fprintln(stderr, "sandbox-exec runs only inside a sandbox")
	return 2
}

// Connect only runs inside a Linux container.
func Connect(string, io.Reader, io.Writer) error {
	return errors.New("sandbox-connect runs only inside a sandbox")
}
