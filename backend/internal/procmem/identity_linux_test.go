//go:build linux

package procmem

import (
	"io"
	"os"
	"os/exec"
	"strconv"
	"testing"
)

// Found in CI: an unrelated process that exited between the open and the read
// of its stat file counted as unreadable, which failed a reviewer's force-stop.
func TestProcessExitingBeforeTheReadIsGone(t *testing.T) {
	child := exec.Command("sleep", "600")
	if err := child.Start(); err != nil {
		t.Fatalf("start child: %v", err)
	}
	stat, openErr := os.Open("/proc/" + strconv.Itoa(child.Process.Pid) + "/stat")
	_ = child.Process.Kill()
	_ = child.Wait()
	if openErr != nil {
		t.Fatalf("open stat: %v", openErr)
	}
	defer func() { _ = stat.Close() }()
	if _, err := io.ReadAll(stat); !processGone(err) {
		t.Fatalf("reading an exited process's stat = %v, want it recognized as gone", err)
	}
}

// Parent and start time come from one /proc read; a command name with spaces
// or parentheses must not shift the fields, and a zombie is not alive.
func TestParseProcStat(t *testing.T) {
	stat := "4242 (a (weird) name) S 17 4242 4242 0 -1 4194560 100 0 0 0 1 2 0 0 20 0 1 0 987654 1000 10 18446744073709551615"
	if id, alive, ok := parseProcStat(stat); !ok || !alive || id.PPID != 17 || id.Start != "987654" {
		t.Fatalf("parse = %+v alive=%v ok=%v; want ppid 17 start 987654", id, alive, ok)
	}
	if _, alive, ok := parseProcStat("4243 (gone) Z 1 4243 4243 0 -1 4194560 0 0 0 0 0 0 0 0 20 0 1 0 987655 0 0 0"); !ok || alive {
		t.Fatal("a zombie is alive")
	}
}
