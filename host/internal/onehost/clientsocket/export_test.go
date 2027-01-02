package clientsocket

// Followed answers how many connections s remembers.
func (s *Sockets) Followed() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.conns)
}
