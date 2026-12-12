//go:build unix

package jitbugs

import "syscall"

// quitSignal makes a stuck child print its goroutines before it exits.
var quitSignal = syscall.SIGQUIT
