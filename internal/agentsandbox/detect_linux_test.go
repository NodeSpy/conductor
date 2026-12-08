//go:build linux

package agentsandbox

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// A launch process that starts its own group and leaves a daemon behind —
// its environment dropped, reparented out of the tree — still has the
// daemon killed at the launch's end.
func TestDetectorKillsADaemonLeftInTheLaunchsGroup(t *testing.T) {
	if _, err := exec.LookPath("setsid"); err != nil {
		t.Skip("no setsid")
	}
	marker := newMarker()
	pidFile := filepath.Join(t.TempDir(), "pid")
	c := exec.Command("setsid", "sh", "-c", "env -i sleep 60 & echo $! > "+pidFile+"; sleep 1")
	c.Env = append(os.Environ(), markerEnv+"="+marker)
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	d := &detector{spec: DetectSpec{Action: DetectAlert}, allow: map[string]bool{}, marker: marker,
		signal: signalProc, reported: map[string]bool{}}
	d.list = listProcs(marker, d.isRoot)
	time.Sleep(300 * time.Millisecond)
	d.scan()
	waitOnce(c) // the group's leader exits; the daemon is now outside the tree
	b, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	if p, ok := procStat(pid); !ok || p.comm != "sleep" {
		t.Fatalf("daemon %d not running: %+v", pid, p)
	}
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	if d.killAll() == 0 {
		t.Fatal("nothing killed")
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, ok := procStat(pid); !ok || isZombie(pid) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the daemon left in the launch's group survived")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func isZombie(pid int) bool {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return true
	}
	i := strings.LastIndexByte(string(b), ')')
	return i > 0 && strings.HasPrefix(strings.TrimSpace(string(b[i+1:])), "Z")
}

// safeToSignal refuses the pids killAll must never touch: nothing, init,
// this process, and its parent.
func TestSafeToSignalRefusesPid1SelfAndParent(t *testing.T) {
	if safeToSignal(0) {
		t.Error("pid 0 safe to signal")
	}
	if safeToSignal(1) {
		t.Error("pid 1 (init) safe to signal")
	}
	if safeToSignal(os.Getpid()) {
		t.Error("this process safe to signal")
	}
	if safeToSignal(os.Getppid()) {
		t.Error("the parent process safe to signal")
	}
	if !safeToSignal(os.Getpid() + 1) {
		t.Error("an ordinary other pid refused")
	}
}

// signalProc refuses to kill a pid whose kernel start time no longer
// matches what the scan saw — the process now at that pid is not the one
// being hunted (a reused pid after the original already exited).
func TestSignalProcRefusesAPidWhoseStartTimeChanged(t *testing.T) {
	sleep, err := exec.LookPath("sleep")
	if err != nil {
		t.Skip("no sleep")
	}
	c := exec.Command(sleep, "5")
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Process.Kill(); waitOnce(c) })
	pid := c.Process.Pid
	start, ok := procStart(pid)
	if !ok {
		t.Fatal("no start time")
	}
	if err := signalProc(pid, start+1); err == nil {
		t.Fatal("signalled a pid whose claimed start time did not match")
	}
	if p, ok := procStat(pid); !ok || p.comm != "sleep" {
		t.Fatal("the process was killed despite the start-time mismatch")
	}
}

func init() {
	fakeToolSetup = func(args []string) {
		for _, a := range args {
			if a == "hide" {
				_ = unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0)
			}
		}
	}
}

// A launch process that hides from the watcher — undumpable, so neither its
// binary nor its descriptors can be read — is not judged clean (a binary
// whose name says nothing: a reverse shell in an interpreter would look the
// same). By default it is an alert and the launch runs on (ssh-agent and
// gpg-agent hide so); a launch that enforces it has it killed.
func TestDetectorReportsAProcessItCannotSee(t *testing.T) {
	for _, mode := range []string{"", UnobservableEnforce} {
		marker := newMarker()
		c := exec.Command(fakeTool(t, "dep-sync"), "60", "hide")
		c.Env = append(os.Environ(), markerEnv+"="+marker)
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Process.Kill(); waitOnce(c) })
		time.Sleep(200 * time.Millisecond)
		if _, err := os.ReadDir("/proc/" + strconv.Itoa(c.Process.Pid) + "/fd"); err == nil {
			t.Skip("this watcher can read an undumpable process (it holds CAP_SYS_PTRACE over it)")
		}
		var kinds []string
		d := &detector{spec: DetectSpec{Unobservable: mode}, run: "r", allow: map[string]bool{}, marker: marker,
			signal: signalProc, reported: map[string]bool{},
			event: func(_ string, f map[string]any) { kinds = append(kinds, f["kind"].(string)+" "+f["action"].(string)) }}
		d.list = listProcs(marker, d.isRoot)
		// Its environment (the marker) is hidden too: it is the launch's as
		// the root its launcher names, or a descendant of one.
		d.started(c.Process.Pid)
		d.scan()
		want, killed := "unobservable "+DetectAlert, false
		if mode == UnobservableEnforce {
			want, killed = "unobservable "+DetectKill, true
		}
		if len(kinds) != 1 || kinds[0] != want {
			t.Fatalf("%q: events %v", mode, kinds)
		}
		ch := make(chan struct{})
		go func() { waitOnce(c); close(ch) }()
		select {
		case <-ch:
			if !killed {
				t.Fatalf("%q: the hidden process was killed", mode)
			}
		case <-time.After(2 * time.Second):
			if killed {
				t.Fatalf("%q: the hidden process was not killed", mode)
			}
		}
	}
}

