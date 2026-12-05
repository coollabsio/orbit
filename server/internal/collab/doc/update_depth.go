package doc

import (
	"errors"
	"sort"
	"unicode/utf16"
	"unicode/utf8"
)

// ErrUpdateDecode is returned by UpdateTooDeep for bytes yrs could not decode as a v1 update.
var ErrUpdateDecode = errors.New("malformed v1 update")

// Block info bits and reference numbers.
const (
	blockGCRefNumber   = 0
	blockSkipRefNumber = 10
	hasOrigin          = 0b1000_0000
	hasRightOrigin     = 0b0100_0000
	hasParentSub       = 0b0010_0000
	typeRefXMLElement  = 3
)

// UpdateTooDeep reports whether update (v1) nests shared types more than MaxXMLDepth levels
// below where it attaches to the document, or holds an Any value nested that deep. A Yjs
// library recurses once per level to decode such a value and to delete or collect such a
// subtree, so the hub runs this before the document sees an update. It reads the blocks like
// yrs did when it decoded an update, without recursion; an error means yrs would not decode the update.
func UpdateTooDeep(update []byte) (bool, error) {
	type id struct {
		client uint64
		clock  uint32
	}
	type link struct {
		kind int // 0 root, 1 parent (one level deeper), 2 sibling (same level)
		id   id
	}
	type entry struct {
		clock, len uint32
		link       link
		depth      int // -1 until computed
	}
	r := &lib0Reader{buf: update}
	clients := map[uint64][]entry{}
	var order []uint64
	sections, err := r.varU32()
	if err != nil {
		return false, err
	}
	for range sections {
		blocks, err := r.varU32()
		if err != nil {
			return false, err
		}
		client, err := r.varU64()
		if err != nil {
			return false, err
		}
		clock, err := r.varU32()
		if err != nil {
			return false, err
		}
		if _, ok := clients[client]; !ok {
			clients[client] = nil
			order = append(order, client)
		}
		for range blocks {
			info, err := r.u8()
			if err != nil {
				return false, err
			}
			var length uint32
			switch info {
			case blockSkipRefNumber, blockGCRefNumber:
				if length, err = r.varU32(); err != nil {
					return false, err
				}
			default:
				var origin, right *id
				if info&hasOrigin != 0 {
					o, err := r.id()
					if err != nil {
						return false, err
					}
					origin = &id{o.client, o.clock}
				}
				if info&hasRightOrigin != 0 {
					o, err := r.id()
					if err != nil {
						return false, err
					}
					right = &id{o.client, o.clock}
				}
				var l link
				switch {
				case origin != nil:
					l = link{2, *origin}
				case right != nil:
					l = link{2, *right}
				default:
					parentInfo, err := r.varU32()
					if err != nil {
						return false, err
					}
					if parentInfo == 1 {
						if err := r.skipString(); err != nil {
							return false, err
						}
						l = link{kind: 0}
					} else {
						parent, err := r.id()
						if err != nil {
							return false, err
						}
						l = link{1, id{parent.client, parent.clock}}
					}
					if info&hasParentSub != 0 {
						if err := r.skipString(); err != nil {
							return false, err
						}
					}
				}
				n, deep, err := r.contentLen(info)
				if err != nil {
					return false, err
				}
				if deep {
					return true, nil
				}
				if n == 0 {
					// yrs drops empty items without advancing the clock.
					continue
				}
				clients[client] = append(clients[client], entry{clock, n, l, -1})
				length = n
			}
			next := clock + length
			if next < clock {
				return false, ErrUpdateDecode
			}
			clock = next
		}
	}
	total := 0
	for _, client := range order {
		entries := clients[client]
		sort.SliceStable(entries, func(i, j int) bool { return entries[i].clock < entries[j].clock })
		total += len(entries)
	}
	type key struct {
		client uint64
		index  int
	}
	find := func(target id) (key, bool) {
		entries := clients[target.client]
		index := sort.Search(len(entries), func(i int) bool { return entries[i].clock > target.clock }) - 1
		if index < 0 || target.clock-entries[index].clock >= entries[index].len {
			return key{}, false
		}
		return key{target.client, index}, true
	}
	for _, client := range order {
		for index := range clients[client] {
			// Follows the links with an explicit stack; a chain longer than the update is a cycle.
			stack := []key{{client, index}}
			for len(stack) > 0 {
				top := stack[len(stack)-1]
				e := &clients[top.client][top.index]
				if e.depth >= 0 {
					stack = stack[:len(stack)-1]
					continue
				}
				var target key
				found, step := false, 0
				switch e.link.kind {
				case 1:
					target, found = find(e.link.id)
					step = 1
				case 2:
					target, found = find(e.link.id)
				}
				depth := step
				if found {
					targetDepth := clients[target.client][target.index].depth
					if targetDepth < 0 {
						if len(stack) > total {
							return false, ErrUpdateDecode
						}
						stack = append(stack, target)
						continue
					}
					depth = targetDepth + step
				}
				if depth > MaxXMLDepth {
					return true, nil
				}
				e.depth = depth
				stack = stack[:len(stack)-1]
			}
		}
	}
	return false, nil
}

// lib0Reader reads lib0 v1 encoding like yrs's DecoderV1 (the same errors for the same bytes).
type lib0Reader struct {
	buf []byte
	pos int
}

type lib0ID struct {
	client uint64
	clock  uint32
}

func (r *lib0Reader) u8() (byte, error) {
	if r.pos >= len(r.buf) {
		return 0, ErrUpdateDecode
	}
	b := r.buf[r.pos]
	r.pos++
	return b, nil
}

