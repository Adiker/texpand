package correct

import (
	"testing"

	evdev "github.com/holoplot/go-evdev"

	"github.com/andresousadotpt/texpand/internal/inputstate"
	"github.com/andresousadotpt/texpand/internal/keymap"
)

// fakeLookup is a tiny in-memory dictionary for tests.
type fakeLookup struct {
	words map[string]bool
	cands map[string][]string
}

func testLookup() *fakeLookup {
	return &fakeLookup{
		words: map[string]bool{
			"laska": true, "pisze": true, "kot": true, "ma": true,
		},
		cands: map[string][]string{
			"zolw":    {"żółw"},
			"zrodlo":  {"źródło"},
			"wlasnie": {"właśnie"},
			"laska":   {"łaska"},
			"pisze":   {"piszę"},
			"zle":     {"złe", "źle"},
			"sa":      {"są"},
			"lw":      {"lś"}, // fragment with a candidate, for invalidation tests
		},
	}
}

func (f *fakeLookup) IsWord(w string) bool { return f.words[w] }
func (f *fakeLookup) Candidates(k string, buf []string) []string {
	return append(buf, f.cands[k]...)
}

// driver feeds synthetic events and records plans.
type driver struct {
	t       *testing.T
	c       *Corrector
	tracker *inputstate.Tracker
	// autoSettle releases timer-gated plans immediately for tests that do not
	// exercise the settling window itself.
	autoSettle bool
	// every non-empty result, in order
	results []Result
}

func newDriver(t *testing.T, opts Options) *driver {
	c := New(opts)
	c.SetLookup(testLookup())
	return &driver{t: t, c: c, tracker: inputstate.New(false), autoSettle: true}
}

// send feeds one event, recording any non-empty result (plans can surface
// on Shift release, so every event must be captured).
func (d *driver) send(code evdev.EvCode, value int32) Result {
	return d.sendDevice("kbd", code, value)
}

func (d *driver) sendDevice(device string, code evdev.EvCode, value int32) Result {
	mods := d.tracker.Handle(device, code, value)
	r := d.c.HandleEvent(KeyEvent{Code: code, Value: value, Modifiers: mods})
	if r.Settle && d.autoSettle {
		r = d.c.ReleasePending()
	}
	if r.Plan != nil || r.Toggled {
		d.results = append(d.results, r)
	}
	return r
}

// key sends press+release and returns the press result.
func (d *driver) key(code evdev.EvCode) Result {
	r := d.send(code, 1)
	d.send(code, 0)
	return r
}

// typeString types s using the Polish Programmer layout, pressing and
// releasing Shift/AltGr around each character like a human would. It
// returns the results recorded while typing s.
func (d *driver) typeString(s string) []Result {
	start := len(d.results)
	for _, r := range s {
		rk, ok := keymap.Reverse[r]
		if !ok {
			d.t.Fatalf("typeString: no key for %q", r)
		}
		if rk.Shift {
			d.send(evdev.KEY_LEFTSHIFT, 1)
		}
		if rk.AltGr {
			d.send(evdev.KEY_RIGHTALT, 1)
		}
		d.key(evdev.EvCode(rk.Code))
		if rk.AltGr {
			d.send(evdev.KEY_RIGHTALT, 0)
		}
		if rk.Shift {
			d.send(evdev.KEY_LEFTSHIFT, 0)
		}
	}
	return d.results[start:]
}

func expectPlan(t *testing.T, results []Result, backspaces int, text string) {
	t.Helper()
	if len(results) != 1 || results[0].Plan == nil {
		t.Fatalf("expected exactly one plan, got %+v", results)
	}
	p := results[0].Plan
	if p.Backspaces != backspaces || p.Type != text {
		t.Fatalf("plan = {%d, %q}, want {%d, %q}", p.Backspaces, p.Type, backspaces, text)
	}
}