// A process that has exited and waits to be reaped is not one that hides:
// the kernel refuses its descriptors, and every short-lived command a build
// runs is in that state for an instant.
func TestDetectorDoesNotReportAnExitedProcess(t *testing.T) {
	marker := newMarker()
	c := exec.Command("true")
	c.Env = append(os.Environ(), markerEnv+"="+marker)
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { waitOnce(c) })
	pid := strconv.Itoa(c.Process.Pid)
	deadline := time.Now().Add(5 * time.Second)
	for {
		b, _ := os.ReadFile("/proc/" + pid + "/stat")
		if i := strings.LastIndexByte(string(b), ')'); i >= 0 && strings.HasPrefix(string(b[i+1:]), " Z") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the child never exited")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := os.ReadDir("/proc/" + pid + "/fd"); err == nil {
		t.Skip("this kernel lets the watcher read an exited process's descriptors")
	}
	var kinds []string
	d := &detector{run: "r", allow: map[string]bool{}, marker: marker, signal: signalProc, reported: map[string]bool{},
		event: func(_ string, f map[string]any) { kinds = append(kinds, f["kind"].(string)+" "+f["reason"].(string)) }}
	d.list = listProcs(marker, d.isRoot)
	d.started(c.Process.Pid)
	d.scan()
	if len(kinds) != 0 {
		t.Fatalf("an exited process was reported: %v", kinds)
	}
}

// What /proc says of a process the watcher was refused: one that has exited
// (no memory, no other thread) is not hidden; one that still runs is, even
// when only its first thread has exited.
func TestHiddenByStatus(t *testing.T) {
	const what = "its descriptors cannot be read"
	for _, tc := range []struct {
		name, status, want string
	}{
		{"running, undumpable", "State:\tS (sleeping)\nUid:\t7\t7\t7\t7\nVmSize:\t  1024 kB\nThreads:\t1\nCapEff:\t0000000000000000\n", what},
		{"exited", "State:\tZ (zombie)\nUid:\t7\t7\t7\t7\nThreads:\t1\nCapEff:\t0000000000000000\n", ""},
		{"first thread exited, others run", "State:\tZ (zombie)\nUid:\t7\t7\t7\t7\nThreads:\t3\nCapEff:\t0000000000000000\n", what},
		{"another user's", "State:\tS (sleeping)\nUid:\t7\t0\t0\t0\nVmSize:\t  1024 kB\nThreads:\t1\nCapEff:\t0000000000000000\n", ""},
		{"holds a capability", "State:\tS (sleeping)\nUid:\t7\t7\t7\t7\nVmSize:\t  1024 kB\nThreads:\t1\nCapEff:\t0000000000003000\n", ""},
	} {
		if got := hiddenByStatus(tc.status, "7", what); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

// A watcher that cannot list processes reports itself blind after a
// passing failure or two: an alert by default, the launch killed when it
// enforces it. A platform with no watcher is not a blind one.
func TestDetectorThatCannotListIsBlind(t *testing.T) {
	for _, tc := range []struct {
		err    error
		mode   string
		action string // "" = no event
	}{
		{errors.New("no /proc"), "", DetectAlert},
		{errors.New("no /proc"), UnobservableEnforce, DetectKill},
		{errNoWatcher, UnobservableEnforce, ""},
	} {
		var events []string
		d := &detector{spec: DetectSpec{Unobservable: tc.mode}, run: "r", allow: map[string]bool{}, reported: map[string]bool{},
			event: func(_ string, f map[string]any) { events = append(events, f["kind"].(string)+" "+f["action"].(string)) }}
		d.list = func() ([]procInfo, error) { return nil, tc.err }
		for i := 0; i < blindScans-1; i++ {
			d.scan()
		}
		if len(events) != 0 {
			t.Fatalf("%v %q: blind after %d scans: %v", tc.err, tc.mode, blindScans-1, events)
		}
		d.scan()
		d.scan()
		want := []string{}
		if tc.action != "" {
			want = []string{"unobservable " + tc.action}
		}
		if strings.Join(events, ",") != strings.Join(want, ",") || d.hasKilled() != (tc.action == DetectKill) {
			t.Fatalf("%v %q: events %v, killed %v", tc.err, tc.mode, events, d.hasKilled())
		}
	}
}
