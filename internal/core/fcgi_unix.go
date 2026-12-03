//go:build unix

package core

import (
	"errors"
	"os"
	"syscall"
)

// stdinIsListeningSocket reports whether FD 0 (stdin) is an unconnected listening
// socket per FastCGI Specification §2.2 (getpeername(0) == ENOTCONN).
// Connected sockets passed to CGI scripts by daemons such as LiteSpeed's lscgid
// (cgid.sock) succeed on getpeername and therefore return false.
func stdinIsListeningSocket() bool {
	fi, err := os.Stdin.Stat()
	if err != nil || (fi.Mode()&os.ModeSocket) == 0 {
		return false
	}
	return isListeningSocketFD(syscall.Stdin)
}

func isListeningSocketFD(fd int) bool {
	_, err := syscall.Getpeername(fd)
	return errors.Is(err, syscall.ENOTCONN)
}
