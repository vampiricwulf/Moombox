package jsengine

// turn is held by the engine that runs script, one at a time of all that New
// made.
//
// modernc.org/libc v1.80.1 converts every local date of the process in the same
// two buffers here (localtime and _tm in its libc_windows.go). Two engines that
// did so at the same moment would get each other's dates. That could give a
// wrong answer for a player's n, or a wrong time zone in what BotGuard reports.
var turn = make(chan struct{}, 1)
