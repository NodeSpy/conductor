//go:build linux

package agentsandbox

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// listProcs reads /proc: every process's parent, start time and marker
// (or its being a root the launcher named), and — for the launch's own
// processes — its argv, binary and descriptors.
func listProcs(marker string, isRoot func(pid int) bool) func() ([]procInfo, error) {
	needle := []byte("\x00" + markerEnv + "=" + marker + "\x00")
	return func() ([]procInfo, error) {
		ents, err := os.ReadDir("/proc")
		if err != nil {
			return nil, err
		}
		uid := os.Getuid()
		var all []procInfo
		for _, e := range ents {
			pid, err := strconv.Atoi(e.Name())
			if err != nil {
				continue
			}
			p, ok := procStat(pid)
			if !ok {
				continue
			}
			if fi, err := os.Stat("/proc/" + e.Name()); err == nil {
				if st, ok := fi.Sys().(*syscall.Stat_t); ok && int(st.Uid) == uid {
					// Only this user's processes can carry the marker (a
					// launch's run as the operator, mapped).
					if env, err := os.ReadFile("/proc/" + e.Name() + "/environ"); err == nil {
						p.marked = bytes.Contains(append(append([]byte{0}, env...), 0), needle)
					}
				}
			}
			p.marked = p.marked || isRoot(pid)
			all = append(all, p)
		}
		launch := map[int]bool{}
		for _, p := range launchProcs(all) {
			launch[p.pid] = true
		}
		for i := range all {
			if launch[all[i].pid] {
				enrich(&all[i])
			}
		}
		return all, nil
	}
}

// procStat parses /proc/<pid>/stat: comm, ppid and start time.
func procStat(pid int) (procInfo, bool) {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return procInfo{}, false
	}
	open, close := bytes.IndexByte(b, '('), bytes.LastIndexByte(b, ')')
	if open < 0 || close < open {
		return procInfo{}, false
	}
	f := strings.Fields(string(b[close+1:]))
	// f[0] is the state (field 3): ppid is field 4, starttime field 22.
	if len(f) < 20 {
		return procInfo{}, false
	}
	ppid, _ := strconv.Atoi(f[1])
	pgid, _ := strconv.Atoi(f[2])
	start, _ := strconv.ParseUint(f[19], 10, 64)
	p := procInfo{pid: pid, ppid: ppid, pgid: pgid, start: start, comm: string(b[open+1 : close])}
	// num_threads is field 20, rss (pages) field 24.
	p.threads, _ = strconv.Atoi(f[17])
	if len(f) > 21 {
		pages, _ := strconv.ParseUint(f[21], 10, 64)
		p.rss = pages * uint64(os.Getpagesize())
	}
	return p, true
}

// enrich reads a launch process's argv, binary and descriptors.
func enrich(p *procInfo) {
	dir := "/proc/" + strconv.Itoa(p.pid)
	if b, err := os.ReadFile(dir + "/cmdline"); err == nil {
		p.args = strings.Split(strings.TrimRight(string(b), "\x00"), "\x00")
	}
	exe, err := os.Readlink(dir + "/exe")
	p.exe = exe
	if errors.Is(err, fs.ErrPermission) {
		// The operator's own process, alive, whose binary the watcher may
		// not read: it made itself undumpable (prctl), or runs a binary
		// that gained privilege. Either way it is not judged clean.
		p.hidden = hiddenReason(p.pid, "its binary cannot be read")
	}
	// The magic link reaches the binary whatever mount namespace it is in.
	p.id, _ = hostBinaries().identify(dir + "/exe")
	inet := inetInodes(dir)
	fds, err := os.ReadDir(dir + "/fd")
	if err != nil {
		if p.hidden == "" && errors.Is(err, fs.ErrPermission) {
			p.hidden = hiddenReason(p.pid, "its descriptors cannot be read")
		}
		return
	}
	for _, fd := range fds {
		n, err := strconv.Atoi(fd.Name())
		if err != nil {
			continue
		}
		link, err := os.Readlink(dir + "/fd/" + fd.Name())
		if err != nil {
			continue
		}
		kind := "other"
		switch {
		case strings.HasPrefix(link, "socket:["):
			kind = "unix"
			if inet[strings.TrimSuffix(strings.TrimPrefix(link, "socket:["), "]")] {
				kind = "inet"
				p.inetSocket = true
				p.inetFDs = append(p.inetFDs, n)
			}
		case link == "/dev/ptmx" || link == "/dev/pts/ptmx":
			p.ptyMaster = true
		}
		if n < 3 {
			p.stdio[n] = kind
		}
	}
}

