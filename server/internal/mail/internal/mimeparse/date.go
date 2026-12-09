package mimeparse

var pow10 = [...]uint32{1, 10, 100, 1000, 10000}

// parseDate parses a Date header value.
func (s *stream) parseDate() HeaderValue {
	pos := 0
	var parts [7]uint32
	sizes := [7]uint32{2, 2, 4, 2, 2, 2, 4}
	monthHashSum := 0
	monthPos := 0
	isPlus := true
	isNewToken := true
	ignore := true
	commentCount := 0

loop:
	for {
		ch, ok := s.next()
		if !ok {
			break
		}
		nextPart := false
		switch {
		case ch == '\n':
			if !s.tryNextIsSpace() {
				break loop
			}
			if !isNewToken && !ignore && commentCount == 0 {
				nextPart = true
			} else {
				continue
			}
		case commentCount > 0:
			switch ch {
			case ')':
				commentCount--
			case '(':
				commentCount++
			case '\\':
				s.trySkipChar(')')
			}
			continue
		case ch >= '0' && ch <= '9':
			if pos < 7 && sizes[pos] > 0 {
				sizes[pos]--
				parts[pos] += uint32(ch-'0') * pow10[sizes[pos]]
				ignore = false
			}
			isNewToken = false
		case ch == ':' && !isNewToken && !ignore && (pos == 3 || pos == 4):
			nextPart = true
		case ch == '+':
			pos = 6
		case ch == '-':
			isPlus = false
			pos = 6
		case (ch == ' ' || ch == '\t') && !isNewToken && !ignore:
			nextPart = true
		case ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z':
			if pos == 1 {
				if monthPos >= 1 && monthPos <= 2 {
					monthHashSum += int(monthHash[lowerASCII(ch)])
				}
				monthPos++
			}
			if pos == 6 {
				zone := s.obsZone(ch)
				isPlus = zone >= 0
				if zone < 0 {
					zone = -zone
				}
				parts[pos] = 100 * uint32(zone)
				sizes[pos] = 0
				nextPart = true
			}
			isNewToken = false
		case ch == '(':
			commentCount++
			isNewToken = true
			continue
		case ch == ';':
			// May be parsing a Received field: reset.
			pos = 0
			parts = [7]uint32{}
			sizes = [7]uint32{2, 2, 4, 2, 2, 2, 4}
			monthHashSum = 0
			monthPos = 0
			isPlus = true
			isNewToken = true
			ignore = true
			continue
		}

		if nextPart {
			if pos < 7 && sizes[pos] > 0 {
				parts[pos] /= pow10[sizes[pos]]
			}
			pos++
			isNewToken = true
		}
	}

	if pos < 6 {
		return HeaderValue{}
	}
	var month uint8
	if monthPos == 3 {
		if monthHashSum < len(monthMap) {
			month = monthMap[monthHashSum]
		}
	} else {
		month = uint8(parts[1])
	}
	if month < 1 || month > 12 {
		return HeaderValue{}
	}
	year := parts[2]
	if year <= 49 {
		year += 2000
	} else if year <= 99 {
		year += 1900
	}
	return HeaderValue{Kind: ValueDateTime, DateTime: DateTime{
		Year:        uint16(year),
		Month:       month,
		Day:         uint8(parts[0]),
		Hour:        uint8(parts[3]),
		Minute:      uint8(parts[4]),
		Second:      uint8(parts[5]),
		TzHour:      uint8((parts[6] / 100) % 24),
		TzMinute:    uint8((parts[6] % 100) % 60),
		TzBeforeGMT: !isPlus,
	}}
}

// obsZone reads two more letters after first and maps the obsolete US zones (RFC 5322 4.3) to hours.
func (s *stream) obsZone(first byte) int32 {
	buf := [3]byte{first, 0, 0}
	for i := 1; i < 3; i++ {
		ch, ok := s.next()
		if !ok {
			break
		}
		buf[i] = ch
	}
	switch string(buf[:]) {
	case "EDT":
		return -4
	case "EST", "CDT":
		return -5
	case "CST", "MDT":
		return -6
	case "MST", "PDT":
		return -7
	case "PST":
		return -8
	}
	return 0
}
