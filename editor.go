// Author: David M. Anderson
// Built with AI assistance (Claude, Anthropic)

package main

import (
	"fmt"
	"io"
	"os"
	"strconv"
	"unicode"
)

// screen is where the editor's raw bytes go. It is a variable so tests can
// redirect it to io.Discard instead of spraying escape codes at the terminal.
var screen io.Writer = os.Stdout

// out writes raw bytes to the terminal. Unlike emit it does NOT translate "\n"
// to "\r\n" — the editor emits cursor-control escapes and explicit "\r\n" pairs
// itself, and emit's rewrite would corrupt them.
func out(s string) { io.WriteString(screen, s) }

// ANSI controls. CUU/CUD move up/down n rows; CHA sets the absolute column
// (1-based); EL erases from the cursor to the end of the line; ED (csiED) erases
// from the cursor to the end of the screen. csiWrapOff/csiWrapOn disable and
// re-enable the terminal's own line wrap: the editor wraps long lines itself, so
// it turns the terminal's wrap off and emits its own "\r\n" breaks, which keeps
// the cursor math free of the terminal's deferred-wrap ("phantom column")
// quirk.
const (
	csiEL      = "\x1b[K"
	csiED      = "\x1b[J"
	csiHome    = "\x1b[H" // to the top left of the screen
	csiWrapOff = "\x1b[?7l"
	csiWrapOn  = "\x1b[?7h"
	csiHide    = "\x1b[?25l" // hide the cursor while a redraw walks it across rows
	csiShow    = "\x1b[?25h" // show it again once it is back at rest
)

func cuu(n int) string {
	if n <= 0 {
		return ""
	}
	return "\x1b[" + strconv.Itoa(n) + "A"
}

func cud(n int) string {
	if n <= 0 {
		return ""
	}
	return "\x1b[" + strconv.Itoa(n) + "B"
}

func cha(col int) string { return "\x1b[" + strconv.Itoa(col) + "G" }

// editor is one editing session over the most-recently-printed block. The block
// is the editable universe: edits never reach across its top or bottom edge into
// buffer lines that aren't on screen, which keeps the redraw self-contained and
// the cursor math honest.
//
// The cursor position is tracked logically as (cy, cx) — a 0-based row within
// the block and a 0-based rune index within that row's text. A logical line can
// wrap onto several physical terminal rows, so the mapping from (cy, cx) to a
// physical (row, column) goes through physCursor: it sums the wrapped heights of
// the lines above and then splits the cursor's cell offset by the terminal
// width. Every move is emitted relative to where the cursor already is, computed
// by taking physCursor before and after the change.
type editor struct {
	r     *repl
	start int // 1-based buffer line shown at the top of the block
	count int // number of logical lines the block currently shows
	cy    int // cursor row within the block, 0-based (logical line)
	cx    int // cursor column within the row, 0-based rune index

	// aligned is set when the block renders as DSV columns rather than raw text:
	// every line is one screen row (no wrap), cells pad to colW, and the cursor
	// steps over delimiters. colW is the block's column-width vector, recomputed
	// whenever the block's text changes. When aligned is false the editor is the
	// original raw, word-wrapped editor and colW is unused.
	aligned bool
	colW    []int

	// hscroll is the horizontal pan offset for the aligned view: the display column
	// (past the gutter) of the leftmost visible cell column. Aligned rows never
	// wrap, so a row wider than the terminal is windowed to [hscroll, hscroll+avail)
	// and the cursor pans it to stay in view. Zero (the default, reset every
	// climb-in) shows the left edge; the gutter is frozen and never pans.
	hscroll int

	// top is the vertical twin of hscroll: the 0-based line index of the first
	// logical line drawn at the top of the visible window, once the block has
	// grown taller than one screenful. A block never scrolls past its own edges
	// by growing the on-screen footprint — every repaint redraws the same fixed
	// physical rows in place — so scrolling top backward to reveal an earlier line
	// is exactly as valid as scrolling it forward; see scrollToCursor.
	top int

	// flash is set while a save confirmation occupies the header row; the next
	// key restores the normal header.
	flash bool
}

// editAction is what an editing session asks run() to do once it closes. Most
// keys keep editing and return nothing (actNone). Page-Up/Page-Down leave and
// page from the command row; Ctrl+X leaves and exits; an unnamed Ctrl+S leaves to
// be prompted for a file name. (A named Ctrl+S saves in place and does NOT leave,
// so it has no action here.) Ctrl+U whose edit is off-screen leaves with actUndo
// so run() can reprint it at the prompt. Routing exit, the unnamed save, and the
// off-screen undo back through run() keeps one dispatch path shared with the
// command line.
type editAction int

const (
	actNone editAction = iota
	actPageUp
	actPageDown
	actSave
	actExit
	actUndo // the undone edit lies outside this block — leave and reprint it
)

