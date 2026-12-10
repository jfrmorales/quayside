package deploylog

import (
	"os/signal"
	"syscall"
)

// IgnoreHangup makes the process survive a closed terminal or pipe so a
// deploy that was started from an SSH session finishes anyway.
//
// SIGHUP arrives when the controlling terminal goes away. SIGPIPE needs
// care: per the os/signal documentation, "If the program is not calling
// Notify for SIGPIPE, a write to a broken pipe on file descriptors 1 or 2
// (standard output or standard error) will cause the program to exit with a
// SIGPIPE signal." Ignoring the signal turns that into a plain EPIPE error
// from Write, which Log handles by dropping stdout while the log file keeps
// every line. (signal.Ignore counts as handling it: os/signal only applies
// the fatal default when SIGPIPE has no handler installed.)
func IgnoreHangup() {
	signal.Ignore(syscall.SIGHUP, syscall.SIGPIPE)
}
