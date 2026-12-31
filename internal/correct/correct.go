// Package correct implements the Polish autocorrection state machine.
//
// The Corrector consumes raw key events (keycode + press/release/repeat)
// and maintains a small in-memory word buffer plus modifier state. That is
// all the ordinary-typing path does: no dictionary access, no allocation,
// no I/O. Only when a separator key commits a word does it consult the
// dictionary index, and then it may return a Plan — "send N backspaces,
// type S" — which the caller executes through an output backend.
//
// The package is deliberately free of evdev device access, uinput, and
// file I/O so the full pipeline is unit-testable with synthetic events.
package correct

import (
	"context"
	"strings"
	"sync/atomic"
	"unicode"
	"unicode/utf8"

	evdev "github.com/holoplot/go-evdev"

	"github.com/andresousadotpt/texpand/internal/fold"
	"github.com/andresousadotpt/texpand/internal/inputstate"
	"github.com/andresousadotpt/texpand/internal/keymap"
)

// KeyEvent is a single key event. Value: 0=release, 1=press, 2=repeat.
type KeyEvent struct {
	Code      evdev.EvCode
	Value     int32
	Modifiers inputstate.Modifiers
}

// Plan is a text edit for the output backend: delete Backspaces characters
// before the cursor, then type Type.
type Plan struct {
	Backspaces int
	Type       string
	Restore    string
	// SuffixRunes keeps already-typed text after the replacement. The writer
	// moves left by this many runes before deleting the word and restores the
	// cursor afterwards.
	SuffixRunes int
}

// Result is what handling one event produced.
type Result struct {
	// Plan, if non-nil, is a correction (or undo) to execute.
	Plan *Plan
	// Settle asks the caller to start a short, non-blocking settle timer.
	// Printable input renews the timer and extends the observed suffix;
	// ReleasePending returns the plan once input settles.
	Settle bool
	// Toggled is true when the toggle shortcut was pressed; the caller
	// flips the enabled state.
	Toggled bool
	// Undo is true when Plan reverts the previous correction.
	Undo bool
}

// Lookup is the dictionary interface the corrector queries at word
// boundaries. Implementations must be safe for use from the event loop
// goroutine and must not block.
type Lookup interface {
	// IsWord reports whether the lowercase ASCII word is already valid.
	IsWord(lower string) bool
	// Candidates appends the distinct diacritic candidates for the folded
	// key to buf and returns it.
	Candidates(folded string, buf []string) []string
}

// Options configures the corrector.
type Options struct {
	MinWordLength int // shorter words are never corrected (default 2)
	MaxWordLength int // longer words are never corrected (default 32)

	OnSpace   bool // correct when Space commits a word
	OnEnter   bool // correct when Enter commits a word
	OnTab     bool // correct when Tab commits a word
	OnPunct   bool // correct on . , ! ? : ;
	OnClosers bool // correct on ) ] } "

	Undo   bool // immediate Backspace reverts the last correction
	Toggle keymap.Shortcut

	// ShouldCorrect, if non-nil, is consulted at each word boundary; it
	// returns false when the active application is excluded. It must be
	// fast and non-blocking.
	ShouldCorrect func() bool

	// Focus, when present, supplies a lifetime for the current typing session.
	Focus func() context.Context
}

// DefaultOptions returns the conservative defaults.
func DefaultOptions() Options {
	return Options{
		MinWordLength: 2,
		MaxWordLength: 32,
		OnSpace:       true,
		OnPunct:       true,
		OnClosers:     true,
		Undo:          true,
	}
}

// undoState remembers the last correction while it is still revertible.
type undoState struct {
	active         bool
	waitingRelease bool
	typed          string // what the user had typed, with case
	emitted        string // corrected word currently visible on screen
	outRunes       int    // rune length of the corrected word we emitted
}

// Corrector is the autocorrection state machine. All methods except
// Enabled/SetEnabled must be called from a single goroutine (the event
// loop).
type Corrector struct {
	opts    Options
	enabled atomic.Bool
	lookup  Lookup
	focus   context.Context

	buf      []rune
	impure   bool // token contains non-letters (digits, '-', "'", ...)
	overflow bool

	// suppressed disables correction for the current word: set after
	// cursor movement, editing shortcuts, undo, or anything else that
	// makes the buffer an unreliable picture of the text on screen. It
	// clears when a boundary or a fresh word start is typed.
	suppressed bool

	modifiers inputstate.Modifiers

	undo    undoState
	candBuf []string

	// pending holds a correction that must not run yet. Gates: the separator
	// key still down (Left while held is ignored), Shift/AltGr (compositors
	// merge them into virtual typing), and Ctrl/Alt/Meta (Backspace would
	// become a shortcut). Separator/modifier key-up starts a settle interval;
	// printable key-downs extend the suffix, while unobservable edits drop it.
	pending     *Plan
	pendingUndo undoState
	heldSep     evdev.EvCode // non-zero while the gating separator is down
}

