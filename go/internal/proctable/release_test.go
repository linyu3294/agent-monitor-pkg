package proctable

import (
	"os/exec"
	"syscall"
	"testing"
	"time"
)

func TestReleaseSessionRejectsNoPID(t *testing.T) {
	if err := ReleaseSession(0); err == nil {
		t.Fatal("ReleaseSession(0) succeeded")
	}
}

// A stopped process must actually exit. SIGSTOP used to be pause, and a
// stopped process keeps its session lease until something continues it
// and lets it die.
func TestReleaseSessionEndsAStoppedProcess(t *testing.T) {
	cmd := exec.Command("sleep", "30")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pid := cmd.Process.Pid
	defer func() { _ = syscall.Kill(-pid, syscall.SIGKILL) }()
	if err := syscall.Kill(pid, syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}

	if err := ReleaseSession(pid); err != nil {
		t.Fatalf("release: %v", err)
	}
	done := make(chan struct{})
	go func() {
		_, _ = cmd.Process.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("stopped process was still alive after release")
	}
}