func expectNoPlan(t *testing.T, results []Result) {
	t.Helper()
	if len(results) != 0 {
		t.Fatalf("expected no plan, got %+v", results)
	}
}

func TestBasicCorrection(t *testing.T) {
	d := newDriver(t, DefaultOptions())
	expectPlan(t, d.typeString("zolw "), 4, "żółw")
}

func TestPunctuationSeparators(t *testing.T) {
	for _, sep := range []string{".", ",", "!", "?", ":", ";", ")", "]", "}", "\""} {
		d := newDriver(t, DefaultOptions())
		res := d.typeString("zrodlo" + sep)
		expectPlan(t, res, 6, "źródło")
	}
}

func TestAmbiguousAndValidWordsUntouched(t *testing.T) {
	for _, w := range []string{"pisze ", "laska ", "zle ", "kot "} {
		d := newDriver(t, DefaultOptions())
		expectNoPlan(t, d.typeString(w))
	}
}

func TestUnknownWordNoCandidates(t *testing.T) {
	d := newDriver(t, DefaultOptions())
	expectNoPlan(t, d.typeString("qwerty "))
}

func TestCasePreservation(t *testing.T) {
	cases := []struct{ in, out string }{
		{"zolw ", "żółw "},
		{"Zolw ", "Żółw "},
		{"ZOLW ", "ŻÓŁW "},
		{"Zolw.", "Żółw."},
		{"WLASNIE!", "WŁAŚNIE!"},
	}
	for _, c := range cases {
		d := newDriver(t, DefaultOptions())
		res := d.typeString(c.in)
		expectPlan(t, res, len([]rune(c.in))-1, string([]rune(c.out)[:len([]rune(c.out))-1]))
	}
}

func TestMixedCaseSkipped(t *testing.T) {
	for _, w := range []string{"zOlw ", "ZoLW ", "zolW "} {
		d := newDriver(t, DefaultOptions())
		expectNoPlan(t, d.typeString(w))
	}
}

func TestCapsLockUppercase(t *testing.T) {
	d := newDriver(t, DefaultOptions())
	d.key(evdev.KEY_CAPSLOCK)
	// With Caps Lock on, plain letters are uppercase on screen.
	res := d.typeString("zolw ")
	expectPlan(t, res, 4, "ŻÓŁW")
}

func TestCapsLockSeededFromLED(t *testing.T) {
	d := newDriver(t, DefaultOptions())
	d.tracker.SetCaps(true)
	res := d.typeString("zolw ")
	expectPlan(t, res, 4, "ŻÓŁW")
}

func TestAltGrDiacriticsDisableCorrection(t *testing.T) {
	// User typed żółw themselves: contains diacritics → rule 1 skips.
	d := newDriver(t, DefaultOptions())
	expectNoPlan(t, d.typeString("żółw "))
	// Partially: "zóltko" has ó typed manually.
	d = newDriver(t, DefaultOptions())
	expectNoPlan(t, d.typeString("zólw "))
}

func TestMinWordLength(t *testing.T) {
	d := newDriver(t, DefaultOptions())
	// "sa" (len 2) corrects with default min 2...
	expectPlan(t, d.typeString("sa "), 2, "są")
	// ...but not with min 3.
	opts := DefaultOptions()
	opts.MinWordLength = 3
	d = newDriver(t, opts)
	expectNoPlan(t, d.typeString("sa "))
}

func TestImpureTokensNeverCorrected(t *testing.T) {
	for _, w := range []string{"zolw1 ", "zo-lw ", "zol'w ", "zolw@x ", "zolw/a ", "1zolw "} {
		d := newDriver(t, DefaultOptions())
		expectNoPlan(t, d.typeString(w))
	}
}

func TestHyphenatedCompoundUntouched(t *testing.T) {
	d := newDriver(t, DefaultOptions())
	expectNoPlan(t, d.typeString("bialo-czerwony "))
}

