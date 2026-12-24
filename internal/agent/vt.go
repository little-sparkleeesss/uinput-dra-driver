package agent

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

var devTTYRe = regexp.MustCompile(`^/dev/tty([0-9]+)$`)

// detectActiveVTSessions lists processes/sessions that can receive input from
// a virtual console (ttyN, major 4 minor 0..63): processes whose controlling
// terminal is a VT, processes holding an open fd on /dev/ttyN (e.g. kmscon,
// getty), and the active kernel console if it is a VT.
func detectActiveVTSessions(procRoot, sysfsRoot string) []string {
	entries, err := os.ReadDir(procRoot)
	if err != nil {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	add := func(v string) {
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 0 {
			continue
		}
		comm := ""
		if b, err := os.ReadFile(filepath.Join(procRoot, e.Name(), "comm")); err == nil {
			comm = strings.TrimSpace(string(b))
		}
		// 1) Controlling terminal is a VT.
		if statB, err := os.ReadFile(filepath.Join(procRoot, e.Name(), "stat")); err == nil {
			s := string(statB)
			rp := strings.LastIndexByte(s, ')')
			if rp >= 0 && rp+2 < len(s) {
				rest := strings.Fields(s[rp+1:])
				if len(rest) >= 5 {
					if ttyNr, err := strconv.ParseInt(rest[4], 10, 64); err == nil && ttyNr != 0 {
						uu := uint32(ttyNr)
						major := (uu >> 8) & 0xfff
						minor := (uu & 0xff) | ((uu >> 12) & 0xfff00)
						if major == 4 && minor <= 63 && minor >= 1 {
							add("tty" + strconv.Itoa(int(minor)) + ":" + comm + ":pid=" + e.Name())
						}
					}
				}
			}
		}
		// 2) Process holds an open fd to /dev/ttyN (kmscon, getty, login shells).
		fdDir := filepath.Join(procRoot, e.Name(), "fd")
		fdEntries, err := os.ReadDir(fdDir)
		if err != nil {
			continue
		}
		for _, fd := range fdEntries {
			target, err := os.Readlink(filepath.Join(fdDir, fd.Name()))
			if err != nil {
				continue
			}
			m := devTTYRe.FindStringSubmatch(target)
			if len(m) != 2 {
				continue
			}
			n, err := strconv.Atoi(m[1])
			if err != nil || n < 1 || n > 63 {
				continue
			}
			add("tty" + strconv.Itoa(n) + ":" + comm + ":fd-pid=" + e.Name())
		}
	}
	// 3) Active kernel console if it includes a VT ttyN.
	if b, err := os.ReadFile(filepath.Join(sysfsRoot, "class/tty/console/active")); err == nil {
		for _, tok := range strings.Fields(string(b)) {
			m := devTTYRe.FindStringSubmatch("/dev/" + tok)
			if len(m) == 2 {
				if n, err := strconv.Atoi(m[1]); err == nil && n >= 1 && n <= 63 {
					add("console-active:tty" + strconv.Itoa(n))
				}
			}
		}
	}
	sort.Strings(out)
	return out
}

// readConsoleActive returns the content of /sys/class/tty/console/active.
func readConsoleActive(sysfsRoot string) string {
	b, err := os.ReadFile(filepath.Join(sysfsRoot, "class/tty/console/active"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}
