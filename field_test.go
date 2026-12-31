package main

import (
	"bytes"
	"encoding/binary"
	"testing"

	evdev "github.com/holoplot/go-evdev"
)

func feedPointer(t *testing.T, interrupt func(), events ...evdev.InputEvent) {
	t.Helper()
	var data bytes.Buffer
	if err := binary.Write(&data, binary.NativeEndian, events); err != nil {
		t.Fatal(err)
	}
	readPointerButtons(&data, interrupt)
}

func TestFieldBoundary(t *testing.T) {
	for _, tc := range []struct {
		name            string
		tab, held, undo bool
	}{
		{"click with space held", false, true, false},
		{"click while settling", false, false, false},
		{"click before undo", false, false, true},
		{"tab with space held", true, true, false},
		{"tab before undo", true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, ac := focusRig(t)
			r.typeString("zolw")
			r.event(evdev.KEY_SPACE, 1)
			if !tc.held {
				r.event(evdev.KEY_SPACE, 0)
			}
			if tc.undo {
				r.settle()
				r.expect("żółw ")
			}
			if tc.tab {
				r.key(evdev.KEY_TAB)
			} else {
				feedPointer(t, ac.tracker.InterruptTyping, evdev.InputEvent{Type: evdev.EV_KEY, Code: evdev.BTN_LEFT, Value: 1})
			}
			// The browser moves the caret to the end of B without a KWin activation.
			*r.scr = screen{}
			r.scr.insert([]rune("ZYX-KEEP")...)
			if tc.held {
				r.event(evdev.KEY_SPACE, 0)
			}
			if tc.undo {
				r.key(evdev.KEY_BACKSPACE)
				r.expect("ZYX-KEE")
			} else {
				r.settle()
				r.expect("ZYX-KEEP")
				r.typeString(" zolw a")
				r.settle()
				r.expect("ZYX-KEEP żółw a")
			}
		})
	}
}

func TestPointerFiltering(t *testing.T) {
	r, ac := focusRig(t)
	r.typeString("zolw ")
	feedPointer(t, ac.tracker.InterruptTyping,
		evdev.InputEvent{Type: evdev.EV_REL, Code: evdev.REL_X, Value: 1},
		evdev.InputEvent{Type: evdev.EV_ABS, Code: evdev.ABS_Y, Value: 1},
		evdev.InputEvent{Type: evdev.EV_KEY, Code: evdev.BTN_LEFT, Value: 0},
		evdev.InputEvent{Type: evdev.EV_KEY, Code: evdev.KEY_A, Value: 1},
		evdev.InputEvent{Type: evdev.EV_SYN, Code: evdev.SYN_REPORT})
	r.settle()
	r.expect("żółw ")
	r.key(evdev.KEY_BACKSPACE)
	r.expect("zolw")
}

func TestClickWhileUndoKeyHeld(t *testing.T) {
	r, ac := focusRig(t)
	r.typeString("zolw ")
	r.settle()
	r.event(evdev.KEY_BACKSPACE, 1)
	r.expect("żółw")
	feedPointer(t, ac.tracker.InterruptTyping, evdev.InputEvent{Type: evdev.EV_KEY, Code: evdev.BTN_LEFT, Value: 1})
	*r.scr = screen{}
	r.scr.insert([]rune("ZYX-KEEP")...)
	r.event(evdev.KEY_BACKSPACE, 0)
	r.expect("ZYX-KEEP")
}