func TestOpenersStartFreshWord(t *testing.T) {
	d := newDriver(t, DefaultOptions())
	res := d.typeString("(zolw)")
	expectPlan(t, res, 4, "żółw")
	d = newDriver(t, DefaultOptions())
	res = d.typeString("\"zolw\"")
	expectPlan(t, res, 4, "żółw")
}

func TestBackspaceEditing(t *testing.T) {
	d := newDriver(t, DefaultOptions())
	d.typeString("zolwx")
	d.key(evdev.KEY_BACKSPACE)
	res := d.typeString(" ")
	expectPlan(t, res, 4, "żółw")
}

func TestBackspaceIntoUnknownTextSuppresses(t *testing.T) {
	d := newDriver(t, DefaultOptions())
	// Deleting past what we observed → next word must not be corrected.
	d.key(evdev.KEY_BACKSPACE)
	expectNoPlan(t, d.typeString("zolw "))
	// The word after that clean boundary corrects again.
	expectPlan(t, d.typeString("zolw "), 4, "żółw")
}

func TestCursorMovementInvalidates(t *testing.T) {
	for _, nav := range []evdev.EvCode{
		evdev.KEY_LEFT, evdev.KEY_RIGHT, evdev.KEY_UP, evdev.KEY_DOWN,
		evdev.KEY_HOME, evdev.KEY_END, evdev.KEY_DELETE, evdev.KEY_PAGEUP,
	} {
		d := newDriver(t, DefaultOptions())
		d.typeString("zo")
		d.key(nav)
		// "lw" alone has a candidate in the fake dictionary, but the
		// buffer is unreliable → no correction.
		expectNoPlan(t, d.typeString("lw "))
	}
}

func TestCtrlShortcutsInvalidate(t *testing.T) {
	d := newDriver(t, DefaultOptions())
	d.typeString("zo")
	// Ctrl+C while holding ctrl.
	d.send(evdev.KEY_LEFTCTRL, 1)
	d.key(evdev.KEY_C)
	d.send(evdev.KEY_LEFTCTRL, 0)
	expectNoPlan(t, d.typeString("lw "))
}

func TestCtrlHeldBlocksCorrection(t *testing.T) {
	d := newDriver(t, DefaultOptions())
	d.typeString("zolw")
	d.send(evdev.KEY_LEFTCTRL, 1)
	res := d.key(evdev.KEY_SPACE) // Ctrl+Space: a shortcut, not a boundary
	if res.Plan != nil {
		t.Fatal("correction fired during Ctrl chord")
	}
	d.send(evdev.KEY_LEFTCTRL, 0)
}

func TestMetaAndAltInvalidate(t *testing.T) {
	for _, mod := range []evdev.EvCode{evdev.KEY_LEFTMETA, evdev.KEY_LEFTALT} {
		d := newDriver(t, DefaultOptions())
		d.typeString("zo")
		d.send(mod, 1)
		d.key(evdev.KEY_TAB)
		d.send(mod, 0)
		expectNoPlan(t, d.typeString("lw "))
	}
}

func TestEnterAndTabDefaultCommitWithoutCorrecting(t *testing.T) {
	d := newDriver(t, DefaultOptions())
	res := d.key(evdev.KEY_ENTER)
	if res.Plan != nil {
		t.Fatal("plan on bare enter")
	}
	d.typeString("zolw")
	if r := d.key(evdev.KEY_ENTER); r.Plan != nil {
		t.Fatal("enter corrected by default")
	}
	// The boundary still commits: next word corrects normally.
	expectPlan(t, d.typeString("zolw "), 4, "żółw")

	d = newDriver(t, DefaultOptions())
	d.typeString("zolw")
	if r := d.key(evdev.KEY_TAB); r.Plan != nil {
		t.Fatal("tab corrected by default")
	}
}

func TestEnterCorrectionOptIn(t *testing.T) {
	opts := DefaultOptions()
	opts.OnEnter = true
	d := newDriver(t, opts)
	d.typeString("zolw")
	r := d.key(evdev.KEY_ENTER)
	if r.Plan == nil || r.Plan.Backspaces != 5 || r.Plan.Type != "żółw\n" {
		t.Fatalf("enter opt-in plan = %+v", r.Plan)
	}
}

