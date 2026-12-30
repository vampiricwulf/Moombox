package jshost_test

import (
	"os/exec"
	"slices"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// running reports whether the process pid runs the program exe, and has done so since
// then or longer. The number alone would not do. Windows soon gives it to another
// process, and that can be a worker of the same tests, which somebody runs beside these.
func running(pid int, exe string, then time.Time) bool {
	process, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		return false
	}
	defer windows.CloseHandle(process)
	if event, err := windows.WaitForSingleObject(process, 0); err == nil && event == windows.WAIT_OBJECT_0 {
		return false // it has ended, and somebody still has a handle
	}
	var created, exited, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(process, &created, &exited, &kernel, &user); err != nil || created.Nanoseconds() > then.UnixNano() {
		return false
	}
	path := make([]uint16, windows.MAX_LONG_PATH)
	size := uint32(len(path))
	if err := windows.QueryFullProcessImageName(process, 0, &path[0], &size); err != nil {
		return false // it ends just now
	}
	return strings.EqualFold(windows.UTF16ToString(path[:size]), exe)
}

// sharesTerminal reports whether a Ctrl+C in the terminal of the process pid reaches this
// one too.
func sharesTerminal(pid int) bool {
	pids := make([]uint32, 64)
	list := windows.NewLazySystemDLL("kernel32.dll").NewProc("GetConsoleProcessList")
	n, _, _ := list.Call(uintptr(unsafe.Pointer(&pids[0])), uintptr(len(pids)))
	return slices.Contains(pids[:min(int(n), len(pids))], uint32(pid))
}

// giveTerminal gives a program a console of its own, which nobody sees.
func giveTerminal(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW}
}
