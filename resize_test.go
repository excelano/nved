// Author: David M. Anderson
// Built with AI assistance (Claude, Anthropic)

package main

import (
	"io"
	"os"
	"strings"
	"testing"
)

// A test has no terminal, so a size read again is termSize's 80×24.

func resizeRepl(t *testing.T, w, h int, keys string) (*repl, *strings.Builder) {
	t.Helper()
	var drawn strings.Builder
	screen = &drawn
	t.Cleanup(func() { screen = os.Stdout })
	in, typed := io.Pipe()
	rd := newReaderFrom(in)
	rd.resize = make(chan struct{}, 1)
	go func() {
		io.WriteString(typed, keys)
		typed.Close()
	}()
	b := &buffer{lines: []string{strings.Repeat("word ", 20), "second", "third"}}
	r := &repl{b: b, rd: rd, termW: w, termH: h, wrap: true}
	r.last = &block{start: 1, count: 3}
	return r, &drawn
}

func TestResizeMidEditRedrawsAtTheNewSizeWithTheCursorInPlace(t *testing.T) {
	r, drawn := resizeRepl(t, 20, 10, "")
	e := &editor{r: r, start: 1, count: 3, cy: 1, cx: 3}
	noteResize(r.rd.resize)
	noteResize(r.rd.resize)
	k, ok := r.rd.readKey()
	if !ok || k.kind != keyResize {
		t.Fatalf("read %+v, %v", k, ok)
	}
	e.redrawResized()
	if r.termW != 80 || r.termH != 24 {
		t.Errorf("size is %dx%d", r.termW, r.termH)
	}
	if e.cy != 1 || e.cx != 3 {
		t.Errorf("the cursor moved to %d,%d", e.cy, e.cx)
	}
	got := drawn.String()
	if !strings.HasPrefix(got, csiHome+csiED) {
		t.Errorf("drawn over the old rows: %q", got)
	}
	// Two rows of the first line at 80 columns, then two one-row lines: from
	// below the block the cursor goes up two, to the second line.
	if row, col := e.physCursor(); row != 2 || col != 7 || !strings.HasSuffix(got, cuu(2)+cha(7)+csiShow) {
		t.Errorf("the cursor is at %d,%d after %q", row, col, got)
	}
}

func TestClimbAfterAResizeAtThePromptDrawsAtTheNewSize(t *testing.T) {
	r, drawn := resizeRepl(t, 20, 10, "\x03")
	r.rd.resized = true
	r.edit(key{kind: keyUp}, false)
	if r.termW != 80 || r.rd.resized {
		t.Errorf("width %d, still marked resized: %v", r.termW, r.rd.resized)
	}
	if !strings.Contains(drawn.String(), csiHome+csiED) {
		t.Error("climbed by the old size")
	}
}