func TestShiftedSeparatorDefersUntilShiftRelease(t *testing.T) {
	// '!' is Shift+1; typing through the virtual keyboard while the user
	// still holds Shift would produce uppercase (modifier state is merged
	// across keyboards). The plan must only appear on Shift release.
	d := newDriver(t, DefaultOptions())
	d.typeString("zolw")
	d.send(evdev.KEY_LEFTSHIFT, 1)
	if r := d.send(evdev.KEY_1, 1); r.Plan != nil {
		t.Fatal("plan emitted while shift held")
	}
	d.send(evdev.KEY_1, 0)
	r := d.send(evdev.KEY_LEFTSHIFT, 0)
	if r.Plan == nil || r.Plan.Type != "żółw" {
		t.Fatalf("plan on shift release = %+v", r.Plan)
	}
}

func TestDeferredCorrectionWaitsForShiftOnEveryKeyboard(t *testing.T) {
	d := newDriver(t, DefaultOptions())
	d.typeString("zolw")
	d.sendDevice("kbd-a", evdev.KEY_LEFTSHIFT, 1)
	d.sendDevice("kbd-b", evdev.KEY_RIGHTSHIFT, 1)
	d.sendDevice("kbd-a", evdev.KEY_1, 1)
	d.sendDevice("kbd-a", evdev.KEY_1, 0)
	if r := d.sendDevice("kbd-a", evdev.KEY_LEFTSHIFT, 0); r.Plan != nil {
		t.Fatalf("plan emitted while second keyboard still held Shift: %+v", r.Plan)
	}
	r := d.sendDevice("kbd-b", evdev.KEY_RIGHTSHIFT, 0)
	if r.Plan == nil || r.Plan.Type != "żółw" {
		t.Fatalf("plan after final Shift release = %+v", r.Plan)
	}
}

func TestAltGrHeldDefersCorrection(t *testing.T) {
	// Fast typist: AltGr from the last diacritic is still held when Space
	// lands. The plan must wait for the AltGr release.
	d := newDriver(t, DefaultOptions())
	d.typeString("zolw")
	d.send(evdev.KEY_RIGHTALT, 1)
	if r := d.send(evdev.KEY_SPACE, 1); r.Plan != nil {
		t.Fatal("plan emitted while AltGr held")
	}
	d.send(evdev.KEY_SPACE, 0)
	r := d.send(evdev.KEY_RIGHTALT, 0)
	if r.Plan == nil || r.Plan.Type != "żółw" {
		t.Fatalf("plan on AltGr release = %+v", r.Plan)
	}
}

func TestSeparatorCorrectionDefersUntilKeyUp(t *testing.T) {
	// Key-up starts a non-blocking settle interval. The caller releases the
	// plan after the compositor has finished releasing physical Space.
	d := newDriver(t, DefaultOptions())
	d.autoSettle = false
	d.typeString("zolw")
	if r := d.send(evdev.KEY_SPACE, 1); r.Plan != nil {
		t.Fatal("plan emitted while Space held")
	}
	r := d.send(evdev.KEY_SPACE, 0)
	if !r.Settle || r.Plan != nil {
		t.Fatalf("key-up result = %+v, want settle request", r)
	}
	r = d.c.ReleasePending()
	if r.Plan == nil || r.Plan.Type != "żółw" || r.Plan.Backspaces != 4 || r.Plan.SuffixRunes != 1 {
		t.Fatalf("plan after settle = %+v", r.Plan)
	}
}