// edit runs an editing session, entered by a climb key pressed at the command
// line. It turns the terminal's own wrap off, repaints the block in our
// wrap-aware layout, edits, then restores the prompt and the terminal's wrap. It
// reuses the width printLines drew the block at (r.termW) rather than re-reading
// it, so the editor's layout matches what is already on screen, unless the
// terminal has been resized since: then what is on screen has been rewrapped by
// the terminal, and the block is drawn afresh. On return r.last reflects the
// block's (possibly changed) size.
func (r *repl) edit(climb key, toMatch bool) editAction {
	e := &editor{r: r, start: r.last.start, count: r.last.count, top: r.last.top}
	e.aligned = r.delim != 0
	if e.aligned {
		e.recomputeColW()
	}
	// The prompt sits directly below whatever was really drawn last time — the
	// visible window at the top just seeded, not necessarily the whole block, if
	// the block scrolled during a prior editing session. Snapshot that height
	// before the climb moves the cursor; scrollToCursor may re-scroll top for the
	// new cy once repaintAll runs, but this is still the right distance to climb
	// from, for the same reason repaintAll's own prePhysRow always is.
	prePhysRow := e.viewHeight()

	switch {
	case climb.kind == keyLeft:
		e.cy, e.cx = e.count-1, e.lineLen(e.count-1) // end of the last line
	case climb.kind == keyHome && climb.ctrl:
		e.cy, e.cx = 0, 0 // Ctrl+Home: first line
	default: // keyUp
		e.cy, e.cx = e.count-1, 0 // bottom line
	}

	// Climb-on-highlight: when this climb came off the armed `find next` seed and
	// the match sits in the block, land the cursor on the match instead of the
	// climbed edge — find then edit is one motion. Guarded by toMatch so an
	// ordinary climb never jumps to a stale search match.
	if toMatch && r.search != nil {
		if ml := r.search.line + 1; ml >= e.start && ml <= e.start+e.count-1 {
			e.cy, e.cx = ml-e.start, clamp(r.search.lo, 0, e.lineLen(ml-e.start))
		}
	}

	// Clear the prompt we're climbing out of and take over wrapping. repaintAll
	// climbs from prePhysRow, redraws the (possibly re-scrolled) window in our
	// layout, and lands the cursor at its target.
	out("\r" + csiEL)
	out(csiWrapOff)
	if r.rd.resized {
		e.redrawResized()
	} else {
		if e.windowed() {
			e.panToCursor() // a wide last line climbed into at its end starts panned into view
		}
		e.repaintAll(prePhysRow)
	}

	action := e.loop()

	// Drop to the command line directly below the visible window (not the whole
	// block — a scrolled block's lines above top were never drawn on screen),
	// clear it, and hand wrapping back to the terminal.
	curRow, _ := e.physCursor()
	out(cud(e.viewHeight()-curRow) + "\r" + csiEL)
	out(csiWrapOn)
	r.last = &block{start: e.start, count: e.count, top: e.top}
	return action
}

// loop reads and handles keys until the user leaves the editor, returning what
// run() should do next: nothing, or page in a direction (Page-Up/Down leave the
// editor and page from the command line).
func (e *editor) loop() editAction {
	for {
		k, ok := e.r.rd.readKey()
		if !ok {
			return actNone
		}
		if k.kind == keyResize {
			e.redrawResized() // redraws the header too, so nothing is left flashed
			e.flash = false
			continue
		}
		// A save confirmation flashed in the header is cleared on the next key,
		// restoring the live line counts.
		if e.flash {
			e.paintHeader(e.r.header(e.start, e.start+e.count-1))
			e.flash = false
		}
		switch k.kind {
		case keyCtrlC, keyEsc:
			return actNone
		case keyCtrlX:
			return actExit
		case keyCtrlS:
			if e.r.b.name == "" {
				return actSave // no file yet — drop to the prompt to name it
			}
			e.save()
		case keyLeft:
			switch {
			case k.ctrl && e.aligned:
				e.cellLeft()
			case k.ctrl:
				e.wordLeft()
			default:
				e.moveLeft()
			}
		case keyRight:
			switch {
			case k.ctrl && e.aligned:
				e.cellRight()
			case k.ctrl:
				e.wordRight()
			case e.cx < e.lineLen(e.cy):
				e.moveTo(e.cy, e.cx+1)
			case e.cy < e.count-1:
				e.moveTo(e.cy+1, 0) // wrap to start of next line
			default:
				return actNone // right past the last character leaves, mirroring Left entering there
			}
		case keyUp:
			switch {
			case e.cy == 0:
				// at the top row Up stays put, the mirror of Down leaving past the bottom
			case e.aligned:
				e.moveVertAligned(e.cy - 1)
			default:
				e.moveTo(e.cy-1, e.cx)
			}
		case keyDown:
			switch {
			case e.cy >= e.count-1:
				return actNone // down past the last line leaves, mirroring Up entering there
			case e.aligned:
				e.moveVertAligned(e.cy + 1)
			default:
				e.moveTo(e.cy+1, e.cx)
			}
		case keyPageUp:
			// Leave and page up, but only when there's a line above the block to
			// reach; otherwise ignore the key and stay, like Up at the top row.
			if e.start > 1 {
				return actPageUp
			}
		case keyPageDown:
			if e.start+e.count <= len(e.r.b.lines) {
				return actPageDown
			}
		case keyHome:
			if k.ctrl {
				e.moveTo(0, 0)
			} else {
				e.moveTo(e.cy, 0)
			}
		case keyEnd:
			if k.ctrl {
				e.moveTo(e.count-1, e.lineLen(e.count-1))
			} else {
				e.moveTo(e.cy, e.lineLen(e.cy))
			}
		case keyEnter:
			if !e.aligned { // splitting a row is structural — raw mode only
				e.splitLine()
			}
		case keyBackspace:
			e.backspace() // aligned: no-op at a row edge (guarded inside)
		case keyDelete:
			e.del()
		case keyCtrlU:
			if act := e.undo(); act != actNone {
				return act
			}
		case keyTab:
			if e.aligned {
				e.cellRight()
			} else {
				e.insert('\t')
			}
		case keyShiftTab:
			if e.aligned {
				e.cellLeft()
			}
		case keyRune:
			if e.aligned && k.r == e.r.delim && !e.inQuotedValue() {
				break // outside quotes the delimiter would add a column — structural, raw mode only
			}
			e.insert(k.r)
		}
	}
}

