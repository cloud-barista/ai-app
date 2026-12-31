package semaphore

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// serverScript runs conf/semaphore-server.sh with a server that exits 7 when it
// is told to stop, and with the network lookups replaced by files: a service
// is gone without a file, and up or closing as its file says.
type serverScript struct {
	t       *testing.T
	dir     string
	cmd     *exec.Cmd
	stopped time.Time
	done    chan error
}

func startServerScript(t *testing.T, services map[string]string) *serverScript {
	t.Helper()
	if _, err := os.Stat("/proc/uptime"); err != nil {
		t.Skip("the script runs in a Linux container")
	}
	script, err := filepath.Abs("../../conf/semaphore-server.sh")
	if err != nil {
		t.Fatal(err)
	}
	s := &serverScript{t: t, dir: t.TempDir(), done: make(chan error, 1)}
	for name, body := range map[string]string{
		"getent": `[ -f "$STATE_DIR/$2" ]`,
		"nc":     `[ "$(cat "$STATE_DIR/$4")" = up ]`,
		"server": `trap 'exit 7' TERM; touch "$STATE_DIR/started"; while :; do sleep 0.02; done`,
	} {
		if err := os.WriteFile(filepath.Join(s.dir, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for name, state := range services {
		s.set(name, state)
	}

	s.cmd = exec.Command("sh", script, filepath.Join(s.dir, "server"))
	s.cmd.Env = append(os.Environ(), "PATH="+s.dir+":"+os.Getenv("PATH"), "STATE_DIR="+s.dir,
		"STOP_QUIET=100", "STOP_LIMIT=300")
	s.cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := s.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Kill(-s.cmd.Process.Pid, syscall.SIGKILL) })
	go func() { s.done <- s.cmd.Wait() }()
	for i := 0; ; i++ {
		if _, err := os.Stat(filepath.Join(s.dir, "started")); err == nil {
			return s
		}
		if i == 500 {
			t.Fatal("the server did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// set changes the state of a service. The file is replaced, so the script
// never reads a half written one.
func (s *serverScript) set(name, state string) {
	s.t.Helper()
	path := filepath.Join(s.dir, name)
	if state == "gone" {
		if err := os.Remove(path); err != nil {
			s.t.Fatal(err)
		}
		return
	}
	if err := os.WriteFile(path+".new", []byte(state), 0o644); err != nil {
		s.t.Fatal(err)
	}
	if err := os.Rename(path+".new", path); err != nil {
		s.t.Fatal(err)
	}
}

func (s *serverScript) stop() {
	s.t.Helper()
	s.stopped = time.Now()
	if err := s.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		s.t.Fatal(err)
	}
}

// stillUp fails when the script ends within d.
func (s *serverScript) stillUp(d time.Duration, when string) {
	s.t.Helper()
	select {
	case err := <-s.done:
		s.t.Fatalf("Semaphore was stopped %s, after %v: %v", when, time.Since(s.stopped), err)
	case <-time.After(d):
	}
}

// ended waits for the script and returns how long after stop it ended.
func (s *serverScript) ended(wantCode int) time.Duration {
	s.t.Helper()
	select {
	case err := <-s.done:
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != wantCode {
			s.t.Fatalf("exit = %v, want code %d", err, wantCode)
		}
		return time.Since(s.stopped)
	case <-time.After(10 * time.Second):
		s.t.Fatal("the script did not end")
		return 0
	}
}

func TestServerScriptStopsAtOnceWithoutAIApp(t *testing.T) {
	t.Parallel()
	s := startServerScript(t, map[string]string{"ai-automation-engine": "up"})
	s.stop()
	if took := s.ended(7); took > 900*time.Millisecond {
		t.Errorf("took %v, want no wait", took)
	}
}

func TestServerScriptWaitsForStoppingAIApp(t *testing.T) {
	t.Parallel()
	s := startServerScript(t, map[string]string{"ai-app-server": "closing"})
	s.stop()
	s.stillUp(1500*time.Millisecond, "while AI-App was stopping")
	s.set("ai-app-server", "gone")
	s.ended(7)
}

// Compose stops the agent, the engine and then AI-App, and each may take a
// while, so AI-App is still up long after Semaphore was told to stop.
func TestServerScriptWaitsWhileServicesBeforeAIAppStop(t *testing.T) {
	t.Parallel()
	s := startServerScript(t, map[string]string{
		"ai-app-server": "up", "ai-automation-engine": "up", "mock-partner-nl-agent": "closing",
	})
	s.stop()
	s.stillUp(1500*time.Millisecond, "while the agent was stopping")
	s.set("mock-partner-nl-agent", "gone")
	s.stillUp(500*time.Millisecond, "right after the agent ended")
	s.set("ai-app-server", "closing")
	s.stillUp(700*time.Millisecond, "while AI-App was stopping")
	s.set("ai-app-server", "gone")
	s.ended(7)
}

func TestServerScriptStopsAloneAfterQuietTime(t *testing.T) {
	t.Parallel()
	s := startServerScript(t, map[string]string{"ai-app-server": "up", "ai-automation-engine": "up"})
	s.stop()
	if took := s.ended(7); took < 900*time.Millisecond || took > 2500*time.Millisecond {
		t.Errorf("took %v, want about the quiet time of 1s", took)
	}
}

func TestServerScriptStopsOnceAIAppIsBackUp(t *testing.T) {
	t.Parallel()
	s := startServerScript(t, map[string]string{"ai-app-server": "closing"})
	s.stop()
	s.stillUp(1200*time.Millisecond, "while AI-App was stopping")
	s.set("ai-app-server", "up")
	back := time.Now()
	s.ended(7)
	if took := time.Since(back); took > 900*time.Millisecond {
		t.Errorf("took %v after AI-App was back, want no further wait", took)
	}
}

func TestServerScriptGivesUpAtTheLimit(t *testing.T) {
	t.Parallel()
	s := startServerScript(t, map[string]string{"ai-app-server": "closing"})
	s.stop()
	if took := s.ended(7); took < 2900*time.Millisecond || took > 4500*time.Millisecond {
		t.Errorf("took %v, want about the limit of 3s", took)
	}
}

func TestServerScriptPassesOnTheExitCode(t *testing.T) {
	t.Parallel()
	script := "../../conf/semaphore-server.sh"
	for _, code := range []string{"0", "3"} {
		var out bytes.Buffer
		cmd := exec.Command("sh", script, "sh", "-c", "exit "+code)
		cmd.Stderr = &out
		err := cmd.Run()
		got := cmd.ProcessState.ExitCode()
		if want := int(code[0] - '0'); got != want {
			t.Errorf("exit code = %d (%v, %s), want %d", got, err, out.String(), want)
		}
	}
}
