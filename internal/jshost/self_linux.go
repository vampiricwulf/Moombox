package jshost

// SelfPath returns the program that runs, also when an update has put another one in its
// place or taken it away.
func SelfPath() (string, error) { return procSelf, nil }