// --- geometry helpers ------------------------------------------------------

func (e *editor) lineIdx() int           { return e.start - 1 + e.cy }
func (e *editor) lineText(cy int) string { return e.r.b.lines[e.start-1+cy] }
func (e *editor) curLine() string        { return e.lineText(e.cy) }
func (e *editor) lineLen(cy int) int     { return len([]rune(e.lineText(cy))) }

// tw is the terminal width to wrap at, with a sane fallback so tests and a
// failed GetSize never divide by zero.
func (e *editor) tw() int {
	if e.r.termW <= 0 {
		return 80
	}
	return e.r.termW
}

// width is the gutter width, sized to the whole buffer's largest line number so
// columns stay put regardless of which range is on screen — the same rule the
// command-line printer uses.
func (e *editor) width() int { return len(strconv.Itoa(len(e.r.b.lines))) }

// availWidth is the number of columns left for text on a row once the gutter (or
// the equal-width continuation marker) is subtracted — the wrap width A. It is
// the same for the first and continuation rows, so wrapping is uniform.
func (e *editor) availWidth() int {
	a := e.tw() - (e.width() + 2)
	if a < 1 {
		a = 1
	}
	return a
}

// disp is the tab-expanded display runes of line cy — the units that wrap.
func (e *editor) disp(cy int) []rune { return []rune(expandTabs(e.lineText(cy))) }

// windowed reports whether the block renders one screen row per line, panning a
// too-wide row sideways under the cursor rather than wrapping it: the aligned DSV
// view, and plain text with wrap off. It is the editor's read of the repl's
// oneRowPerLine, the predicate that gates every hscroll path below.
func (e *editor) windowed() bool { return e.aligned || !e.r.wrap }

// physHeightOf is how many physical rows line cy occupies once word-wrapped — or
// exactly one when the view is windowed (aligned, or wrap off), where rows never
// wrap, which is what collapses the whole vertical half of the cursor math
// (lineTopRow becomes cy, blockHeight the line count).
func (e *editor) physHeightOf(cy int) int {
	if e.windowed() {
		return 1
	}
	return len(wrapRows(e.disp(cy), e.availWidth()))
}

// sticky reports whether a pinned column-header row floats above the block — only
// in aligned mode, with headers on, when line 1 has scrolled off the top. It adds
// one display row above the block that the editor must redraw and climb past.
func (e *editor) sticky() bool { return e.aligned && e.r.headers && e.start > 1 }

// headRows is how many rows sit above the block top that the editor manages: the
// faint status row always, plus the pinned column header when sticky.
func (e *editor) headRows() int {
	if e.sticky() {
		return 2
	}
	return 1
}

// inQuotedValue reports whether the cursor sits inside the quoted interior of its
// field — past the opening quote and before the closing one. There the delimiter
// is ordinary data (the comma in "a,b"), so typing it is a value edit, not a new
// column. Everywhere else in aligned mode the delimiter stays suppressed: with
// quotes off no field is ever quoted, and at a quote's own position the delimiter
// would land outside it and split the row. To put a delimiter into an unquoted
// cell, quote the cell first (type " at each end), then type inside.
func (e *editor) inQuotedValue() bool {
	if !e.r.quotes {
		return false
	}
	spans := e.alignedSpans(e.curLine())
	s := spans[fieldOf(spans, e.cx)]
	return s.quoted && e.cx > s.rawStart && e.cx < s.rawEnd
}

// alignedSpans is the editor's parse of one line: fieldSpansFallback, so a line
// that won't parse — a quote left transiently unbalanced mid-edit — shows as one
// raw cell instead of failing. That keeps the cursor math and the render alive
// while you type the second quote, never crashing and never losing the text.
func (e *editor) alignedSpans(text string) []fieldSpan {
	return fieldSpansFallback(text, e.r.delim, e.r.quotes)
}

// alignedCells is the raw cell text of one line, robust to an unparseable line the
// same way alignedSpans is — what the aligned editor renders and measures.
func (e *editor) alignedCells(text string) []string {
	spans := e.alignedSpans(text)
	rs := []rune(text)
	cells := make([]string, len(spans))
	for i, s := range spans {
		cells[i] = string(rs[s.rawStart:s.rawEnd])
	}
	return cells
}

// recomputeColW sizes the aligned columns over the whole block — plus the header
// line when it is pinned, so the floating header shares the body's grid. Widths
// are over the raw cell text, the same text the aligned editor renders and edits.
func (e *editor) recomputeColW() {
	rows := make([][]string, 0, e.count+1)
	if e.sticky() {
		rows = append(rows, e.alignedCells(e.r.b.lines[0]))
	}
	for j := 0; j < e.count; j++ {
		rows = append(rows, e.alignedCells(e.lineText(j)))
	}
	e.colW = colWidths(rows)
}

// lineTopRow is the physical row offset, from the top of the block, of the first
// row of logical line cy.
func (e *editor) lineTopRow(cy int) int {
	h := 0
	for j := 0; j < cy; j++ {
		h += e.physHeightOf(j)
	}
	return h
}