// hiddenReason is why a launch process cannot be read, or "" when that says
// nothing against it: it runs with privilege the operator does not have (a
// set-user-ID or file-capability binary: what it does is not the agent's
// code, and the watcher, the operator's, cannot see into it by design), or it
// has exited and only waits to be reaped.
func hiddenReason(pid int, what string) string {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/status")
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
			// Reaped between the two reads: nothing is left to see.
			return ""
		}
		return what
	}
	return hiddenByStatus(string(b), strconv.Itoa(os.Getuid()), what)
}

// hiddenByStatus is hiddenReason on the text of /proc/<pid>/status.
//
// The kernel refuses the descriptors of a process that has exited (it has no
// address space, so /proc lists what it left as root's): every short-lived
// build tool is one for an instant, and it holds no descriptor and runs no
// code. Such a process shows no Vm* lines. One whose first thread exited
// while others run on shows none either and is refused the same way, and
// that one is still running: only a process with no other thread is done.
func hiddenByStatus(status, uid, what string) string {
	hasMemory, threads := false, 0
	for _, line := range strings.Split(status, "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		switch f[0] {
		case "Uid:":
			for _, u := range f[1:] {
				if u != uid {
					return ""
				}
			}
		case "CapEff:":
			if strings.Trim(f[1], "0") != "" {
				return ""
			}
		case "VmSize:":
			hasMemory = true
		case "Threads:":
			threads, _ = strconv.Atoi(f[1])
		}
	}
	if !hasMemory && threads <= 1 {
		return ""
	}
	return what
}

// inetInodes are the socket inodes of the process's network namespace's
// TCP and UDP sockets.
func inetInodes(dir string) map[string]bool {
	out := map[string]bool{}
	for _, t := range []string{"tcp", "tcp6", "udp", "udp6"} {
		b, err := os.ReadFile(filepath.Join(dir, "net", t))
		if err != nil {
			continue
		}
		for i, line := range strings.Split(string(b), "\n") {
			f := strings.Fields(line)
			if i == 0 || len(f) < 10 {
				continue
			}
			out[f[9]] = true
		}
	}
	return out
}

// signalProc SIGKILLs pid through a pidfd, after checking it is still the
// process the watcher saw (its start time).
func signalProc(pid int, start uint64) error {
	if !safeToSignal(pid) {
		return errors.New("refusing to signal")
	}
	fd, err := unix.PidfdOpen(pid, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	if p, ok := procStat(pid); !ok || p.start != start {
		return errors.New("not the process seen")
	}
	return unix.PidfdSendSignal(fd, unix.SIGKILL, nil, 0)
}

// procStart is pid's kernel start time.
func procStart(pid int) (uint64, bool) {
	p, ok := procStat(pid)
	return p.start, ok
}

// ownPgid is this process's group: never one of a launch's.
func ownPgid() int { return unix.Getpgrp() }

// safeToSignal: never pid 0 or 1 (a process group, everything, init),
// never this process or its parent.
func safeToSignal(pid int) bool {
	return pid > 1 && pid != os.Getpid() && pid != os.Getppid()
}

func init() {
	fifoReaders = func(path string) string {
		ents, err := os.ReadDir("/proc")
		if err != nil {
			return ""
		}
		var who []string
		for _, e := range ents {
			if pid, err := strconv.Atoi(e.Name()); err != nil || pid == os.Getpid() {
				continue // the watcher holds the write end
			}
			fds, err := os.ReadDir("/proc/" + e.Name() + "/fd")
			if err != nil {
				continue
			}
			for _, fd := range fds {
				if l, err := os.Readlink("/proc/" + e.Name() + "/fd/" + fd.Name()); err == nil && l == path {
					comm, _ := os.ReadFile("/proc/" + e.Name() + "/comm")
					who = append(who, e.Name()+" "+strings.TrimSpace(string(comm)))
					break
				}
			}
		}
		if len(who) == 0 {
			return ""
		}
		return " by pid " + strings.Join(who, ", ")
	}
}
