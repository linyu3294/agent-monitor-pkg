package tui

import "testing"

func TestAttachRefused(t *testing.T) {
	// Pause killed the process, but auto-refresh is paused so the last
	// scan still says the session is live. `a` must open a tab.
	if attachRefused(true, false, true, false, false) {
		t.Fatal("a dead paused process must be attachable")
	}
	if attachRefused(true, false, false, false, false) {
		t.Fatal("a dead process must be attachable even when the scan says live")
	}
	// The tab is still open and the agent is running.
	if !attachRefused(true, true, false, true, false) {
		t.Fatal("a live agent in a tab must not be attached again")
	}
	// Running, no tab: it still owns the session.
	if !attachRefused(true, true, false, false, false) {
		t.Fatal("a running agent with no tab still owns the session")
	}
	// Stopped, tab already gone: `a` releases it and opens a new tab.
	if attachRefused(true, true, false, false, true) {
		t.Fatal("a stopped agent whose tab is gone must be attachable")
	}
}
