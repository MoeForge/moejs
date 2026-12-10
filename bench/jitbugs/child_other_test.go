//go:build !unix

package jitbugs

import "os"

// quitSignal: no SIGQUIT here, so a stuck child is killed without a dump.
var quitSignal = os.Kill