// New creates a Corrector. The dictionary can be attached later with
// SetLookup (it loads in the background at startup).
func New(opts Options) *Corrector {
	if opts.MinWordLength <= 0 {
		opts.MinWordLength = 2
	}
	if opts.MaxWordLength <= 0 {
		opts.MaxWordLength = 32
	}
	c := &Corrector{
		opts:    opts,
		buf:     make([]rune, 0, 64),
		candBuf: make([]string, 0, 8),
	}
	c.enabled.Store(true)
	return c
}

// SetLookup attaches the dictionary index. Must be called from the event
// loop goroutine.
func (c *Corrector) SetLookup(l Lookup) { c.lookup = l }

// SetOptions replaces the options (config hot-reload) and invalidates the
// current word. Enabled state and the dictionary are preserved. Must be
// called from the event loop goroutine.
func (c *Corrector) SetOptions(opts Options) {
	if opts.MinWordLength <= 0 {
		opts.MinWordLength = 2
	}
	if opts.MaxWordLength <= 0 {
		opts.MaxWordLength = 32
	}
	c.opts = opts
	c.Invalidate()
}

// Ready reports whether a dictionary is attached.
func (c *Corrector) Ready() bool { return c.lookup != nil }

// Enabled reports whether autocorrection is on. Safe from any goroutine.
func (c *Corrector) Enabled() bool { return c.enabled.Load() }

// SetEnabled turns autocorrection on or off. Safe from any goroutine.
func (c *Corrector) SetEnabled(v bool) { c.enabled.Store(v) }

// Focus returns the lifetime captured by HandleEvent, never a new window's
// lifetime. The writer uses it even if focus changes after a plan was made.
func (c *Corrector) Focus() context.Context {
	if c.focus == nil {
		return context.Background()
	}
	return c.focus
}

// Reset clears all transient typing state (keyboard hotplug, external
// text expansion, etc.). Modifier *held* state is cleared too, matching
// the expander's behaviour on device changes.
func (c *Corrector) Reset() {
	c.clearWord()
	c.suppressed = false
	c.undo = undoState{}
	c.clearPending()
	c.modifiers = inputstate.Modifiers{Caps: c.modifiers.Caps}
}

// Invalidate marks the current word as unreliable (e.g. the expander just
// rewrote text) without touching modifier state.
func (c *Corrector) Invalidate() {
	c.clearWord()
	c.suppressed = true
	c.undo = undoState{}
	c.clearPending()
}

func (c *Corrector) clearPending() {
	c.pending = nil
	c.pendingUndo = undoState{}
	c.heldSep = 0
}

func (c *Corrector) clearWord() {
	c.buf = c.buf[:0]
	c.impure = false
	c.overflow = false
}

func (c *Corrector) pendingBlocked() bool {
	if c.pending == nil || c.heldSep != 0 ||
		c.modifiers.Shift || c.modifiers.AltGr ||
		c.modifiers.Ctrl || c.modifiers.Alt || c.modifiers.Meta {
		return true
	}
	return false
}

// maybeReleasePending emits Enter/Tab corrections immediately once every
// dangerous modifier is up. Suffix-preserving edits first ask the caller for
// a non-blocking settle interval so following text can be counted.
func (c *Corrector) maybeReleasePending() Result {
	if c.pendingBlocked() {
		return Result{}
	}
	if c.pending.SuffixRunes > 0 {
		return Result{Settle: true}
	}
	return c.ReleasePending()
}

// ReleasePending emits a correction after the caller's settle timer fires.
// Printable input is preserved through SuffixRunes; shortcuts, navigation,
// and Backspace clear pending before this method can return it.
func (c *Corrector) ReleasePending() Result {
	if c.Focus().Err() != nil || !c.Enabled() {
		c.Reset()
		return Result{}
	}
	if c.pendingBlocked() {
		return Result{}
	}
	plan := c.pending
	if plan.SuffixRunes == 1 {
		c.undo = c.pendingUndo
	} else {
		// Immediate Backspace only means "undo correction" while the cursor is
		// directly after the one separator that triggered it. Once additional
		// suffix text exists, Backspace edits that suffix instead.
		c.undo.active = false
	}
	c.clearPending()
	return Result{Plan: plan}
}

