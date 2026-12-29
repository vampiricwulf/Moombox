package cipher

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"
)

// CompiledPlayer is a player as the script worker loads it.
type CompiledPlayer struct {
	By      string     // who prepared it: wire.ByPort or wire.ByEjs
	Body    PlayerBody // what it was made from, without JS
	Checked time.Time  // when YouTube last said that Body is the current script
	Code    []byte
}

// CompiledStore keeps compiled players in a folder.
//
// This one is a stand-in with the final names. It keeps what it is given, and checks
// and sweeps nothing.
type CompiledStore struct{ dir string }

// NewCompiledStore returns a store for the folder dir. With "" it keeps nothing.
func NewCompiledStore(dir string, logger interface {
	Debug(msg string, args ...any)
	Info(msg string, args ...any)
	Warn(msg string, args ...any)
	Error(msg string, args ...any)
}) *CompiledStore {
	return &CompiledStore{dir}
}

func (c *CompiledStore) path(playerID, variant string) string {
	return filepath.Join(c.dir, playerID+"-"+variant+".qjs")
}

func (c *CompiledStore) Get(playerID, variant string) (*CompiledPlayer, bool) {
	var p CompiledPlayer
	text, err := os.ReadFile(c.path(playerID, variant))
	if c.dir == "" || err != nil || json.Unmarshal(text, &p) != nil {
		return nil, false
	}
	return &p, true
}

func (c *CompiledStore) Put(playerID, variant string, p *CompiledPlayer) {
	if c.dir == "" {
		return
	}
	text, _ := json.Marshal(p)
	_ = os.WriteFile(c.path(playerID, variant), text, 0o600)
}

func (c *CompiledStore) Remove(playerID, variant string) {
	if c.dir != "" {
		_ = os.Remove(c.path(playerID, variant))
	}
}

func (c *CompiledStore) Sweep(now time.Time) {}