// blockHeight is the total physical height of the whole block once every line is
// wrapped — not just the visible window; see viewHeight for that.
func (e *editor) blockHeight() int { return e.lineTopRow(e.count) }

// viewTopRow is lineTopRow relative to the visible window's top (e.top) instead
// of the block's first line — the offset physCursor and the single-line redraw
// climb by once a block has scrolled.
func (e *editor) viewTopRow(cy int) int {
	return e.lineTopRow(cy) - e.lineTopRow(e.top)
}

// visibleBottom is the last line index that fits under top within one
// screenful, mirroring fillDown's read-only walk (page.go) but bounded by
// e.count — and, like visibleTail's read-only twin, always including top itself
// even if its own height alone overflows.
func (e *editor) visibleBottom() int {
	avail := e.r.availRows()
	used, bot := 0, e.top
	for j := e.top; j < e.count; j++ {
		h := e.physHeightOf(j)
		if j > e.top && used+h > avail {
			break
		}
		used += h
		bot = j
	}
	return bot
}

// viewHeight is the physical height of the currently visible window — what a
// repaint actually draws — as opposed to blockHeight's whole-block total.
func (e *editor) viewHeight() int {
	bot := e.visibleBottom()
	return e.viewTopRow(bot) + e.physHeightOf(bot)
}

// scrollToCursor keeps the cursor's line inside the visible window, the
// vertical twin of panToCursor: top never sits below cy, and steps forward just
// enough that cy's line fits within one screenful — always including cy itself
// even if its own height alone overflows (the same edge case visibleBottom
// accepts). When the whole block now fits without scrolling, top snaps back to
// 0, so a block that grew past one screenful and then shrank back below it is
// shown in full again rather than left showing a stale partial window. It
// reports whether top changed, the signal that a redraw must repaint the whole
// (possibly re-scrolled) window rather than hop the cursor in place.
func (e *editor) scrollToCursor() bool {
	old := e.top
	avail := e.r.availRows()
	if e.blockHeight() <= avail {
		e.top = 0
		return e.top != old
	}
	if e.top > e.cy {
		e.top = e.cy
	}
	for e.top < e.cy && e.lineTopRow(e.cy)-e.lineTopRow(e.top)+e.physHeightOf(e.cy) > avail {
		e.top++
	}
	return e.top != old
}

// physCursor maps the logical cursor (cy, cx) to its physical position: the row
// offset from the top of the VISIBLE WINDOW (top, not necessarily the block's
// first line) and the 1-based terminal column. It wraps the cursor's line, finds
// which wrapped row the cursor's visual column lands on, and offsets the column
// past the gutter. A cursor sitting just off the end of a row (past the wrap
// width, e.g. on a hanging break space) is clamped to the last terminal column.
func (e *editor) physCursor() (rowOff, chaCol int) {
	if e.windowed() {
		// One row per line, so the row offset is just cy less top; the column is the
		// cursor's visual column (aligned-grid or tab-expanded, per the view) less
		// the horizontal pan, past the gutter.
		chaCol = e.width() + 2 + e.curVisualCol() - e.hscroll + 1
		if chaCol > e.tw() {
			chaCol = e.tw()
		}
		return e.cy - e.top, chaCol
	}
	base := e.viewTopRow(e.cy)
	starts := wrapRows(e.disp(e.cy), e.availWidth())
	r, col := rowOf(starts, visualCol(e.curLine(), e.cx))
	chaCol = e.width() + 2 + col + 1
	if chaCol > e.tw() {
		chaCol = e.tw()
	}
	return base + r, chaCol
}

// --- movement --------------------------------------------------------------

// moveTo repositions the cursor to (cy, cx), clamping into range. No text
// changes, so physCursor computed before and after the change agree on the
// physical layout; the difference gives the relative row move, then an absolute
// column set. A move that carries the cursor outside the visible window scrolls
// it vertically (scrollToCursor) and/or, in a windowed view, pans it
// horizontally (panToCursor) instead — either re-windows every row, so it
// repaints in full rather than emitting a relative cursor hop. Both are checked
// unconditionally (not short-circuited) since either alone must still take
// effect when a repaint is already needed for the other.
func (e *editor) moveTo(cy, cx int) {
	cy = clamp(cy, 0, e.count-1)
	cx = clamp(cx, 0, e.lineLen(cy))
	oldRow, _ := e.physCursor()
	e.cy, e.cx = cy, cx
	scrolled := e.scrollToCursor()
	panned := e.windowed() && e.panToCursor()
	if scrolled || panned {
		e.repaintAll(oldRow)
		return
	}
	newRow, newCol := e.physCursor()
	out(cud(newRow - oldRow))
	out(cuu(oldRow - newRow))
	out(cha(newCol))
}

// curVisualCol is the cursor's on-screen column (0-based, past the gutter, before
// the horizontal pan is subtracted), read the way the current view lays text out:
// across the padded aligned grid in DSV mode, or the tab-expanded text in plain
// mode. It is the single coordinate both physCursor and panToCursor window by, so
// the two always agree on where the cursor sits.
func (e *editor) curVisualCol() int {
	if e.aligned {
		spans := e.alignedSpans(e.curLine())
		return alignedVisualCol(spans, e.colW, gapWidth(e.r.delim), e.cx)
	}
	return visualCol(e.curLine(), e.cx)
}

