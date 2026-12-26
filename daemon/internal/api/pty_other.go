//go:build !linux

package api

import (
	"errors"
	"os"
	"os/exec"
)

// errTerminalPlatform says so plainly rather than pretending a shell opened. The client turns this
// into a terminal that shows the message, which is honest; a silently missing terminal is what the
// requirements audit called "worse than absent".
var errTerminalPlatform = errors.New("terminals are not supported on this platform")

func openPTY(int, int) (*os.File, string, error) { return nil, "", errTerminalPlatform }

func resizePTY(*os.File, int, int) error { return errTerminalPlatform }

func startTerminalChild2(_, _, _ string) (*exec.Cmd, error) { return nil, errTerminalPlatform }
