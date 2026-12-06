package collab

import (
	"errors"
	"unicode/utf8"
)

// The y-sync / y-websocket frames as yrs 0.28 read and wrote them. The hub reads every message of a frame the way yrs did: a frame that ends in
// the middle of a message ends the frame without an error, any other decoding error is a malformed message.

const (
	msgSync           = 0
	msgAwareness      = 1
	msgAuth           = 2
	msgQueryAwareness = 3

	syncStep1  = 0
	syncStep2  = 1
	syncUpdate = 2
)

var (
	errEndOfBuffer = errors.New("end of buffer")
	errMalformed   = errors.New("malformed message")
)

type reader struct {
	buf []byte
	pos int
}

func (r *reader) varUint(maxBits uint) (uint64, error) {
	var value uint64
	var shift uint
	for {
		if r.pos >= len(r.buf) {
			return 0, errEndOfBuffer
		}
		b := r.buf[r.pos]
		r.pos++
		if shift >= 64 {
			return 0, errMalformed
		}
		value |= uint64(b&0x7f) << shift
		shift += 7
		if b < 0x80 {
			break
		}
	}
	if maxBits < 64 && value >= 1<<maxBits {
		return 0, errMalformed
	}
	return value, nil
}

func (r *reader) buffer() ([]byte, error) {
	n, err := r.varUint(64)
	if err != nil {
		return nil, err
	}
	if uint64(len(r.buf)-r.pos) < n {
		return nil, errEndOfBuffer
	}
	out := r.buf[r.pos : r.pos+int(n)]
	r.pos += int(n)
	return out, nil
}

func (r *reader) str() (string, error) {
	b, err := r.buffer()
	if err != nil {
		return "", err
	}
	if !utf8.Valid(b) {
		return "", errMalformed
	}
	return string(b), nil
}

// awarenessEntry is one client of an awareness update; json "null" removes the client's state.
type awarenessEntry struct {
	client uint64
	clock  uint32
	json   string
}

// message is one decoded y-websocket message.
type message struct {
	kind int // msgSync, msgAwareness, msgAuth, msgQueryAwareness, or another tag (custom: ignored)
	sync int // syncStep1, syncStep2, syncUpdate
	// payload: the state vector (step 1, as sent) or the update (step 2, update).
	payload   []byte
	awareness []awarenessEntry
}

// readMessages decodes the messages of one frame. ok is false for a malformed message; the messages before
// it are returned.
func readMessages(frame []byte) (messages []message, ok bool) {
	r := &reader{buf: frame}
	for r.pos < len(r.buf) {
		m, err := readMessage(r)
		if errors.Is(err, errEndOfBuffer) {
			return messages, true
		}
		if err != nil {
			return messages, false
		}
		messages = append(messages, m)
	}
	return messages, true
}

func readMessage(r *reader) (message, error) {
	tag, err := r.varUint(8)
	if err != nil {
		return message{}, err
	}
	m := message{kind: int(tag)}
	switch tag {
	case msgSync:
		sub, err := r.varUint(8)
		if err != nil {
			return m, err
		}
		if sub > syncUpdate {
			return m, errMalformed
		}
		m.sync = int(sub)
		if m.payload, err = r.buffer(); err != nil {
			return m, err
		}
		if sub == syncStep1 {
			if err := checkStateVector(m.payload); err != nil {
				return m, err
			}
		}
	case msgAwareness:
		data, err := r.buffer()
		if err != nil {
			return m, err
		}
		if m.awareness, err = decodeAwareness(data); err != nil {
			return m, err
		}
	case msgAuth:
		reason, err := r.varUint(8)
		if err != nil {
			return m, err
		}
		if reason == 0 {
			if _, err := r.str(); err != nil {
				return m, err
			}
		}
	case msgQueryAwareness:
	default:
		if _, err := r.buffer(); err != nil {
			return m, err
		}
	}
	return m, nil
}

// checkStateVector decodes a v1 state vector as yrs did.
func checkStateVector(data []byte) error {
	r := &reader{buf: data}
	n, err := r.varUint(64)
	if err != nil {
		return err
	}
	for range n {
		if _, err := r.varUint(64); err != nil {
			return err
		}
		if _, err := r.varUint(32); err != nil {
			return err
		}
	}
	return nil
}

func decodeAwareness(data []byte) ([]awarenessEntry, error) {
	r := &reader{buf: data}
	n, err := r.varUint(64)
	if err != nil {
		return nil, err
	}
	if n > uint64(len(data)) {
		return nil, errMalformed // try_reserve: a count no buffer can hold
	}
	entries := make([]awarenessEntry, 0, n)
	for range n {
		client, err := r.varUint(64)
		if err != nil {
			return nil, err
		}
		clock, err := r.varUint(32)
		if err != nil {
			return nil, err
		}
		json, err := r.str()
		if err != nil {
			return nil, err
		}
		// As in yrs, a client given twice keeps its last entry.
		replaced := false
		for i := range entries {
			if entries[i].client == client {
				entries[i] = awarenessEntry{client, uint32(clock), json}
				replaced = true
			}
		}
		if !replaced {
			entries = append(entries, awarenessEntry{client, uint32(clock), json})
		}
	}
	return entries, nil
}

func appendVarUint(dst []byte, v uint64) []byte {
	for v >= 0x80 {
		dst = append(dst, byte(v)|0x80)
		v >>= 7
	}
	return append(dst, byte(v))
}

func appendBuffer(dst, b []byte) []byte { return append(appendVarUint(dst, uint64(len(b))), b...) }

func syncFrame(sub int, payload []byte) []byte {
	return appendBuffer([]byte{msgSync, byte(sub)}, payload)
}

func encodeAwareness(entries []awarenessEntry) []byte {
	update := appendVarUint(nil, uint64(len(entries)))
	for _, e := range entries {
		update = appendVarUint(update, e.client)
		update = appendVarUint(update, uint64(e.clock))
		update = appendBuffer(update, []byte(e.json))
	}
	return appendBuffer([]byte{msgAwareness}, update)
}

// awarenessState is one client's state as yrs kept it.
type awarenessState struct {
	clock uint32
	json  string
	live  bool // false: removed (data None), the clock kept
}

// awareness is the awareness state of a document without a local state (the server never sets one).
type awareness map[uint64]*awarenessState

// apply applies an awareness update.
func (a awareness) apply(entries []awarenessEntry) {
	for _, e := range entries {
		removal := e.json == "null"
		state, ok := a[e.client]
		if !ok {
			a[e.client] = &awarenessState{clock: e.clock, json: e.json, live: !removal}
			continue
		}
		removed := state.clock == e.clock && removal && state.live
		if state.clock < e.clock || removed {
			state.live = !removal
			if !removal {
				state.json = e.json
			}
			state.clock = e.clock
		}
	}
}

// remove removes a client's state.
func (a awareness) remove(client uint64) {
	state, ok := a[client]
	if !ok {
		a[client] = &awarenessState{clock: 1}
		return
	}
	state.live = false
	state.clock++
}

// update returns the state of the clients (all live clients for nil).
func (a awareness) update(clients []uint64) []awarenessEntry {
	if clients == nil {
		for client, state := range a {
			if state.live {
				clients = append(clients, client)
			}
		}
	}
	entries := make([]awarenessEntry, 0, len(clients))
	for _, client := range clients {
		state, ok := a[client]
		if !ok {
			continue
		}
		json := "null"
		if state.live {
			json = state.json
		}
		entries = append(entries, awarenessEntry{client, state.clock, json})
	}
	return entries
}