// panToCursor adjusts hscroll so the cursor stays in the visible window, keeping a
// one-column margin at each edge for the ‹ / › markers (so the cursor never lands
// under one). It reports whether hscroll changed — the signal to re-window the
// whole block. Windowed views only (aligned, or wrap off); the word-wrapping editor
// wraps instead of panning.
func (e *editor) panToCursor() bool {
	avail := e.availWidth()
	v := e.curVisualCol()
	old := e.hscroll
	if v < e.hscroll+1 {
		e.hscroll = v - 1
	} else if v > e.hscroll+avail-2 {
		e.hscroll = v - avail + 2
	}
	if e.hscroll < 0 {
		e.hscroll = 0
	}
	return e.hscroll != old
}

func (e *editor) moveLeft() {
	switch {
	case e.cx > 0:
		e.moveTo(e.cy, e.cx-1)
	case e.cy > 0:
		e.moveTo(e.cy-1, e.lineLen(e.cy-1)) // wrap to end of previous line
	}
}

// wordLeft moves the cursor to the start of the previous word — a navigation aid
// that skips by words instead of characters. At the start of a line it steps to
// the end of the previous line, mirroring moveLeft's line wrap.
func (e *editor) wordLeft() {
	t := prevWordStart([]rune(e.curLine()), e.cx)
	if t == e.cx && e.cy > 0 {
		e.moveTo(e.cy-1, e.lineLen(e.cy-1))
		return
	}
	e.moveTo(e.cy, t)
}

// wordRight moves the cursor to the start of the next word. At the end of a line
// it steps to the start of the next line. Unlike a plain Right past the last
// character it never leaves the editor — word skipping is navigation only.
func (e *editor) wordRight() {
	t := nextWordStart([]rune(e.curLine()), e.cx)
	if t == e.cx && e.cy < e.count-1 {
		e.moveTo(e.cy+1, 0)
		return
	}
	e.moveTo(e.cy, t)
}

// cellRight jumps the cursor to the start of the next cell — the aligned-mode
// reading of "skip by the meaningful unit", bound to both Ctrl+Right and Tab (Tab
// can't insert a literal tab here: in a TSV that tab is the delimiter). From the
// last cell it wraps to the start of the next row, mirroring wordRight at a line
// end; navigation only, it never leaves the editor.
func (e *editor) cellRight() {
	spans := e.alignedSpans(e.curLine())
	f := fieldOf(spans, e.cx)
	if f < len(spans)-1 {
		e.moveTo(e.cy, spans[f+1].rawStart)
		return
	}
	if e.cy < e.count-1 {
		e.moveTo(e.cy+1, 0)
	}
}

// cellLeft is the mirror, bound to Ctrl+Left and Shift-Tab: to the start of the
// current cell if the cursor is partway into it, otherwise to the start of the
// previous cell, wrapping to the end of the previous row at the first cell — the
// same shape as wordLeft.
func (e *editor) cellLeft() {
	spans := e.alignedSpans(e.curLine())
	f := fieldOf(spans, e.cx)
	switch {
	case e.cx > spans[f].rawStart:
		e.moveTo(e.cy, spans[f].rawStart)
	case f > 0:
		e.moveTo(e.cy, spans[f-1].rawStart)
	case e.cy > 0:
		e.moveTo(e.cy-1, e.lineLen(e.cy-1))
	}
}

// moveVertAligned is Up/Down in the aligned DSV view: it moves to logical line ty
// keeping the cursor in the same column (field) at the same offset within that
// cell, rather than at the same raw rune index. Raw offsets don't line up between
// rows — padding is display-only and an empty cell shifts every later field — so
// preserving the raw index drops the cursor into a neighbouring cell. The offset
// clamps to the target cell, and the field clamps to the target's last field when
// it is shorter, so a step into a ragged or empty row still lands sensibly.
func (e *editor) moveVertAligned(ty int) {
	spans := e.alignedSpans(e.curLine())
	f := fieldOf(spans, e.cx)
	off := e.cx - spans[f].rawStart

	dst := e.alignedSpans(e.lineText(ty))
	if f >= len(dst) {
		f = len(dst) - 1
	}
	s := dst[f]
	if cell := s.rawEnd - s.rawStart; off > cell {
		off = cell
	}
	e.moveTo(ty, s.rawStart+off)
}

// prevWordStart returns the index of the start of the word at or before i: it
// skips any whitespace immediately to the left, then the word characters before
// that. At i == 0 it returns 0, so the caller can tell movement stalled.
func prevWordStart(rs []rune, i int) int {
	for i > 0 && unicode.IsSpace(rs[i-1]) {
		i--
	}
	for i > 0 && !unicode.IsSpace(rs[i-1]) {
		i--
	}
	return i
}

// nextWordStart returns the index of the start of the next word after i: it
// skips the rest of the current word, then the whitespace following it. At the
// end of the slice it returns len(rs), so the caller can tell movement stalled.
func nextWordStart(rs []rune, i int) int {
	n := len(rs)
	for i < n && !unicode.IsSpace(rs[i]) {
		i++
	}
	for i < n && unicode.IsSpace(rs[i]) {
		i++
	}
	return i
}

