package signaling

// held.go — which rooms this gateway holds, so the api can relay a /rtc socket
// for a room to the gateway that has it. The heartbeat lists HeldRooms every
// beat; Hold covers the gap between a ring and the next beat, since an agent
// can answer within milliseconds of being rung.

import "github.com/shridarpatil/tring/internal/media/room"

// RoomHolder is told the moment this gateway starts holding a room, so a
// socket for it can be relayed here before the next heartbeat lists it.
type RoomHolder interface{ Hold(room string) }

// HeldRooms lists every room this gateway holds: rooms with participants,
// rooms that so far exist only as a ring invite, and rooms with a live phone
// leg (an SFU port) and nobody else, such as a caller in IVR, queued or on
// hold, or the customer leg of a connect or campaign call. A supervisor
// joining any of those must be relayed here.
func (s *Server) HeldRooms() []string {
	ids := s.rooms.IDs()
	// The SFU's port table is the one record of live phone legs; read it
	// before s.mu so its lock is never taken under ours.
	ports := s.sfu.Ports()
	seen := make(map[room.RoomID]bool, len(ids)+len(ports))
	out := make([]string, 0, len(ids)+len(ports))
	add := func(id room.RoomID) {
		if !seen[id] {
			seen[id] = true
			out = append(out, string(id))
		}
	}
	for _, id := range ids {
		add(id)
	}
	for id := range ports {
		add(id)
	}
	s.mu.Lock()
	for id := range s.invites {
		add(id)
	}
	s.mu.Unlock()
	return out
}

// holdRoom announces id before an agent is rung into it: the agent's answer
// may reach the api before the next heartbeat lists the room. A network call,
// so never under s.mu. nil Rooms (no Redis) announces nothing.
func (s *Server) holdRoom(id room.RoomID) {
	if s.cfg.Rooms != nil {
		s.cfg.Rooms.Hold(string(id))
	}
}