func (r *lib0Reader) exact(n uint64) ([]byte, error) {
	if n > uint64(len(r.buf)-r.pos) {
		return nil, ErrUpdateDecode
	}
	out := r.buf[r.pos : r.pos+int(n)]
	r.pos += int(n)
	return out, nil
}

// varU64 reads a varint as yrs did (wrapping, at most 11 bytes).
func (r *lib0Reader) varU64() (uint64, error) {
	var num uint64
	length := uint(0)
	for {
		b, err := r.u8()
		if err != nil {
			return 0, err
		}
		if length < 64 {
			num |= uint64(b&0x7f) << length
		}
		length += 7
		if b < 0x80 {
			return num, nil
		}
		if length > 70 {
			return 0, ErrUpdateDecode
		}
	}
}

// varU32 reads a varint as yrs did (wrapping, at most 11 bytes).
func (r *lib0Reader) varU32() (uint32, error) {
	var num uint32
	length := uint(0)
	for {
		b, err := r.u8()
		if err != nil {
			return 0, err
		}
		// The shift is masked to the type's width (wrapping).
		num |= uint32(b&0x7f) << (length % 32)
		length += 7
		if b < 0x80 {
			return num, nil
		}
		if length > 70 {
			return 0, ErrUpdateDecode
		}
	}
}

// varI64 reads a signed varint as yrs did (only its errors matter here).
func (r *lib0Reader) varI64() error {
	b, err := r.u8()
	if err != nil {
		return err
	}
	if b&0x80 == 0 {
		return nil
	}
	length := 6
	for {
		b, err := r.u8()
		if err != nil {
			return err
		}
		length += 7
		if b < 0x80 {
			return nil
		}
		if length > 70 {
			return ErrUpdateDecode
		}
	}
}

func (r *lib0Reader) id() (lib0ID, error) {
	client, err := r.varU64()
	if err != nil {
		return lib0ID{}, err
	}
	clock, err := r.varU32()
	return lib0ID{client, clock}, err
}

func (r *lib0Reader) buffer() ([]byte, error) {
	n, err := r.varU32()
	if err != nil {
		return nil, err
	}
	return r.exact(uint64(n))
}

func (r *lib0Reader) str() (string, error) {
	b, err := r.buffer()
	if err != nil {
		return "", err
	}
	if !utf8.Valid(b) {
		return "", ErrUpdateDecode
	}
	return string(b), nil
}

func (r *lib0Reader) skipString() error {
	_, err := r.str()
	return err
}

// contentLen reads an item's content like yrs did and returns its length in clock
// units; deep is true for an Any nested deeper than MaxXMLDepth.
func (r *lib0Reader) contentLen(info byte) (n uint32, deep bool, err error) {
	switch info & 0b1111 {
	case 1: // deleted
		n, err = r.varU32()
		return n, false, err
	case 2: // JSON strings
		count, err := r.varU32()
		if err != nil {
			return 0, false, err
		}
		for i := uint64(0); i <= uint64(count); i++ {
			if err := r.skipString(); err != nil {
				return 0, false, err
			}
		}
		if count == ^uint32(0) {
			return 0, false, ErrUpdateDecode
		}
		return count + 1, false, nil
	case 3: // binary
		_, err = r.buffer()
		return 1, false, err
	case 4: // string
		s, err := r.str()
		if err != nil {
			return 0, false, err
		}
		units := len(utf16.Encode([]rune(s)))
		if uint64(units) > uint64(^uint32(0)) {
			return 0, false, ErrUpdateDecode
		}
		return uint32(units), false, nil
	case 5: // embed
		return 1, false, r.skipString()
	case 6: // format
		if err := r.skipString(); err != nil {
			return 0, false, err
		}
		return 1, false, r.skipString()
	case 7: // type
		typeRef, err := r.u8()
		if err != nil {
			return 0, false, err
		}
		switch {
		case typeRef == typeRefXMLElement:
			err = r.skipString()
		case typeRef <= 6 || typeRef == 9 || typeRef == 15:
		default:
			err = ErrUpdateDecode
		}
		return 1, false, err
	case 8: // any
		count, err := r.varU32()
		if err != nil {
			return 0, false, err
		}
		for range count {
			ok, err := r.skipAny()
			if err != nil || !ok {
				return 0, !ok && err == nil, err
			}
		}
		return count, false, nil
	case 9: // doc
		if err := r.skipString(); err != nil {
			return 0, false, err
		}
		ok, err := r.skipAny()
		if err != nil || !ok {
			return 0, !ok && err == nil, err
		}
		return 1, false, nil
	}
	return 0, false, ErrUpdateDecode
}

// skipAny reads one lib0 Any value like yrs did; false when it nests deeper than MaxXMLDepth.
func (r *lib0Reader) skipAny() (bool, error) {
	type level struct {
		left  uint64
		isMap bool
	}
	// Values still to read at each open level, and whether that level is a map.
	open := []level{{1, false}}
	for len(open) > 0 {
		top := &open[len(open)-1]
		if top.left == 0 {
			open = open[:len(open)-1]
			continue
		}
		top.left--
		if top.isMap {
			if err := r.skipString(); err != nil {
				return false, err
			}
		}
		kind, err := r.u8()
		if err != nil {
			return false, err
		}
		switch kind {
		case 127, 126, 121, 120:
		case 125:
			err = r.varI64()
		case 124:
			_, err = r.exact(4)
		case 123, 122:
			_, err = r.exact(8)
		case 119:
			err = r.skipString()
		case 116:
			_, err = r.buffer()
		case 117, 118:
			var n uint64
			n, err = r.varU64()
			if err == nil {
				open = append(open, level{n, kind == 118})
				if len(open) > MaxXMLDepth {
					return false, nil
				}
			}
		default:
			err = ErrUpdateDecode
		}
		if err != nil {
			return false, err
		}
	}
	return true, nil
}