// --- editing ---------------------------------------------------------------
//
// Each mutator changes the buffer, marks it modified, updates the cursor,
// records an inverse on the buffer's undo stack, and repaints. They are the
// single funnel every edit flows through. Before mutating they capture the
// cursor's physical row (prePhysRow), because after the edit the terminal cursor
// is still where it was while (cy, cx) already point at the new spot — the
// repaint needs the old physical row to climb back to the block. The inverse
// captures absolute buffer indices (idx is already one) plus the modified flag
// and the line/column the edit began at, so Ctrl+U restores the text and lands
// where the edit began whether the block is still on screen or not.

// finishCharEdit redraws after an in-line character edit. If the line's wrapped
// height is unchanged, only that line is rewritten in place; otherwise the lines
// below have shifted, so the whole block is repainted.
func (e *editor) finishCharEdit(prePhysRow, preH int) {
	if e.aligned {
		// A cell edit can change its column's width, which reflows every later
		// column on every row — a full repaint with a moving cursor. Recompute the
		// widths and compare: unchanged, and the cursor still in the visible window,
		// means only this one row's text moved, so the fast single-line redraw holds.
		// A width change or a pan re-windows every row, so repaint in full.
		old := e.colW
		e.recomputeColW()
		if sameWidths(old, e.colW) && !e.panToCursor() {
			e.redrawLine(prePhysRow)
		} else {
			e.repaintAll(prePhysRow)
		}
		return
	}
	if !e.r.wrap {
		// wrap off: one row per line with no columns to reflow, so the edit touches
		// only this row's text. A pan re-windows every row (repaint in full);
		// otherwise the fast single-line redraw holds.
		if e.panToCursor() {
			e.repaintAll(prePhysRow)
		} else {
			e.redrawLine(prePhysRow)
		}
		return
	}
	if e.physHeightOf(e.cy) == preH {
		e.redrawLine(prePhysRow)
	} else {
		e.repaintAll(prePhysRow)
	}
}

