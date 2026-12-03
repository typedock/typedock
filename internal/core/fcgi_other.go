//go:build !unix

package core

import "os"

func stdinIsListeningSocket() bool {
	fi, err := os.Stdin.Stat()
	if err != nil {
		return false
	}
	return (fi.Mode() & os.ModeSocket) != 0
}