func TestSettlingCorrectionTracksNextKey(t *testing.T) {
	d := newDriver(t, DefaultOptions())
	d.autoSettle = false
	d.typeString("zolw")
	d.send(evdev.KEY_SPACE, 1)
	if r := d.send(evdev.KEY_SPACE, 0); !r.Settle {
		t.Fatalf("key-up result = %+v, want settle request", r)
	}

	// The application already received this key. The correction must keep it
	// as a second suffix rune rather than discarding the dictionary decision.
	if r := d.send(evdev.KEY_A, 1); !r.Settle {
		t.Fatalf("next key result = %+v, want renewed settle request", r)
	}
	if r := d.c.ReleasePending(); r.Plan == nil || r.Plan.SuffixRunes != 2 {
		t.Fatalf("plan after next key = %+v, want two suffix runes", r.Plan)
	}
	d.send(evdev.KEY_A, 0)
}

func TestPendingCancelledByCtrlBeforeSeparatorRelease(t *testing.T) {
	d := newDriver(t, DefaultOptions())
	d.typeString("zolw")
	d.send(evdev.KEY_SPACE, 1)
	d.send(evdev.KEY_LEFTCTRL, 1) // cancels deferred correction
	if r := d.send(evdev.KEY_SPACE, 0); r.Plan != nil {
		t.Fatalf("plan emitted after Ctrl cancelled pending: %+v", r.Plan)
	}
	d.send(evdev.KEY_LEFTCTRL, 0)
}

func TestPendingPlanTracksRolloverKey(t *testing.T) {
	// User keeps Shift held and types more before releasing the punctuation
	// separator. The following character becomes part of the preserved suffix.
	d := newDriver(t, DefaultOptions())
	d.autoSettle = false
	d.typeString("zolw")
	d.send(evdev.KEY_LEFTSHIFT, 1)
	d.send(evdev.KEY_1, 1) // '!' → pending
	d.send(evdev.KEY_1, 0)
	d.send(evdev.KEY_A, 1) // still shifted: "A"
	d.send(evdev.KEY_A, 0)
	r := d.send(evdev.KEY_LEFTSHIFT, 0)
	if !r.Settle {
		t.Fatalf("shift release = %+v, want settle request", r)
	}
	r = d.c.ReleasePending()
	if r.Plan == nil || r.Plan.SuffixRunes != 2 {
		t.Fatalf("rollover plan = %+v, want two suffix runes", r.Plan)
	}
}

func (d *driver) undoTap() Result {
	d.t.Helper()
	if r := d.send(evdev.KEY_BACKSPACE, 1); r.Plan != nil {
		d.t.Fatal("synthetic Backspace while physical key held")
	}
	return d.send(evdev.KEY_BACKSPACE, 0)
}

func TestInterruptedUndo(t *testing.T) {
	for _, ev := range []KeyEvent{{Code: evdev.KEY_BACKSPACE, Value: 2}, {Code: evdev.KEY_A, Value: 1}, {Code: evdev.KEY_LEFTCTRL, Value: 1}} {
		d := newDriver(t, DefaultOptions())
		expectPlan(t, d.typeString("zolw "), 4, "żółw")
		d.send(evdev.KEY_BACKSPACE, 1)
		d.send(ev.Code, ev.Value)
		d.send(evdev.KEY_BACKSPACE, 0)
		if len(d.results) != 1 {
			t.Fatalf("unexpected edit after %+v: %+v", ev, d.results)
		}
	}
}

func TestUndo(t *testing.T) {
	d := newDriver(t, DefaultOptions())
	expectPlan(t, d.typeString("zolw "), 4, "żółw")

	r := d.undoTap()
	if r.Plan == nil || !r.Undo {
		t.Fatalf("backspace after correction: %+v", r)
	}
	// Backspace deleted the space; undo removes żółw (4 runes) and
	// restores the typed word.
	if r.Plan.Backspaces != 4 || r.Plan.Type != "zolw" {
		t.Fatalf("undo plan = %+v", r.Plan)
	}

	// The restored word must not be re-corrected at the next boundary.
	expectNoPlan(t, d.typeString(" "))
	// But the word after it corrects again.
	expectPlan(t, d.typeString("zolw "), 4, "żółw")
}

