package jshost

import (
	"fmt"
	"os"
)

// goesFirst has Linux end this process before any other when memory runs out. Otherwise it
// ends the largest one, and beside running downloads that is Moombox itself, with all of
// its recordings. A worker is replaced with the next request. It takes no rights, because
// the value is only raised.
func goesFirst(pid int) error {
	return os.WriteFile(fmt.Sprintf("/proc/%d/oom_score_adj", pid), []byte("1000"), 0)
}
