// Package goja makes the engine on which Go tests run the dashboard's scripts. The program
// has nothing of it: scripts run in the script worker there, on another engine.
package goja

import "github.com/dop251/goja"

// MaxCallStackSize is how deep the calls of a script may go (owner ruling RV-13). goja's own
// limit is so high that an endless recursion took 306 MB in 5 s before anything stopped it.
// With this one it ends within milliseconds, with an error that no script can catch.
const MaxCallStackSize = 10000

// NewPlainRuntime returns an engine with that limit, and with nothing in it but what belongs
// to the language.
func NewPlainRuntime() *goja.Runtime {
	vm := goja.New()
	vm.SetMaxCallStackSize(MaxCallStackSize)
	return vm
}
