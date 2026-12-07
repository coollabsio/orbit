package mailbuild

import "strconv"

// Header is a header value; it writes itself and the closing CRLF. column is the number of bytes
// already on the line (the header name and ": ").
type Header interface {
	writeHeader(w *writer, column int)
}

// Address is one mailbox. An empty Name writes the bare <Email>.
type Address struct {
	Name  string
	Email string
}

// AddressList is a comma-separated list of mailboxes.
type AddressList []Address

// Date is a Unix timestamp written as an RFC 5322 date in UTC.
type Date int64

// MessageID is a list of message IDs without angle brackets; the writer adds them.
type MessageID []string

// Raw is a value written as is, only folded at spaces.
type Raw string

// Text is an unstructured value, written as RFC 2047 encoded words when it needs it.
type Text string

// ContentType is a Content-Type or Content-Disposition value with its parameters.
type ContentType struct {
	Type       string
	Attributes [][2]string
}

func (a Address) writeHeader(w *writer, column int) {
	if a.Name == "" && column+len(a.Email)+2 <= foldTarget {
		w.str("<" + a.Email + ">\r\n")
		return
	}
	f := newFolder(w, column)
	a.writeMailbox(f, "")
	f.finish()
}

func (a Address) writeMailbox(f *folder, tail string) {
	if a.Name != "" {
		writePhrase(f, a.Name, "")
		f.space()
	}
	f.beginAtom(len(a.Email) + 2 + len(tail))
	f.writeByte('<')
	f.write(a.Email)
	f.writeByte('>')
	f.write(tail)
}

func (l AddressList) writeHeader(w *writer, column int) {
	f := newFolder(w, column)
	for i, a := range l {
		if i == len(l)-1 {
			a.writeMailbox(f, "")
			break
		}
		a.writeMailbox(f, ",")
		f.space()
	}
	f.finish()
}

var (
	dayNames   = [7]string{"Sun", "Mon", "Tue", "Wed", "Thu", "Fri", "Sat"}
	monthNames = [12]string{"Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"}
)

func floorDivMod(a, b int64) (int64, int64) {
	q, r := a/b, a%b
	if r < 0 {
		q, r = q-1, r+b
	}
	return q, r
}

// rfc822 formats the date as mail-builder does: "Tue, 6 Nov 2026 10:00:00 +0000", the day without
// a leading zero, and a year outside 0..9999 written with all its digits (and a sign).
func (d Date) rfc822() string {
	days, seconds := floorDivMod(int64(d), 86400)
	z := days + 719468
	era, doe := floorDivMod(z, 146097)
	yoe := (doe - doe/1460 + doe/36524 - doe/146096) / 365
	doy := doe - (365*yoe + yoe/4 - yoe/100)
	mp := (5*doy + 2) / 153
	day := doy - (153*mp+2)/5 + 1
	month := mp + 3
	if mp >= 10 {
		month = mp - 9
	}
	year := yoe + era*400
	if month <= 2 {
		year++
	}
	_, dow := floorDivMod(days+4, 7)

	out := dayNames[dow] + ", " + strconv.FormatInt(day, 10) + " " + monthNames[month-1] + " "
	digits := strconv.FormatUint(absInt64(year), 10)
	width := len(digits)
	if year < 0 {
		out += "-"
		width++
	}
	for ; width < 4; width++ {
		out += "0"
	}
	out += digits
	return out + " " + twoDigits(seconds/3600) + ":" + twoDigits(seconds/60%60) + ":" + twoDigits(seconds%60) + " +0000"
}

func absInt64(v int64) uint64 {
	if v < 0 {
		return uint64(-(v + 1)) + 1
	}
	return uint64(v)
}

func twoDigits(v int64) string { return string([]byte{byte('0' + v/10), byte('0' + v%10)}) }

func (d Date) writeHeader(w *writer, _ int) { w.str(d.rfc822() + "\r\n") }

func (m MessageID) writeHeader(w *writer, column int) {
	f := newFolder(w, column)
	for i, id := range m {
		f.beginAtom(len(id) + 2)
		f.write("<" + id + ">")
		if i < len(m)-1 {
			f.space()
		}
	}
	f.finish()
}

func (r Raw) writeHeader(w *writer, column int) {
	f := newFolder(w, column)
	writeUnstructured(f, string(r))
	f.finish()
}

func (t Text) writeHeader(w *writer, column int) {
	f := newFolder(w, column)
	writeEncodedText(f, string(t))
	f.finish()
}

func (c ContentType) writeHeader(w *writer, column int) {
	f := newFolder(w, column)
	f.write(c.Type)
	for i, attr := range c.Attributes {
		reserve := 1
		if i == len(c.Attributes)-1 {
			reserve = 0
		}
		f.semicolon()
		writeParameter(f, attr[0], attr[1], reserve)
	}
	f.finish()
}