func TestUndoPreservesCase(t *testing.T) {
	d := newDriver(t, DefaultOptions())
	expectPlan(t, d.typeString("Zolw!"), 4, "Żółw")
	r := d.undoTap()
	if r.Plan == nil || r.Plan.Type != "Zolw" {
		t.Fatalf("undo plan = %+v", r.Plan)
	}
}

func TestUndoThenDeleteAndRetypeAtWordStart(t *testing.T) {
	d := newDriver(t, DefaultOptions())
	d.typeString("zolw ")
	if r := d.undoTap(); r.Plan == nil || !r.Undo {
		t.Fatalf("undo plan = %+v", r.Plan)
	}
	for i := 0; i < 4; i++ {
		d.key(evdev.KEY_BACKSPACE)
	}
	// Suppression from undo persists until a trusted boundary.
	expectNoPlan(t, d.typeString("zolw "))
	expectPlan(t, d.typeString("zolw "), 4, "żółw")
}

func TestSuppressionSurvivesTempCharDelete(t *testing.T) {
	// Backspace into unobserved text, type a throwaway letter, delete it —
	// still untrusted; must not correct the next word until a clean boundary.
	d := newDriver(t, DefaultOptions())
	d.key(evdev.KEY_BACKSPACE)
	d.typeString("a")
	d.key(evdev.KEY_BACKSPACE)
	expectNoPlan(t, d.typeString("zolw "))
	expectPlan(t, d.typeString("zolw "), 4, "żółw")
}

func TestSeparatorRepeatExtendsPendingSuffix(t *testing.T) {
	// A held Space autorepeats into the app as an extra suffix rune. Tracking
	// its length keeps the correction aligned without deleting either space.
	d := newDriver(t, DefaultOptions())
	d.autoSettle = false
	d.typeString("zolw")
	if r := d.send(evdev.KEY_SPACE, 1); r.Plan != nil {
		t.Fatal("plan on Space down")
	}
	if r := d.send(evdev.KEY_SPACE, 2); r.Plan != nil {
		t.Fatal("plan on Space repeat")
	}
	if r := d.send(evdev.KEY_SPACE, 0); !r.Settle {
		t.Fatalf("Space release = %+v, want settle request", r)
	}
	r := d.c.ReleasePending()
	if r.Plan == nil || r.Plan.SuffixRunes != 2 {
		t.Fatalf("repeat plan = %+v, want two suffix runes", r.Plan)
	}
	// After the tracked boundary, a fresh word still corrects.
	d.autoSettle = true
	expectPlan(t, d.typeString("zolw "), 4, "żółw")
}

func TestUndoOnlyImmediately(t *testing.T) {
	// Typing anything else commits the correction; Backspace then just
	// deletes normally.
	d := newDriver(t, DefaultOptions())
	expectPlan(t, d.typeString("zolw "), 4, "żółw")
	d.typeString("a")
	r := d.undoTap()
	if r.Plan != nil {
		t.Fatalf("undo after intervening key: %+v", r.Plan)
	}
}

func TestSecondSeparatorCommits(t *testing.T) {
	d := newDriver(t, DefaultOptions())
	expectPlan(t, d.typeString("zolw "), 4, "żółw")
	expectNoPlan(t, d.typeString(" ")) // second space: no new plan
	r := d.undoTap()
	if r.Plan != nil {
		t.Fatal("undo available after second separator")
	}
}

func TestUndoDisabled(t *testing.T) {
	opts := DefaultOptions()
	opts.Undo = false
	d := newDriver(t, opts)
	expectPlan(t, d.typeString("zolw "), 4, "żółw")
	r := d.undoTap()
	if r.Plan != nil {
		t.Fatal("undo fired although disabled")
	}
}

