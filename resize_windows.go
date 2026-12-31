// Author: David M. Anderson
// Built with AI assistance (Claude, Anthropic)

//go:build windows

package main

import "time"

// watchResize reports each change of the console's size. Windows has no signal
// for it, and reports it only in input records nved does not read, so the size
// is looked at a few times a second.
func watchResize(resize chan<- struct{}) {
	go func() {
		w, h := termSize()
		for range time.Tick(200 * time.Millisecond) {
			if nw, nh := termSize(); nw != w || nh != h {
				w, h = nw, nh
				noteResize(resize)
			}
		}
	}()
}
