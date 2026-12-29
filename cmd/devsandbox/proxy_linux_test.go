package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"devsandbox/internal/proxy"
)

const monitorTerminalRootEnv = "DEVSANDBOX_TEST_MONITOR_ROOT"

// openPTY returns a new pseudo-terminal: the side that types and the side that
// programs use.
func openPTY(t *testing.T) (master, tty *os.File) {
	t.Helper()
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Skipf("no pty available: %v", err)
	}
	t.Cleanup(func() { _ = master.Close() })
	if err := unix.IoctlSetPointerInt(int(master.Fd()), unix.TIOCSPTLCK, 0); err != nil {
		t.Fatal(err)
	}
	n, err := unix.IoctlGetInt(int(master.Fd()), unix.TIOCGPTN)
	if err != nil {
		t.Fatal(err)
	}
	tty, err = os.OpenFile(fmt.Sprintf("/dev/pts/%d", n), os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Skipf("no pty available: %v", err)
	}
	t.Cleanup(func() { _ = tty.Close() })
	return master, tty
}

// A write to a closed pipe on stdout kills a Go process with SIGPIPE, and the
// deferred restore of the terminal does not run. The monitor has to end with
// an error in place of that.
func TestRunMonitorTerminal_AClosedStdoutRestoresTheTerminal(t *testing.T) {
	if root := os.Getenv(monitorTerminalRootEnv); root != "" {
		err := runMonitorTerminal(newAskManager(fixedAskRoots(root), proxy.AskRoleMonitor, 10*time.Millisecond))
		fmt.Fprintln(os.Stderr, err)
		if errors.Is(err, errAskScreenGone) {
			os.Exit(3)
		}
		os.Exit(4)
	}

	t.Run("with a session", func(t *testing.T) {
		root := shortTempDir(t)
		startAskSession(t, root, "proj", os.Getpid())
		runMonitorWithClosedStdout(t, root)
	})
	// Only the header is written.
	t.Run("with no session", func(t *testing.T) { runMonitorWithClosedStdout(t, shortTempDir(t)) })
}

// runMonitorWithClosedStdout runs the terminal monitor on root in a process
// whose stdout is a closed pipe.
func runMonitorWithClosedStdout(t *testing.T, root string) {
	t.Helper()
	_, tty := openPTY(t)
	before := termios(t, tty)
	r, stdout, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stdout.Close() }()
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}

	var stderr strings.Builder
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestRunMonitorTerminal_AClosedStdoutRestoresTheTerminal$", "-test.timeout=20s")
	cmd.Env = append(os.Environ(), monitorTerminalRootEnv+"="+root)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = tty, stdout, &stderr
	_ = cmd.Run()
	if got := cmd.ProcessState.String(); got != "exit status 3" {
		t.Errorf("the monitor ended with %q, want exit status 3: %s", got, stderr.String())
	}

	if after := termios(t, tty); after != before {
		t.Errorf("the terminal was not restored: %+v, was %+v", after, before)
	}
}

func termios(t *testing.T, tty *os.File) unix.Termios {
	t.Helper()
	state, err := unix.IoctlGetTermios(int(tty.Fd()), unix.TCGETS)
	if err != nil {
		t.Fatal(err)
	}
	return *state
}

// A write to a pipe that nobody reads does not return, so the monitor cannot
// end by itself. The first request to quit restores the terminal, and a second
// one ends the process.
func TestRunMonitorTerminal_AStalledStdoutDoesNotHoldTheTerminal(t *testing.T) {
	if root := os.Getenv(monitorTerminalRootEnv); root != "" {
		_ = runMonitorTerminal(newAskManager(fixedAskRoots(root), proxy.AskRoleMonitor, 10*time.Millisecond))
		os.Exit(4)
	}

	cases := []struct {
		name string
		quit func(cmd *exec.Cmd, master *os.File) error
		want syscall.Signal
	}{
		{"SIGTERM", func(cmd *exec.Cmd, _ *os.File) error { return cmd.Process.Signal(syscall.SIGTERM) }, syscall.SIGTERM},
		{"Ctrl+C", func(_ *exec.Cmd, master *os.File) error { _, err := master.Write([]byte{3}); return err }, syscall.SIGINT},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			master, tty := openPTY(t)
			before := termios(t, tty)
			r, stdout, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = r.Close() }()
			defer func() { _ = stdout.Close() }()
			// Fill the pipe.
			if err := stdout.SetWriteDeadline(time.Now().Add(200 * time.Millisecond)); err != nil {
				t.Fatal(err)
			}
			if _, err := stdout.Write(make([]byte, 4<<20)); !errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatalf("filling the pipe = %v, want a deadline error", err)
			}

			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestRunMonitorTerminal_AStalledStdoutDoesNotHoldTheTerminal$", "-test.timeout=20s")
			cmd.Env = append(os.Environ(), monitorTerminalRootEnv+"="+shortTempDir(t))
			cmd.Stdin, cmd.Stdout = tty, stdout
			// Ctrl+C is a signal only on the controlling terminal.
			cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			ended := make(chan struct{})
			go func() {
				defer close(ended)
				_ = cmd.Wait()
			}()
			defer func() {
				_ = cmd.Process.Kill()
				<-ended
			}()
			waitForTermios := func(what string, cond func(unix.Termios) bool) {
				t.Helper()
				for deadline := time.Now().Add(5 * time.Second); !cond(termios(t, tty)); time.Sleep(time.Millisecond) {
					if time.Now().After(deadline) {
						t.Fatalf("%s: not within 5s", what)
					}
				}
			}

			waitForTermios("raw mode", func(s unix.Termios) bool { return s != before })
			if err := tc.quit(cmd, master); err != nil {
				t.Fatal(err)
			}
			waitForTermios("the terminal restored", func(s unix.Termios) bool { return s == before })
			// The signal gets its default action just after the restore.
			for deadline := time.Now().Add(5 * time.Second); ; {
				if err := tc.quit(cmd, master); err != nil && !errors.Is(err, os.ErrProcessDone) {
					t.Fatal(err)
				}
				select {
				case <-ended:
				case <-time.After(50 * time.Millisecond):
					if time.Now().Before(deadline) {
						continue
					}
					t.Fatal("a second request to quit did not end the process")
				}
				break
			}
			if status := cmd.ProcessState.Sys().(syscall.WaitStatus); !status.Signaled() || status.Signal() != tc.want {
				t.Errorf("the monitor ended with %s, want the signal %s", cmd.ProcessState, tc.want)
			}
		})
	}
}