func TestToggleShortcut(t *testing.T) {
	sc, err := keymap.ParseShortcut("ctrl+alt+slash")
	if err != nil {
		t.Fatal(err)
	}
	opts := DefaultOptions()
	opts.Toggle = sc
	d := newDriver(t, opts)

	d.send(evdev.KEY_LEFTCTRL, 1)
	d.send(evdev.KEY_LEFTALT, 1)
	r := d.send(evdev.KEY_SLASH, 1)
	if !r.Toggled {
		t.Fatal("toggle shortcut not detected")
	}
	d.send(evdev.KEY_SLASH, 0)
	d.send(evdev.KEY_LEFTALT, 0)
	d.send(evdev.KEY_LEFTCTRL, 0)

	// Plain slash is not a toggle.
	r = d.send(evdev.KEY_SLASH, 1)
	if r.Toggled {
		t.Fatal("bare slash toggled")
	}
}

func TestDisabledDoesNothing(t *testing.T) {
	d := newDriver(t, DefaultOptions())
	d.c.SetEnabled(false)
	expectNoPlan(t, d.typeString("zolw "))
	d.c.SetEnabled(true)
	expectPlan(t, d.typeString("zolw "), 4, "żółw")
}

func TestExclusionCallback(t *testing.T) {
	excluded := true
	opts := DefaultOptions()
	opts.ShouldCorrect = func() bool { return !excluded }
	d := newDriver(t, opts)
	expectNoPlan(t, d.typeString("zolw "))
	excluded = false
	expectPlan(t, d.typeString("zolw "), 4, "żółw")
}

func TestNoLookupNoCorrection(t *testing.T) {
	c := New(DefaultOptions())
	d := &driver{t: t, c: c, tracker: inputstate.New(false)} // dictionary still loading
	expectNoPlan(t, d.typeString("zolw "))
}

func TestKeyRepeat(t *testing.T) {
	d := newDriver(t, DefaultOptions())
	// "zol" then holding w: value 1 then repeats.
	d.typeString("zol")
	d.send(evdev.KEY_W, 1)
	d.send(evdev.KEY_W, 2)
	d.send(evdev.KEY_W, 0)
	// Buffer is "zolww" → no candidate → nothing.
	expectNoPlan(t, d.typeString(" "))
}

func TestOverflowNeverGrowsNorCorrects(t *testing.T) {
	d := newDriver(t, DefaultOptions())
	for i := 0; i < 100; i++ {
		d.typeString("z")
	}
	if cap(d.c.buf) != 64 {
		t.Fatalf("buffer grew to cap %d", cap(d.c.buf))
	}
	expectNoPlan(t, d.typeString(" "))
}

func TestResetClearsState(t *testing.T) {
	d := newDriver(t, DefaultOptions())
	d.send(evdev.KEY_LEFTSHIFT, 1) // stuck shift
	d.typeString("zol")
	d.c.Reset() // keyboard hotplug
	d.tracker.Reset(false)
	expectNoPlan(t, d.typeString("w "))
	expectPlan(t, d.typeString("zolw "), 4, "żółw")
}

func TestInvalidateSuppressesCurrentWord(t *testing.T) {
	d := newDriver(t, DefaultOptions())
	d.typeString("zo")
	d.c.Invalidate() // e.g. the expander rewrote text
	expectNoPlan(t, d.typeString("lw "))
}

func TestOrdinaryKeyPathAllocationFree(t *testing.T) {
	c := New(DefaultOptions())
	c.SetLookup(testLookup())
	ev := KeyEvent{Code: evdev.KEY_A, Value: 1}
	rel := KeyEvent{Code: evdev.KEY_A, Value: 0}
	bs := KeyEvent{Code: evdev.KEY_BACKSPACE, Value: 1}
	allocs := testing.AllocsPerRun(1000, func() {
		c.HandleEvent(ev)
		c.HandleEvent(rel)
		c.HandleEvent(bs)
	})
	if allocs != 0 {
		t.Errorf("ordinary key path allocated %v times per event group, want 0", allocs)
	}
}
