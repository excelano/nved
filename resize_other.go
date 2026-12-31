// Author: David M. Anderson
// Built with AI assistance (Claude, Anthropic)

//go:build !windows

package main

import (
	"os"
	"os/signal"
	"syscall"
)

// watchResize reports each change of the terminal's size, which Unix signals.
func watchResize(resize chan<- struct{}) {
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGWINCH)
	go func() {
		for range signals {
			noteResize(resize)
		}
	}()
}
