// Package appfilter decides whether autocorrection may run in the
// currently focused application.
//
// On KDE Plasma Wayland there is no stable public "active window class"
// query, so texpand loads a tiny KWin script (see kwin.go) that pushes the
// active window's resourceClass to texpand's DBus name on every window
// activation. The Tracker stores the latest value; the Excluder matches it
// against the configured patterns. If no detection is available the
// behaviour is configurable (correct anyway / skip), defaulting to
// correct.
package appfilter

import (
	"context"
	"path"
	"strings"
	"sync/atomic"
)

// Each activation has a distinct lifetime, even when two windows share
// a class or the user switches away and back between keyboard events.
type activation struct {
	class  string
	ctx    context.Context
	cancel context.CancelFunc
}

// Tracker shares the active window class and lifetime between DBus and the event loop.
type Tracker struct {
	active atomic.Pointer[activation]
}

// Set handles one KWin activation notification ("" means unknown).
func (t *Tracker) Set(class string) {
	ctx, cancel := context.WithCancel(context.Background())
	old := t.active.Swap(&activation{strings.ToLower(class), ctx, cancel})
	if old != nil {
		old.cancel()
	}
}

// InterruptTyping cancels work when the caret may have moved within the
// active window. Never replace the class here: a concurrent KWin activation
// is authoritative for exclusions. Focus renews the context on demand.
func (t *Tracker) InterruptTyping() {
	if a := t.active.Load(); a != nil {
		a.cancel()
	}
}

// Focus returns a context canceled on activation or interruption. The initial
// unknown state also needs a lifetime, even before KWin has replied.
func (t *Tracker) Focus() context.Context {
	old := t.active.Load()
	var class string
	if old != nil {
		if old.ctx.Err() == nil {
			return old.ctx
		}
		class = old.class
	}
	ctx, cancel := context.WithCancel(context.Background())
	if !t.active.CompareAndSwap(old, &activation{class: class, ctx: ctx, cancel: cancel}) {
		cancel()
	}
	return t.active.Load().ctx
}

// ActiveApp returns the active application class and whether it is known.
func (t *Tracker) ActiveApp() (string, bool) {
	a := t.active.Load()
	if a == nil {
		return "", false
	}
	return a.class, a.class != ""
}

// DefaultExcludedApps lists window classes where autocorrection is off by
// default: terminals, IDEs/code editors, and remote-desktop clients, where
// rewriting "commands" or code is destructive.
var DefaultExcludedApps = []string{
	// terminals
	"org.kde.konsole", "konsole", "org.kde.yakuake", "yakuake",
	"kitty", "alacritty", "foot", "footclient",
	"org.wezfurlong.wezterm", "wezterm", "xterm", "tilix",
	"org.gnome.ptyxis", "ptyxis", "com.mitchellh.ghostty", "ghostty",
	// IDEs and code editors
	"code", "code-oss", "codium", "vscodium", "code-url-handler",
	"jetbrains-*", "org.kde.kate", "kate", "org.kde.kdevelop",
	"emacs", "sublime_text", "dev.zed.zed",
	// remote desktop / VMs
	"remmina", "org.remmina.remmina", "org.kde.krdc",
	"virt-manager", "vncviewer", "org.freerdp.freerdp",
}

// Excluder matches the active application against exclusion patterns.
type Excluder struct {
	tracker  *Tracker
	patterns atomic.Value // []string, lowercase globs
	// correctOnUnknown: what to do when the active app cannot be
	// determined.
	correctOnUnknown atomic.Bool
}

// NewExcluder creates an Excluder over the tracker.
func NewExcluder(t *Tracker, patterns []string, correctOnUnknown bool) *Excluder {
	e := &Excluder{tracker: t}
	e.Configure(patterns, correctOnUnknown)
	return e
}

// Configure replaces the exclusion patterns (safe at runtime, e.g. config
// hot-reload).
func (e *Excluder) Configure(patterns []string, correctOnUnknown bool) {
	lowered := make([]string, len(patterns))
	for i, p := range patterns {
		lowered[i] = strings.ToLower(strings.TrimSpace(p))
	}
	e.patterns.Store(lowered)
	e.correctOnUnknown.Store(correctOnUnknown)
}

// ShouldCorrect reports whether correction may run in the active app.
// Fast and non-blocking: two atomic loads and a small pattern scan.
func (e *Excluder) ShouldCorrect() bool {
	app, known := e.tracker.ActiveApp()
	if !known {
		return e.correctOnUnknown.Load()
	}
	patterns, _ := e.patterns.Load().([]string)
	for _, p := range patterns {
		if matchClass(p, app) {
			return false
		}
	}
	return true
}

// matchClass matches a lowercase glob pattern against a lowercase window
// class. Invalid patterns fall back to literal comparison.
func matchClass(pattern, class string) bool {
	if !strings.ContainsAny(pattern, "*?[") {
		return pattern == class
	}
	ok, err := path.Match(pattern, class)
	if err != nil {
		return pattern == class
	}
	return ok
}
