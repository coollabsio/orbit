package sfu

// room.go: the connections of one call, in the engine.

import (
	"github.com/coollabsio/orbit/server/internal/platform/id"
)

// signal takes a signal from a device of call.
func (s *SFU) signal(call, participant id.ID, kind, payload string) {
	if kind != "description" {
		// ICE-lite: the SFU learns a device's address from its checks; its candidates are not needed.
		return
	}
	// The device made a new connection (its network changed, its page slept): the old one is gone, even if nothing
	// said so yet.
	connection := offeredConnection(payload)
	if p := s.find(call, participant); p != nil && p.replacedBy(connection) {
		s.leave(call, participant)
	}
	p := s.find(call, participant)
	if p == nil {
		var err error
		if p, err = s.newPeer(call, participant, connection); err != nil {
			return
		}
		for _, other := range s.rooms[call] {
			for _, t := range other.tracksIn {
				s.openTrack(p, other, t)
			}
		}
		s.rooms[call] = append(s.rooms[call], p)
	}
	if answer := s.describe(p, payload); answer != "" {
		s.send(call, participant, answer)
	}
}

// leave: the device leaves its call's room; its connection closes and its tracks stop for the others.
func (s *SFU) leave(call, participant id.ID) {
	var kept []*peer
	for _, p := range s.rooms[call] {
		if p.id == participant {
			p.close()
		} else {
			kept = append(kept, p)
		}
	}
	for _, p := range kept {
		s.closeTracksOf(p, participant, nil)
	}
	s.rooms[call] = kept
}

// drop closes every connection of call.
func (s *SFU) drop(call id.ID) {
	for _, p := range s.rooms[call] {
		p.close()
	}
	delete(s.rooms, call)
}

// settle brings a call up to date after a change: the dead connections leave, the others offer what changed, and the
// read loops learn where each track goes.
func (s *SFU) settle(call id.ID) {
	for range 3 {
		for _, p := range s.rooms[call] {
			if p.dead {
				s.leave(call, p.id)
			}
		}
		failed := false
		for _, p := range s.rooms[call] {
			if err := s.negotiate(p); err != nil {
				p.dead = true
				failed = true
			}
		}
		if !failed {
			break
		}
	}
	room := s.rooms[call]
	if len(room) == 0 {
		delete(s.rooms, call)
		return
	}
	publish(room)
}

// publish tells each sender's read loops which tracks forward each of its sections, and the tracks whether they
// send.
func publish(room []*peer) {
	for _, origin := range room {
		outs := map[string][]*trackOut{}
		for _, p := range room {
			if p == origin {
				continue
			}
			for _, o := range p.tracksOut {
				if o.origin == origin {
					outs[o.originMid] = append(outs[o.originMid], o)
				}
			}
		}
		for _, t := range origin.tracksIn {
			origin.input(t.mid)
		}
		origin.inputs.Range(func(key, value any) bool {
			in := value.(*input)
			if list := outs[key.(string)]; len(list) > 0 && in.active.Load() {
				in.outs.Store(&list)
			} else {
				in.outs.Store(nil)
			}
			return true
		})
	}
	for _, p := range room {
		for _, o := range p.tracksOut {
			o.mu.Lock()
			o.sending = o.state == open || o.state == negotiating
			o.mu.Unlock()
		}
	}
}
