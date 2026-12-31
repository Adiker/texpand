package main

import (
	"testing"

	"github.com/bendahl/uinput"
	evdev "github.com/holoplot/go-evdev"

	"github.com/andresousadotpt/texpand/internal/inputstate"
	"github.com/andresousadotpt/texpand/internal/output"
)

func focusRig(t *testing.T) (*rig, *autocorrect) {
	t.Helper()
	scr := &screen{}
	ac := newAutocorrect(lifecycleSettings(t), scr, nil)
	ac.corrector.SetLookup(rigLookup{})
	ac.SetActiveWindow("editor")
	return &rig{t: t, scr: scr, corrector: ac.corrector, writer: ac.writer, tracker: inputstate.New(false)}, ac
}

func TestSameClassActivation(t *testing.T) {
	// Change the contents under the shared keyboard to model a different
	// focused document. No modifier or navigation event announces the switch.
	switchWindow := func(r *rig, ac *autocorrect) {
		ac.SetActiveWindow("editor")
		*r.scr = screen{}
		r.scr.insert([]rune("second ")...)
	}
	t.Run("settle", func(t *testing.T) {
		r, ac := focusRig(t)
		r.typeString("zolw ")
		switchWindow(r, ac)
		r.settle()
		r.expect("second ")
		r.typeString("zolw a")
		r.settle()
		r.expect("second żółw a")
	})
	t.Run("held separator", func(t *testing.T) {
		r, ac := focusRig(t)
		r.typeString("zolw")
		r.event(evdev.KEY_SPACE, 1)
		switchWindow(r, ac)
		r.event(evdev.KEY_SPACE, 0)
		r.settle()
		r.expect("second ")
	})
	t.Run("undo", func(t *testing.T) {
		r, ac := focusRig(t)
		r.typeString("zolw ")
		r.settle()
		r.expect("żółw ")
		switchWindow(r, ac)
		r.key(evdev.KEY_BACKSPACE)
		r.expect("second")
	})
	t.Run("word", func(t *testing.T) {
		r, ac := focusRig(t)
		r.typeString("zo")
		switchWindow(r, ac)
		r.typeString("lw ")
		r.settle()
		r.expect("second lw ")
	})
	t.Run("switch away and back", func(t *testing.T) {
		r, ac := focusRig(t)
		r.typeString("zolw,ą")
		ac.SetActiveWindow("konsole")
		ac.SetActiveWindow("editor")
		r.settle()
		r.expect("zolw,ą")
	})
}

// Switch on AltGr down, after the cursor moved and the word was deleted.
// The only remaining event allowed is the matching release, even if the
// writer tries to restore the deleted text or move back over the separator.
type switchKeyboard struct {
	screen
	activate func(string)
}

func (k *switchKeyboard) KeyDown(key int) error {
	err := k.screen.KeyDown(key)
	if key == uinput.KeyRightalt {
		k.activate("editor")
		k.text = nil
		k.cursor = 0
		k.insert([]rune("second")...)
		k.cursor = 3
	}
	return err
}

func TestFocusChangeDuringOutput(t *testing.T) {
	k := &switchKeyboard{}
	ac := newAutocorrect(lifecycleSettings(t), k, nil)
	k.activate = ac.SetActiveWindow
	ac.SetActiveWindow("editor")
	ac.corrector.SetLookup(rigLookup{})
	r := rig{t: t, scr: &k.screen, corrector: ac.corrector, tracker: inputstate.New(false)}
	r.typeString("zolw ")
	plan := ac.corrector.ReleasePending().Plan
	if plan == nil {
		t.Fatal("missing initial correction")
	}
	err := ac.writer.Apply(output.Edit{Backspaces: plan.Backspaces, Text: plan.Type, Restore: plan.Restore, SuffixRunes: plan.SuffixRunes})
	if err == nil {
		t.Fatal("continued after losing focus")
	}
	r.expect("second")
	if k.cursor != 3 || k.altgr != 0 {
		t.Fatalf("cursor=%d AltGr=%d", k.cursor, k.altgr)
	}
}
