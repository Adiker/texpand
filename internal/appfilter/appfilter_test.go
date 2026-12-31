package appfilter

import "testing"

func TestExcluderMatching(t *testing.T) {
	tr := &Tracker{}
	e := NewExcluder(tr, []string{"konsole", "jetbrains-*", "Org.KDE.Kate"}, true)

	cases := []struct {
		app  string
		want bool // ShouldCorrect
	}{
		{"konsole", false},
		{"Konsole", false}, // case-insensitive
		{"jetbrains-idea", false},
		{"jetbrains-goland", false},
		{"org.kde.kate", false}, // pattern lowercased
		{"firefox", true},
		{"konsole2", true}, // no implicit prefix match
	}
	for _, c := range cases {
		tr.Set(c.app)
		if got := e.ShouldCorrect(); got != c.want {
			t.Errorf("ShouldCorrect(%s) = %v, want %v", c.app, got, c.want)
		}
	}
}

func TestExcluderUnknownApp(t *testing.T) {
	tr := &Tracker{}
	e := NewExcluder(tr, []string{"konsole"}, true)
	if !e.ShouldCorrect() {
		t.Error("on_unknown_app=correct should allow correction")
	}
	e.Configure([]string{"konsole"}, false)
	if e.ShouldCorrect() {
		t.Error("on_unknown_app=skip should block correction")
	}
}

func TestExcluderReconfigure(t *testing.T) {
	tr := &Tracker{}
	tr.Set("newterm")
	e := NewExcluder(tr, nil, true)
	if !e.ShouldCorrect() {
		t.Error("empty exclusions should correct")
	}
	e.Configure([]string{"newterm"}, true)
	if e.ShouldCorrect() {
		t.Error("reconfigured exclusion not applied")
	}
}

func TestInvalidGlobFallsBackToLiteral(t *testing.T) {
	tr := &Tracker{}
	tr.Set("app[1")
	e := NewExcluder(tr, []string{"app[1"}, true)
	if e.ShouldCorrect() {
		t.Error("literal match of invalid glob failed")
	}
}

func TestFocusLifetime(t *testing.T) {
	var tracker Tracker
	for _, class := range []string{"Editor", "Editor", "", "", "Editor"} {
		before := tracker.Focus()
		tracker.Set(class)
		if before.Err() == nil || tracker.Focus().Err() != nil {
			t.Fatalf("wrong lifetime after activation %q", class)
		}
	}
}

func TestConcurrentActivations(t *testing.T) {
	var tracker Tracker
	first := tracker.Focus()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 1000 {
			tracker.Set("editor")
		}
	}()
	for range 1000 {
		_ = tracker.Focus().Err()
		tracker.ActiveApp()
	}
	<-done
	if first.Err() == nil || tracker.Focus().Err() != nil {
		t.Fatal("stale or canceled current focus")
	}
}

func TestInterruptPreservesExclusions(t *testing.T) {
	var tracker Tracker
	tracker.Set("browser")
	old := tracker.Focus()
	ex := NewExcluder(&tracker, []string{"konsole"}, true)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 1000 {
			tracker.InterruptTyping()
			tracker.Focus()
		}
	}()
	tracker.Set("konsole")
	<-done
	before := tracker.Focus()
	tracker.InterruptTyping()
	if old.Err() == nil || before.Err() == nil || tracker.Focus().Err() != nil || ex.ShouldCorrect() {
		t.Fatal("interruption lost the current class or kept a stale edit alive")
	}
}
