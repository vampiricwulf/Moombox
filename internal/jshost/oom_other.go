//go:build !linux

package jshost

// goesFirst has nothing to do here: it is Linux that ends a program when memory runs out.
func goesFirst(int) error { return nil }
