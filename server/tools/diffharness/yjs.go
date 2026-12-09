package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
)

// A server's Yjs document has a random client id, and it appears in every sync frame and stored snapshot.
// The normalizer learns the ids from the server's sync frames and writes them as <client:N>, so two servers
// whose documents hold the same content give the same text.

func readVarUint(b []byte, i int) (uint64, int, bool) {
	var value uint64
	for shift := uint(0); i < len(b) && shift < 64; shift += 7 {
		c := b[i]
		i++
		value |= uint64(c&0x7f) << shift
		if c < 0x80 {
			return value, i, true
		}
	}
	return 0, i, false
}

func appendVarUint(dst []byte, v uint64) []byte {
	for v >= 0x80 {
		dst = append(dst, byte(v)|0x80)
		v >>= 7
	}
	return append(dst, byte(v))
}

// syncPayload splits a y-protocol sync frame: [0 sync][sub][length][payload].
func syncPayload(frame []byte) (sub uint64, payload []byte, ok bool) {
	kind, i, ok := readVarUint(frame, 0)
	if !ok || kind != 0 {
		return 0, nil, false
	}
	sub, i, ok = readVarUint(frame, i)
	if !ok || sub > 2 {
		return 0, nil, false
	}
	length, i, ok := readVarUint(frame, i)
	if !ok || uint64(len(frame)-i) != length {
		return 0, nil, false
	}
	return sub, frame[i:], true
}

// learnYjs learns the client ids of a sync frame: all ids of a state vector (step 1), the client of each
// struct group of an update (step 2, update).
func (n *Normalizer) learnYjs(frame []byte) {
	sub, payload, ok := syncPayload(frame)
	if !ok {
		return
	}
	count, i, ok := readVarUint(payload, 0)
	if !ok || count > 64 {
		return
	}
	for range count {
		if sub == 0 {
			client, next, ok := readVarUint(payload, i)
			if !ok {
				return
			}
			n.learnClient(client)
			if _, i, ok = readVarUint(payload, next); !ok {
				return
			}
			continue
		}
		// An update: only the first group's header can be read without decoding its structs.
		if _, next, ok := readVarUint(payload, i); ok {
			if client, _, ok := readVarUint(payload, next); ok {
				n.learnClient(client)
			}
		}
		return
	}
}

func (n *Normalizer) learnClient(client uint64) {
	if client < 1<<16 {
		return // too short to replace safely
	}
	if _, ok := n.clients[client]; !ok {
		n.clients[client] = fmt.Sprintf("<client:%d>", len(n.clients)+1)
	}
}

// Binary gives the comparable text of binary data: hex with the learned Yjs client ids and new ids
// replaced. A sync frame loses its length prefix (it changes with the size of the client id); an awareness
// frame shows its JSON states normalized.
func (n *Normalizer) Binary(data []byte) string {
	n.learnYjs(data)
	if text, ok := n.awareness(data); ok {
		return text
	}
	prefix := ""
	if sub, payload, ok := syncPayload(data); ok {
		prefix, data = fmt.Sprintf("yjs-sync-%d:", sub), payload
	}
	return prefix + n.binaryText(data)
}

func (n *Normalizer) binaryText(data []byte) string {
	type pattern struct {
		bytes       []byte
		placeholder string
	}
	patterns := make([]pattern, 0, len(n.clients))
	for client, placeholder := range n.clients {
		patterns = append(patterns, pattern{appendVarUint(nil, client), placeholder})
	}
	sort.Slice(patterns, func(i, j int) bool { return len(patterns[i].bytes) > len(patterns[j].bytes) })
	ids := uuidPattern.FindAllIndex(data, -1)
	var out strings.Builder
next:
	for i := 0; i < len(data); {
		for len(ids) > 0 && ids[0][0] < i {
			ids = ids[1:]
		}
		if len(ids) > 0 && ids[0][0] == i {
			out.WriteString("'" + n.String("", string(data[i:ids[0][1]]), false) + "'")
			i = ids[0][1]
			continue
		}
		for _, p := range patterns {
			if len(data)-i >= len(p.bytes) && string(data[i:i+len(p.bytes)]) == string(p.bytes) {
				out.WriteString(p.placeholder)
				i += len(p.bytes)
				continue next
			}
		}
		out.WriteString(hex.EncodeToString(data[i : i+1]))
		i++
	}
	return out.String()
}

// awareness renders a y-protocol awareness frame: [1][length][count]([client][clock][state JSON])*.
func (n *Normalizer) awareness(frame []byte) (string, bool) {
	kind, i, ok := readVarUint(frame, 0)
	if !ok || kind != 1 {
		return "", false
	}
	length, i, ok := readVarUint(frame, i)
	if !ok || uint64(len(frame)-i) != length {
		return "", false
	}
	payload := frame[i:]
	count, i, ok := readVarUint(payload, 0)
	if !ok || count > 1024 {
		return "", false
	}
	var out strings.Builder
	out.WriteString("yjs-awareness:")
	for range count {
		client, next, ok := readVarUint(payload, i)
		if !ok {
			return "", false
		}
		clock, next, ok := readVarUint(payload, next)
		if !ok {
			return "", false
		}
		size, next, ok := readVarUint(payload, next)
		if !ok || uint64(len(payload)-next) < size {
			return "", false
		}
		state := payload[next : next+int(size)]
		i = next + int(size)
		clientText := fmt.Sprint(client)
		if placeholder, known := n.clients[client]; known {
			clientText = placeholder
		}
		fmt.Fprintf(&out, " client=%s clock=%d state=", clientText, clock)
		value, err := decodeJSON(state)
		if err != nil {
			out.WriteString(n.binaryText(state))
			continue
		}
		out.WriteString(show(n.awarenessState(n.Value("", value, false))))
	}
	return out.String(), i == len(payload)
}

// awarenessState hides the keys of an awareness state that the server derives from random data (the user
// color comes from the user id).
func (n *Normalizer) awarenessState(value any) any {
	switch v := value.(type) {
	case map[string]any:
		for key, item := range v {
			if n.awarenessVolatile[key] {
				v[key] = "<random>"
				continue
			}
			v[key] = n.awarenessState(item)
		}
	case []any:
		for i, item := range v {
			v[i] = n.awarenessState(item)
		}
	}
	return value
}

// blobText is the dump form of a binary column: short canonical text, or a digest of it.
func (n *Normalizer) blobText(data []byte) string {
	text := n.Binary(data)
	if len(text) <= 64 {
		return "<blob " + text + ">"
	}
	return fmt.Sprintf("<blob sha256:%x>", sha256.Sum256([]byte(text)))
}