// separator returns the committed separator rune and whether correction
// is enabled for it, for a key that ends a word. ok is false when the key
// is not a word boundary.
func (c *Corrector) separator(code evdev.EvCode, ch rune, hasChar bool) (sep rune, correct bool, ok bool) {
	switch code {
	case evdev.KEY_ENTER, evdev.KEY_KPENTER:
		return '\n', c.opts.OnEnter, true
	case evdev.KEY_TAB:
		return '\t', c.opts.OnTab, true
	}
	if !hasChar {
		return 0, false, false
	}
	switch ch {
	case ' ':
		return ch, c.opts.OnSpace, true
	case '.', ',', '!', '?', ':', ';':
		return ch, c.opts.OnPunct, true
	case ')', ']', '}', '"':
		return ch, c.opts.OnClosers, true
	}
	return 0, false, false
}

// HandleEvent processes one key event. The ordinary-typing path (letters,
// modifiers) performs no allocation and no dictionary access.
func (c *Corrector) HandleEvent(ev KeyEvent) Result {
	// Only the event loop mutates typing state. A DBus callback can cancel
	// the lifetime concurrently, including while a timer or output is running.
	if c.opts.Focus != nil && (c.focus == nil || c.focus.Err() != nil) {
		c.Reset()
		c.focus = c.opts.Focus()
	}
	c.modifiers = ev.Modifiers
	if c.undo.waitingRelease {
		if ev.Code == evdev.KEY_BACKSPACE && ev.Value == 0 {
			u := c.undo
			c.Invalidate()
			if !c.Enabled() || c.modifiers.Ctrl || c.modifiers.Alt || c.modifiers.Meta || c.modifiers.Shift || c.modifiers.AltGr {
				return Result{}
			}
			c.buf = append(c.buf, []rune(u.typed)...)
			return Result{Plan: &Plan{Backspaces: u.outRunes, Type: u.typed, Restore: u.emitted}, Undo: true}
		}
		if ev.Value != 0 {
			// A repeat, another key or a shortcut makes the edit unsafe.
			c.Invalidate()
		}
	}
	// Modifier state tracks presses and releases.
	switch ev.Code {
	case evdev.KEY_LEFTSHIFT, evdev.KEY_RIGHTSHIFT:
		return c.maybeReleasePending()
	case evdev.KEY_LEFTCTRL, evdev.KEY_RIGHTCTRL:
		// A shortcut chord: drop any deferred correction so releasing Space
		// cannot emit Backspaces under Ctrl (Ctrl+Backspace deletes a word).
		if ev.Value != 0 {
			c.clearPending()
		}
		return Result{}
	case evdev.KEY_LEFTALT:
		if ev.Value != 0 {
			c.clearPending()
		}
		return Result{}
	case evdev.KEY_RIGHTALT: // AltGr on the Polish Programmer layout
		return c.maybeReleasePending()
	case evdev.KEY_LEFTMETA, evdev.KEY_RIGHTMETA:
		if ev.Value != 0 {
			c.clearPending()
		}
		return Result{}
	}

	if ev.Value == 0 {
		if c.pending != nil && c.heldSep != 0 && ev.Code == c.heldSep {
			c.heldSep = 0
			return c.maybeReleasePending()
		}
		return Result{}
	}

	if ev.Code == evdev.KEY_CAPSLOCK {
		return c.maybeReleasePending()
	}

	// The toggle shortcut works even while disabled.
	if ev.Value == 1 && !c.opts.Toggle.IsZero() && ev.Code == c.opts.Toggle.Code &&
		c.modifiers.Ctrl == c.opts.Toggle.Ctrl && c.modifiers.Alt == c.opts.Toggle.Alt &&
		c.modifiers.Shift == c.opts.Toggle.Shift && c.modifiers.Meta == c.opts.Toggle.Meta {
		c.Invalidate()
		return Result{Toggled: true}
	}

	if !c.enabled.Load() {
		c.clearPending()
		if len(c.buf) > 0 || c.suppressed || c.undo.active {
			c.clearWord()
			c.suppressed = false
			c.undo.active = false
		}
		return Result{}
	}

	kc, hasChar := keymap.Chars[ev.Code]
	var ch rune
	typedRunes := 0
	if hasChar {
		s := kc.Normal
		if c.modifiers.Shift {
			s = kc.Shifted
		}
		ch, _ = utf8.DecodeRuneInString(s)
		typedRunes = utf8.RuneCountInString(s)
	} else if ev.Code == evdev.KEY_ENTER || ev.Code == evdev.KEY_KPENTER || ev.Code == evdev.KEY_TAB {
		typedRunes = 1
	}

	// A chord with Ctrl/Alt/Super is a shortcut, not text: whatever it
	// did (paste, delete-word, switch tab...) the buffer no longer
	// reflects the screen.
	if c.modifiers.Ctrl || c.modifiers.Alt || c.modifiers.Meta {
		c.clearPending()
		c.clearWord()
		c.suppressed = true
		c.undo.active = false
		return Result{}
	}

	if ev.Code == evdev.KEY_BACKSPACE {
		// Backspace changes or removes the suffix in a way that may expose
		// unobserved text. Keep the conservative editing/undo path instead of
		// trying to apply an older correction around it.
		c.clearPending()
		if c.undo.active && ev.Value == 1 {
			// KWin can coalesce virtual Backspaces while the physical
			// key deleting the separator is down. Wait for its release.
			c.undo.waitingRelease = true
			return Result{}
		}
		c.undo.active = false
		if len(c.buf) > 0 {
			c.buf = c.buf[:len(c.buf)-1]
			// Do not clear suppressed here: emptying a temporary typed token
			// can leave the cursor back in text we never observed (e.g.
			// Backspace into existing text, type a letter, delete it).
			// Suppression lifts on a real boundary or Reset/openers.
		} else {
			// Deleting into text we did not observe.
			c.suppressed = true
		}
		return Result{}
	}

	// Any key other than Backspace commits the previous correction.
	c.undo.active = false

	if c.pending != nil {
		if ev.Code == evdev.KEY_TAB {
			// Tab can move to a different field in the same top-level
			// window. Never extend an older replacement across that boundary.
			c.clearPending()
		} else if c.pending.SuffixRunes == 0 {
			// Enter/Tab plans delete and retype their separator, so they cannot
			// safely survive text typed after them.
			c.clearPending()
		} else if typedRunes > 0 {
			// The focused application has already received these runes. Keep
			// them in place by moving over the whole observed suffix when the
			// deferred correction is eventually applied.
			c.pending.SuffixRunes += typedRunes
			if _, _, boundary := c.separator(ev.Code, ch, hasChar); boundary {
				// Cursor motion can be ignored while a separator is physically
				// held, including a later boundary in the tracked suffix.
				c.heldSep = ev.Code
			}
		}
	}

	// Word boundary?
	if sep, correctHere, ok := c.separator(ev.Code, ch, hasChar); ok {
		return c.commitWord(correctHere, sep, ev.Code)
	}

	// AltGr diacritics: the user typed a Polish letter directly.
	if c.modifiers.AltGr {
		if lower, ok := keymap.AltGr[ev.Code]; ok {
			r := lower
			if c.modifiers.Shift != c.modifiers.Caps {
				r = unicode.ToUpper(r)
			}
			c.appendRune(r, true)
			return c.maybeReleasePending()
		}
		// AltGr chord we do not understand (e.g. AltGr+u = € on some
		// layouts): the buffer no longer matches the screen.
		c.clearWord()
		c.suppressed = true
		return c.maybeReleasePending()
	}

	if hasChar {
		if ch >= 'a' && ch <= 'z' {
			if c.modifiers.Caps != c.modifiers.Shift {
				ch = unicode.ToUpper(ch)
			}
			c.appendRune(ch, true)
			return c.maybeReleasePending()
		}
		if ch >= 'A' && ch <= 'Z' {
			if c.modifiers.Caps {
				ch = unicode.ToLower(ch)
			}
			c.appendRune(ch, true)
			return c.maybeReleasePending()
		}
		switch ch {
		case '(', '[', '{':
			// Openers start a fresh word context.
			c.clearWord()
			c.suppressed = false
			return c.maybeReleasePending()
		}
		// Every other printable character (digits, '-', "'", '/', '@',
		// ...) joins the token but marks it uncorrectable: identifiers,
		// paths, e-mails, contractions and hyphenated compounds are
		// never rewritten.
		c.appendRune(ch, false)
		return c.maybeReleasePending()
	}

	// Unknown or navigation key (arrows, Home/End, Delete, F-keys,
	// keypad...): the cursor may have moved — the buffer is unreliable.
	c.clearPending()
	c.clearWord()
	c.suppressed = true
	return Result{}
}

