//go:build !linux

package computerfake

import "errors"

// pool is not made where memory cannot be sealed; a client there uses the WebSocket binding.
type pool struct {
	id      uint64
	readers int
	busy    map[int]bool
}

func (c *Computer) newPool(int) (*pool, error) {
	return nil, errors.New("this system cannot seal memory; use the WebSocket binding")
}

func (p *pool) opened(*lease) mediaOut { return mediaOut{} }
func (p *pool) take([]byte, bool) int  { return -1 }
func (p *pool) unmap()                 {}
