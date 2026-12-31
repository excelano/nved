// Author: David M. Anderson
// Built with AI assistance (Claude, Anthropic)

package main

import (
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

type keyKind int

const (
	keyUnknown keyKind = iota
	keyRune            // a printable rune, in key.r
	keyEnter
	keyBackspace
	keyTab
	keyShiftTab
	keyEsc
	keyUp
	keyDown
	keyLeft
	keyRight
	keyHome
	keyEnd
	keyPageUp
	keyPageDown
	keyInsert
	keyDelete
	keyCtrlC
	keyCtrlS
	keyCtrlX
	keyCtrlU
	keyCtrlF
	keyCtrlR
	keyResize // not a key: the terminal changed size
)

type key struct {
	kind keyKind
	r    rune // valid when kind == keyRune
	ctrl bool // a Ctrl modifier rode along with a navigation key
}

// reader decodes terminal input into keys. A background goroutine reads the
// input source and feeds its bytes onto a channel; the decoder pulls from the
// channel one byte at a time. This keeps the decoder portable — distinguishing
// a bare Escape from an arrow's escape sequence is a channel receive with a
// timeout (see waitByte), not a platform-specific readiness poll. peek holds a
// single byte staged by waitByte but not yet consumed.
type reader struct {
	bytes chan byte
	peek  int // a pushed-back byte, or -1 when none

	// resize delivers a change of the terminal's size, read as a keyResize so
	// that it waits its turn between keys and never lands inside an escape
	// sequence. resized stays set until the size is next read.
	resize  chan struct{}
	resized bool
}

func newReader() *reader {
	rd := newReaderFrom(os.Stdin)
	rd.resize = make(chan struct{}, 1)
	watchResize(rd.resize)
	return rd
}

// noteResize reports a resize without waiting: one already pending covers it.
func noteResize(resize chan<- struct{}) {
	select {
	case resize <- struct{}{}:
	default:
	}
}

// newReaderFrom starts a reader over an arbitrary source (os.Stdin in normal
// use; a pipe in tests). The pump goroutine lives until the source reaches EOF,
// at which point it closes the channel and readByte reports end of input.
func newReaderFrom(in io.Reader) *reader {
	rd := &reader{bytes: make(chan byte, 1024), peek: -1}
	go rd.pump(in)
	return rd
}

func (rd *reader) pump(in io.Reader) {
	var buf [256]byte
	for {
		n, err := in.Read(buf[:])
		for _, b := range buf[:n] {
			rd.bytes <- b
		}
		if err != nil {
			close(rd.bytes)
			return
		}
	}
}

func (rd *reader) readByte() (byte, bool) {
	if rd.peek >= 0 {
		b := byte(rd.peek)
		rd.peek = -1
		return b, true
	}
	b, ok := <-rd.bytes
	return b, ok
}

// peekByte returns the byte waitByte staged, without consuming it, so readKey
// can look at the character after an ESC before deciding to parse a sequence.
func (rd *reader) peekByte() (byte, bool) {
	if rd.peek >= 0 {
		return byte(rd.peek), true
	}
	return 0, false
}

// escTimeout is how long readKey waits after a lone ESC for the rest of an
// escape sequence before deciding the ESC was the Escape key itself. A terminal
// sends an arrow's bytes back-to-back, so a gap this long means a real Escape.
const escTimeout = 50 * time.Millisecond

// waitByte reports whether a byte is available within d, staging it in peek if
// so. It is how readKey distinguishes a bare Escape from the lead byte of an
// arrow sequence that arrived a moment later.
func (rd *reader) waitByte(d time.Duration) bool {
	if rd.peek >= 0 {
		return true
	}
	select {
	case b, ok := <-rd.bytes:
		if !ok {
			return false
		}
		rd.peek = int(b)
		return true
	case <-time.After(d):
		return false
	}
}

// readKey returns the next decoded key. ok is false at end of input.
func (rd *reader) readKey() (key, bool) {
	if rd.peek < 0 {
		select {
		case <-rd.resize:
			rd.resized = true
			return key{kind: keyResize}, true
		case b, ok := <-rd.bytes:
			if !ok {
				return key{}, false
			}
			rd.peek = int(b)
		}
	}
	b, ok := rd.readByte()
	if !ok {
		return key{}, false
	}
	switch {
	case b == 0x1b: // ESC: sequence lead-in, or the bare Escape key
		if rd.waitByte(escTimeout) {
			if pb, _ := rd.peekByte(); pb == '[' {
				rd.readByte()
				return rd.readCSI(), true
			}
			if pb, _ := rd.peekByte(); pb == 'O' { // application-cursor arrows
				rd.readByte()
				return rd.readSS3(), true
			}
		}
		return key{kind: keyEsc}, true
	case b == '\r', b == '\n':
		return key{kind: keyEnter}, true
	case b == 0x7f, b == 0x08:
		return key{kind: keyBackspace}, true
	case b == '\t':
		return key{kind: keyTab}, true
	case b == 0x03:
		return key{kind: keyCtrlC}, true
	case b == 0x13:
		return key{kind: keyCtrlS}, true
	case b == 0x18:
		return key{kind: keyCtrlX}, true
	case b == 0x15:
		return key{kind: keyCtrlU}, true
	case b == 0x06:
		return key{kind: keyCtrlF}, true
	case b == 0x12:
		return key{kind: keyCtrlR}, true
	case b < 0x20:
		return key{kind: keyUnknown}, true
	case b < 0x80:
		return key{kind: keyRune, r: rune(b)}, true
	default:
		return rd.readUTF8(b), true
	}
}

// readCSI parses the body of an ESC [ … sequence (the leading ESC [ already
// consumed): parameter bytes terminated by a final byte in 0x40–0x7e.
func (rd *reader) readCSI() key {
	var params []byte
	for {
		b, ok := rd.readByte()
		if !ok {
			return key{kind: keyEsc}
		}
		if b >= 0x40 && b <= 0x7e {
			return classifyCSI(params, b)
		}
		params = append(params, b)
	}
}

// classifyCSI maps a parsed CSI sequence to a key. The modifier parameter is
// 1 + a bitmask (Shift 1, Alt 2, Ctrl 4), so a "5" second parameter means Ctrl.
func classifyCSI(params []byte, final byte) key {
	nums := parseParams(params)
	ctrl := false
	if len(nums) >= 2 {
		ctrl = (nums[1]-1)&4 != 0
	}
	switch final {
	case 'A':
		return key{kind: keyUp, ctrl: ctrl}
	case 'B':
		return key{kind: keyDown, ctrl: ctrl}
	case 'C':
		return key{kind: keyRight, ctrl: ctrl}
	case 'D':
		return key{kind: keyLeft, ctrl: ctrl}
	case 'H':
		return key{kind: keyHome, ctrl: ctrl}
	case 'F':
		return key{kind: keyEnd, ctrl: ctrl}
	case 'Z': // CSI Z — Shift-Tab (back-tab)
		return key{kind: keyShiftTab}
	case '~':
		n := 0
		if len(nums) >= 1 {
			n = nums[0]
		}
		switch n {
		case 2:
			return key{kind: keyInsert, ctrl: ctrl}
		case 3:
			return key{kind: keyDelete, ctrl: ctrl}
		case 5:
			return key{kind: keyPageUp, ctrl: ctrl}
		case 6:
			return key{kind: keyPageDown, ctrl: ctrl}
		}
	}
	return key{kind: keyUnknown}
}

// readSS3 parses ESC O <letter>, the application-cursor-mode arrow form some
// terminals send instead of ESC [ <letter>.
func (rd *reader) readSS3() key {
	b, ok := rd.readByte()
	if !ok {
		return key{kind: keyEsc}
	}
	switch b {
	case 'A':
		return key{kind: keyUp}
	case 'B':
		return key{kind: keyDown}
	case 'C':
		return key{kind: keyRight}
	case 'D':
		return key{kind: keyLeft}
	case 'H':
		return key{kind: keyHome}
	case 'F':
		return key{kind: keyEnd}
	}
	return key{kind: keyUnknown}
}

func parseParams(p []byte) []int {
	if len(p) == 0 {
		return nil
	}
	parts := strings.Split(string(p), ";")
	nums := make([]int, len(parts))
	for i, s := range parts {
		nums[i], _ = strconv.Atoi(s)
	}
	return nums
}

// readUTF8 gathers the continuation bytes of a multi-byte rune whose lead byte
// has already been read.
func (rd *reader) readUTF8(lead byte) key {
	var n int
	switch {
	case lead&0xe0 == 0xc0:
		n = 2
	case lead&0xf0 == 0xe0:
		n = 3
	case lead&0xf8 == 0xf0:
		n = 4
	default:
		return key{kind: keyUnknown} // stray continuation byte
	}
	bytes := make([]byte, 1, 4)
	bytes[0] = lead
	for len(bytes) < n {
		b, ok := rd.readByte()
		if !ok {
			break
		}
		bytes = append(bytes, b)
	}
	r, _ := utf8.DecodeRune(bytes)
	if r == utf8.RuneError {
		return key{kind: keyUnknown}
	}
	return key{kind: keyRune, r: r}
}

// readLine reads a plain line for a prompt (e.g. the filename ask), echoing as
// it goes. ok is false when cancelled with Ctrl+C or at end of input.
func readLine(rd *reader, prompt string) (string, bool) {
	line, end := readLineStopping(rd, prompt, nil)
	return line, end == keyEnter
}

// readLineStopping is readLine with extra terminators: any key kind in stop ends
// the line where Enter would, keeping what was typed, and the kind that ended it
// is returned — keyEnter for an ordinary line, keyCtrlC for a cancel, keyUnknown
// at end of input. An append reads its block through here so Ctrl+S and Ctrl+X
// can end it; the plain prompts pass no stop keys, which leaves those chords
// swallowed there as every other unhandled key is.
func readLineStopping(rd *reader, prompt string, stop []keyKind) (string, keyKind) {
	os.Stdout.WriteString(prompt)
	var line []rune
	for {
		k, ok := rd.readKey()
		if !ok {
			os.Stdout.WriteString("\r\n")
			return "", keyUnknown
		}
		if slices.Contains(stop, k.kind) {
			os.Stdout.WriteString("\r\n")
			return string(line), k.kind
		}
		switch k.kind {
		case keyCtrlC:
			os.Stdout.WriteString("\r\n")
			return "", keyCtrlC
		case keyEnter:
			os.Stdout.WriteString("\r\n")
			return string(line), keyEnter
		case keyBackspace:
			if len(line) > 0 {
				line = line[:len(line)-1]
				os.Stdout.WriteString("\b \b")
			}
		case keyRune:
			line = append(line, k.r)
			os.Stdout.WriteString(string(k.r))
		}
	}
}