func (c *Corrector) appendRune(r rune, pure bool) {
	if !pure {
		c.impure = true
	}
	if len(c.buf) >= cap(c.buf) {
		// Never grow: an over-long token is not correctable anyway.
		c.overflow = true
		return
	}
	c.buf = append(c.buf, r)
}

// commitWord handles a word boundary: possibly produce a correction plan,
// then reset per-word state.
func (c *Corrector) commitWord(correctHere bool, sep rune, sepCode evdev.EvCode) Result {
	word := c.buf
	suppressed := c.suppressed
	impure := c.impure || c.overflow

	defer func() {
		c.clearWord()
		c.suppressed = false
	}()

	if c.pending != nil {
		// Preserve the older correction and its now-known suffix. A second
		// correction is intentionally skipped until the first edit is emitted;
		// overwriting it would lose the original word's dictionary decision.
		return c.maybeReleasePending()
	}

	if !correctHere || suppressed || impure {
		return Result{}
	}
	if len(word) < c.opts.MinWordLength || len(word) > c.opts.MaxWordLength {
		return Result{}
	}
	if c.lookup == nil {
		return Result{}
	}
	if c.opts.ShouldCorrect != nil && !c.opts.ShouldCorrect() {
		return Result{}
	}

	typed := string(word)
	lower := strings.ToLower(typed)

	// 1. Words already containing diacritics are left alone.
	if fold.HasDiacritics(lower) {
		return Result{}
	}
	if !fold.IsASCIILetters(lower) {
		return Result{}
	}
	// 2. Words that are already valid are left alone.
	if c.lookup.IsWord(lower) {
		return Result{}
	}
	// 3. Exactly one distinct candidate.
	c.candBuf = c.candBuf[:0]
	cands := c.lookup.Candidates(lower, c.candBuf)
	c.candBuf = cands[:0]
	if len(cands) != 1 {
		return Result{}
	}
	// 4. The candidate must differ (guaranteed — candidates always carry
	// diacritics — but cheap to assert).
	if cands[0] == lower {
		return Result{}
	}
	cased, ok := applyCase(word, cands[0])
	if !ok {
		return Result{}
	}

	// Space/punctuation are already on screen. Keep the separator and every
	// observed following rune in place: deleting and retyping the boundary
	// races with physical input while Apply runs. Cursor motion is only safe
	// after the currently held separator is released and input settles.
	keepSeparator := sep != '\n' && sep != '\t'
	plan := &Plan{Backspaces: len(word), Type: cased, Restore: typed}
	if !keepSeparator {
		plan.Backspaces++
		plan.Type += string(sep)
		plan.Restore += string(sep)
	} else {
		plan.SuffixRunes = 1
	}
	var undo undoState
	if c.opts.Undo {
		undo = undoState{active: true, typed: typed, emitted: cased, outRunes: utf8.RuneCountInString(cased)}
	}
	// Defer until the separator key is released (and Shift/AltGr are up).
	// Enter/Tab also wait when a modifier is held so virtual typing is not
	// altered by merged compositor modifier state.
	deferForSep := keepSeparator
	if deferForSep || c.modifiers.Shift || c.modifiers.AltGr {
		c.pending = plan
		c.pendingUndo = undo
		if deferForSep {
			c.heldSep = sepCode
		}
		return Result{}
	}
	c.undo = undo
	return Result{Plan: plan}
}

// applyCase maps the typed word's case pattern onto the lowercase
// candidate. Unusual mixed-case input yields ok=false (skip correction).
func applyCase(typed []rune, cand string) (string, bool) {
	upper, lower := 0, 0
	firstUpper := false
	for i, r := range typed {
		if unicode.IsUpper(r) {
			upper++
			if i == 0 {
				firstUpper = true
			}
		} else {
			lower++
		}
	}
	switch {
	case upper == 0:
		return cand, true
	case firstUpper && upper == 1:
		r, size := utf8.DecodeRuneInString(cand)
		return string(unicode.ToUpper(r)) + cand[size:], true
	case lower == 0 && len(typed) >= 2:
		return strings.ToUpper(cand), true
	default:
		return "", false
	}
}