// sameWidths reports whether two column-width vectors are identical — the test for
// whether a cell edit reflowed the grid or stayed within its column.
func sameWidths(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// insert places a rune at the cursor and advances past it.
func (e *editor) insert(r rune) {
	idx := e.lineIdx()
	preCx, preMod := e.cx, e.r.b.modified
	prePhysRow, _ := e.physCursor()
	preH := e.physHeightOf(e.cy)
	rs := []rune(e.r.b.lines[idx])
	e.r.b.lines[idx] = string(spliceRune(rs, e.cx, r))
	e.r.b.modified = true
	e.cx++
	e.r.b.pushUndo(undoEntry{
		apply: func(b *buffer) {
			b.lines[idx] = string(deleteRune([]rune(b.lines[idx]), preCx))
			b.modified = preMod
		},
		line: idx, col: preCx,
	})
	e.finishCharEdit(prePhysRow, preH)
}

// splitLine breaks the current line at the cursor, dropping the tail to a new
// line below and landing the cursor at its start.
func (e *editor) splitLine() {
	idx := e.lineIdx()
	preCx, preMod := e.cx, e.r.b.modified
	prePhysRow, _ := e.physCursor()
	rs := []rune(e.curLine())
	left, right := string(rs[:e.cx]), string(rs[e.cx:])
	e.r.b.lines = insertLine(e.r.b.lines, idx+1, right)
	e.r.b.lines[idx] = left
	e.r.b.modified = true
	e.count++
	e.cy, e.cx = e.cy+1, 0
	e.r.b.pushUndo(undoEntry{
		apply: func(b *buffer) {
			b.lines[idx] += b.lines[idx+1]
			b.lines = removeLine(b.lines, idx+1)
			b.modified = preMod
		},
		line: idx, col: preCx, lineDelta: -1,
	})
	e.repaintAll(prePhysRow)
}

// backspace deletes the rune before the cursor, or — at the start of a line —
// joins the line onto the end of the previous one. It will not join across the
// top of the block.
func (e *editor) backspace() {
	idx := e.lineIdx()
	if e.aligned && e.cx == 0 {
		return // joining rows is a structural edit — do it in raw mode (dsv off)
	}
	if e.cx > 0 {
		preCx, preMod := e.cx, e.r.b.modified
		prePhysRow, _ := e.physCursor()
		preH := e.physHeightOf(e.cy)
		rs := []rune(e.r.b.lines[idx])
		gone := rs[e.cx-1]
		e.r.b.lines[idx] = string(deleteRune(rs, e.cx-1))
		e.r.b.modified = true
		e.cx--
		e.r.b.pushUndo(undoEntry{
			apply: func(b *buffer) {
				b.lines[idx] = string(spliceRune([]rune(b.lines[idx]), preCx-1, gone))
				b.modified = preMod
			},
			line: idx, col: preCx,
		})
		e.finishCharEdit(prePhysRow, preH)
		return
	}
	if e.cy == 0 {
		return // can't join past the top of the block
	}
	preMod := e.r.b.modified
	prePhysRow, _ := e.physCursor()
	joinAt := e.lineLen(e.cy - 1)
	e.r.b.lines[idx-1] += e.r.b.lines[idx]
	e.r.b.lines = removeLine(e.r.b.lines, idx)
	e.r.b.modified = true
	e.count--
	e.cy, e.cx = e.cy-1, joinAt
	e.r.b.pushUndo(undoEntry{
		apply: func(b *buffer) {
			rs := []rune(b.lines[idx-1])
			b.lines = insertLine(b.lines, idx, string(rs[joinAt:]))
			b.lines[idx-1] = string(rs[:joinAt])
			b.modified = preMod
		},
		line: idx, col: 0, lineDelta: 1,
	})
	e.repaintAll(prePhysRow)
}

// del deletes the rune under the cursor, or — at the end of a line — pulls the
// next line up onto this one. It will not join across the bottom of the block.
func (e *editor) del() {
	idx := e.lineIdx()
	rs := []rune(e.curLine())
	if e.aligned && e.cx >= len(rs) {
		return // pulling up the next row is a structural edit — raw mode only
	}
	if e.cx < len(rs) {
		preCx, preMod := e.cx, e.r.b.modified
		prePhysRow, _ := e.physCursor()
		preH := e.physHeightOf(e.cy)
		gone := rs[e.cx]
		e.r.b.lines[idx] = string(deleteRune(rs, e.cx))
		e.r.b.modified = true
		e.r.b.pushUndo(undoEntry{
			apply: func(b *buffer) {
				b.lines[idx] = string(spliceRune([]rune(b.lines[idx]), preCx, gone))
				b.modified = preMod
			},
			line: idx, col: preCx,
		})
		e.finishCharEdit(prePhysRow, preH)
		return
	}
	if e.cy == e.count-1 {
		return // can't pull from below the block
	}
	preCx, preMod := e.cx, e.r.b.modified // preCx == len(rs), the join point
	prePhysRow, _ := e.physCursor()
	e.r.b.lines[idx] += e.r.b.lines[idx+1]
	e.r.b.lines = removeLine(e.r.b.lines, idx+1)
	e.r.b.modified = true
	e.count--
	e.r.b.pushUndo(undoEntry{
		apply: func(b *buffer) {
			rs := []rune(b.lines[idx])
			b.lines = insertLine(b.lines, idx+1, string(rs[preCx:]))
			b.lines[idx] = string(rs[:preCx])
			b.modified = preMod
		},
		line: idx, col: preCx, lineDelta: 1,
	})
	e.repaintAll(prePhysRow)
}

// undo reverses the most recent edit. With the stack empty it does nothing
// (actNone). When the edit lies inside the block currently on screen — the
// common case, undoing what you just typed — it applies the inverse, resizes the
// block by the edit's line delta, restores the cursor, and repaints in place. A
// join-undo re-creates a line just past the block's bottom, so the in-block test
// allows for that growth. When the edit lies elsewhere (the stack outlived the
// block it was made in) it returns actUndo without popping, leaving the editor so
// run() can reprint the edit at the prompt — undo always reverses the last edit,
// wherever it was.
func (e *editor) undo() editAction {
	entry, ok := e.r.b.peekUndo()
	if !ok {
		return actNone
	}
	lo := e.start - 1
	hi := e.start - 1 + e.count - 1
	if entry.lineDelta > 0 {
		hi += entry.lineDelta
	}
	if entry.line < lo || entry.line > hi {
		return actUndo
	}
	if e.count+entry.lineDelta < 1 { // undo would shrink the block below one line
		return actUndo // hand off so the prompt path reprints it instead
	}
	e.r.b.popUndo()
	prePhysRow, _ := e.physCursor()
	entry.apply(e.r.b)
	e.count += entry.lineDelta
	e.cy = entry.line - (e.start - 1)
	e.cx = entry.col
	if e.aligned { // the restored text may re-size columns
		e.recomputeColW()
	}
	e.repaintAll(prePhysRow)
	return actNone
}

// save writes the buffer to disk without leaving the editor — Ctrl+S checkpoints
// in place — and flashes a confirmation in the header row, leaving the cursor
// where it is. It is only reached with a named buffer; an unnamed Ctrl+S returns
// actSave so run() can prompt for a name at the command line.
func (e *editor) save() {
	n, err := e.r.b.save()
	if err != nil {
		e.paintHeader(faint(fmt.Sprintf("nved: %v", err)))
	} else {
		e.paintHeader(faint(fmt.Sprintf("wrote %d lines to %s", n, e.r.b.name)))
	}
	e.flash = true
}

// paintHeader rewrites the faint header row above the block in place and returns
// the cursor to where it was, so a message can replace the header without
// repainting the block. The header sits one physical row above the block top —
// curRow+1 rows above the cursor.
func (e *editor) paintHeader(text string) {
	curRow, curCol := e.physCursor()
	out(csiHide)
	out(cuu(curRow+e.headRows()) + "\r" + csiEL + text)
	out(cud(curRow+e.headRows()) + cha(curCol))
	out(csiShow)
}

// --- redraw ----------------------------------------------------------------

// emitLine prints one logical buffer line as its physical rows, each row cleared
// first and rows separated by CRLF, ending with a CRLF so the cursor lands at
// the start of the row just below the printed line. The first row carries the
// line-number gutter, continuation rows the arrow marker; the
// text is word-wrapped to A columns by the same wrapRows the cursor math uses,
// so the row count always equals physHeightOf.
// hlLo/hlHi mark a display-column range to draw in reverse video — the search
// match on this line, in tab-expanded coordinates — or an empty range when this
// line holds no match. The highlight survives wrapping: each physical row picks
// out the slice of the range that falls on it.
func emitLine(w, num int, text string, A, hlLo, hlHi int) {
	disp := []rune(expandTabs(text))
	starts := wrapRows(disp, A)
	for r, s := range starts {
		end := len(disp)
		if r+1 < len(starts) {
			end = starts[r+1]
		}
		prefix := contPrefix(w)
		if r == 0 {
			prefix = gutterPrefix(w, num)
		}
		out("\r" + csiEL + prefix + highlightRange(disp[s:end], s, hlLo, hlHi) + "\r\n")
	}
}

// redrawLine rewrites just the current logical line in place — the fast path for
// a character edit that did not change the line's wrapped height, so the lines
// below it have not moved. prePhysRow is where the cursor physically sat before
// the edit; it climbs from there to the line's top, rewrites the line's rows,
// then drops to the cursor's new position.
func (e *editor) redrawLine(prePhysRow int) {
	lineTop := e.viewTopRow(e.cy)
	out(csiHide)
	out(cuu(prePhysRow - lineTop)) // up to the first row of this line
	if e.aligned {
		e.emitAligned(e.start+e.cy, e.curLine())
	} else {
		e.emitRaw(e.start+e.cy, e.curLine())
	}
	afterRow := lineTop + e.physHeightOf(e.cy)
	targetRow, targetCol := e.physCursor()
	out(cuu(afterRow-targetRow) + cha(targetCol))
	out(csiShow)
}

// repaintAll repaints the visible window after a structural or height-changing
// edit. It first calls scrollToCursor to settle top for the edit that just
// happened, so every caller gets a correctly re-scrolled window for free rather
// than having to remember to call it. prePhysRow is the cursor's physical row
// before the edit, relative to the OLD top; that is still the right distance to
// climb, because a block's on-screen footprint never moves — every repaint
// redraws the same fixed physical rows in place, just with a possibly different
// slice of logical lines, so it climbs from there past the window's top to the
// faint header row one line above it, rewrites the header (scoped to the lines
// actually shown, matching the read-only print's header) and every visible
// line, erases anything a now-shorter window left stranded below, then drops to
// the cursor. Because the rewrite ends with the cursor physically below the
// window, the final upward move is immune to any scroll it triggered.
func (e *editor) repaintAll(prePhysRow int) {
	e.scrollToCursor()
	bot := e.visibleBottom()
	out(csiHide)
	out(cuu(prePhysRow+e.headRows()) + "\r") // up past the window to the status row
	out(csiEL + e.r.header(e.start+e.top, e.start+bot) + "\r\n")
	if e.sticky() { // the pinned column header, redrawn so it tracks the grid
		e.emitAligned(1, e.r.b.lines[0])
	}
	for j := e.top; j <= bot; j++ {
		if e.aligned {
			e.emitAligned(e.start+j, e.lineText(j))
		} else {
			e.emitRaw(e.start+j, e.lineText(j))
		}
	}
	out(csiED) // erase the rows a shrink would otherwise strand
	targetRow, targetCol := e.physCursor()
	out(cuu(e.viewHeight()-targetRow) + cha(targetCol))
	out(csiShow)
}

// redrawResized draws the block for the terminal's new size, the cursor staying
// where it is in the text. A terminal rewraps what is already on it when its
// width changes, each in its own way, so where the old rows went is not known:
// the screen is cleared and the block drawn from the top of it.
func (e *editor) redrawResized() {
	e.r.refreshSize()
	if e.windowed() {
		e.panToCursor()
	}
	out(csiHome + csiED)
	e.repaintAll(-e.headRows())
}

// emitAligned prints one aligned row — buffer line num, rendered as its raw cells
// padded to the block grid — for the climbed-in DSV view. Line 1 is drawn faint
// as the column header, matching the command-line print path's emitWindowedRow.
func (e *editor) emitAligned(num int, text string) {
	dim := e.r.headers && num == 1
	aligned, sep := alignRow(e.alignedCells(text), e.colW, e.r.delim)
	// No search highlight while editing: once climbed in, the cursor is the locus.
	emitWindowedRow(e.width(), num, e.hscroll, e.availWidth(), aligned, sep, dim, 0, 0)
}

// emitRaw prints one raw (non-DSV) buffer line for the editor: word-wrapped onto
// continuation rows when wrap is on, or as a single hscroll-windowed row with ‹ / ›
// markers when wrap is off — the plain-text mirror of emitAligned. The tab-expanded
// text is windowed with a nil separator mask, since plain text has no delimiters to
// draw faint.
func (e *editor) emitRaw(num int, text string) {
	if e.r.wrap {
		emitLine(e.width(), num, text, e.availWidth(), 0, 0)
		return
	}
	emitWindowedRow(e.width(), num, e.hscroll, e.availWidth(), expandTabs(text), nil, false, 0, 0)
}

// --- rune-slice surgery ----------------------------------------------------
// Each builds a fresh slice rather than appending in place, to dodge the
// aliasing trap where append(s[:i], s[i:]...) overwrites the tail mid-copy.

func spliceRune(rs []rune, i int, r rune) []rune {
	out := make([]rune, 0, len(rs)+1)
	out = append(out, rs[:i]...)
	out = append(out, r)
	return append(out, rs[i:]...)
}

func deleteRune(rs []rune, i int) []rune {
	out := make([]rune, 0, len(rs)-1)
	out = append(out, rs[:i]...)
	return append(out, rs[i+1:]...)
}

func insertLine(lines []string, i int, s string) []string {
	lines = append(lines, "")
	copy(lines[i+1:], lines[i:])
	lines[i] = s
	return lines
}

func removeLine(lines []string, i int) []string {
	copy(lines[i:], lines[i+1:])
	return lines[:len(lines)-1]
}
