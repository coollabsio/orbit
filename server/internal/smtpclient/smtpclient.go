// Package smtpclient is the SMTP client side Orbit sends with, for the account mail and for delivery. It runs one
// command at a time and keeps the command text, the AUTH choice and the error texts of Orbit 0.5.1 (lettre 0.11),
// which end up in stored delivery outcomes.
package smtpclient

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Kind is lettre's error kind.
type Kind int

const (
	KindTransient Kind = iota + 1
	KindPermanent
	KindResponse
	KindClient
	KindNetwork
	KindConnection
	KindTLS
	KindTimeout
)

// Error is lettre's smtp::Error: its text is "<kind>[: <source>]".
type Error struct {
	Kind Kind
	// Code is the reply code of a transient or permanent error.
	Code int
	// Message is the source text (for a reply: its lines joined).
	Message string
}

func (e *Error) Error() string {
	var head string
	switch e.Kind {
	case KindTransient:
		head = fmt.Sprintf("transient error (%d)", e.Code)
	case KindPermanent:
		head = fmt.Sprintf("permanent error (%d)", e.Code)
	case KindResponse:
		head = "response error"
	case KindClient:
		head = "internal client error"
	case KindNetwork:
		head = "network error"
	case KindConnection:
		head = "Connection error"
	case KindTLS:
		head = "tls error"
	case KindTimeout:
		return "The server did not answer in time"
	}
	if e.Message != "" {
		return head + ": " + e.Message
	}
	return head
}

// IsReply reports whether err is a 4xx or 5xx reply of the server.
func IsReply(err error) bool {
	var e *Error
	return errors.As(err, &e) && (e.Kind == KindTransient || e.Kind == KindPermanent)
}

// IsPermanent reports whether err is a 5xx reply.
func IsPermanent(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Kind == KindPermanent
}

// IsTimeout reports whether err is a step that did not end in time.
func IsTimeout(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Kind == KindTimeout
}

// Reply is one server reply.
type Reply struct {
	Code  int
	Lines []string
}

// Mechanism is an AUTH mechanism.
type Mechanism string

const (
	Plain Mechanism = "PLAIN"
	Login Mechanism = "LOGIN"
)

// Client is one SMTP connection.
type Client struct {
	conn      net.Conn
	reader    *bufio.Reader
	encrypted bool
	features  map[string]string
	timeout   time.Duration
}

// Hostname is lettre's ClientId::default(): the machine's name.
func Hostname() string {
	name, err := os.Hostname()
	if err != nil || name == "" {
		return "localhost"
	}
	return name
}

// Connect dials address, reads the greeting and sends EHLO hello. wrapper non-nil: TLS from the first byte.
// timeout bounds the dial and each later step (Client.SetTimeout changes it).
func Connect(ctx context.Context, address string, timeout time.Duration, hello string, wrapper *tls.Config) (*Client, error) {
	dialer := net.Dialer{Timeout: timeout}
	conn, err := dialer.DialContext(ctx, "tcp", address)
	if err != nil {
		return nil, ioError(err, true)
	}
	if wrapper != nil {
		tlsConn := tls.Client(conn, wrapper)
		_ = tlsConn.SetDeadline(time.Now().Add(timeout))
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			conn.Close()
			return nil, tlsError(err)
		}
		conn = tlsConn
	}
	c := &Client{conn: conn, reader: bufio.NewReader(conn), encrypted: wrapper != nil, timeout: timeout}
	if _, err := c.read(); err != nil {
		conn.Close()
		return nil, err
	}
	if err := c.ehlo(hello); err != nil {
		conn.Close()
		return nil, err
	}
	return c, nil
}

// SetTimeout sets the limit of each later step.
func (c *Client) SetTimeout(timeout time.Duration) { c.timeout = timeout }

// IsEncrypted reports whether the connection runs over TLS.
func (c *Client) IsEncrypted() bool { return c.encrypted }

// Supports reports whether the server named the extension in its EHLO reply.
func (c *Client) Supports(extension string) bool {
	_, ok := c.features[extension]
	return ok
}

// CanStartTLS reports whether STARTTLS is offered on a connection that is not encrypted yet.
func (c *Client) CanStartTLS() bool { return !c.encrypted && c.Supports("STARTTLS") }

// StartTLS upgrades the connection and sends EHLO again.
func (c *Client) StartTLS(ctx context.Context, config *tls.Config, hello string) error {
	if _, err := c.Command("STARTTLS"); err != nil {
		return err
	}
	tlsConn := tls.Client(c.conn, config)
	_ = tlsConn.SetDeadline(time.Now().Add(c.timeout))
	if err := tlsConn.HandshakeContext(ctx); err != nil {
		return tlsError(err)
	}
	c.conn = tlsConn
	c.reader = bufio.NewReader(tlsConn)
	c.encrypted = true
	return c.ehlo(hello)
}

func (c *Client) ehlo(hello string) error {
	reply, err := c.Command("EHLO " + hello)
	if err != nil {
		return err
	}
	c.features = map[string]string{}
	for _, line := range reply.Lines[1:] {
		name, value, _ := strings.Cut(strings.TrimSpace(line), " ")
		switch upper := strings.ToUpper(name); upper {
		case "AUTH":
			c.features["AUTH"] = strings.ToUpper(value)
		case "8BITMIME", "SMTPUTF8", "STARTTLS":
			c.features[upper] = ""
		}
	}
	return nil
}

// Auth logs in with the first mechanism of mechanisms that the server offers.
func (c *Client) Auth(mechanisms []Mechanism, user, password string) error {
	offered := strings.Fields(c.features["AUTH"])
	var mechanism Mechanism
	for _, wanted := range mechanisms {
		for _, name := range offered {
			if name == string(wanted) {
				mechanism = wanted
				break
			}
		}
		if mechanism != "" {
			break
		}
	}
	if mechanism == "" {
		return &Error{Kind: KindClient, Message: "No compatible authentication mechanism was found"}
	}
	var reply Reply
	var err error
	if mechanism == Plain {
		reply, err = c.Command("AUTH PLAIN " + base64.StdEncoding.EncodeToString([]byte("\x00"+user+"\x00"+password)))
	} else {
		reply, err = c.Command("AUTH LOGIN")
	}
	for challenges := 10; err == nil && challenges > 0 && reply.Code == 334; challenges-- {
		challenge := ""
		if len(reply.Lines) > 0 {
			decoded, decodeErr := base64.StdEncoding.DecodeString(strings.TrimSpace(reply.Lines[0]))
			if decodeErr != nil {
				return &Error{Kind: KindClient, Message: "Invalid base64 in response"}
			}
			challenge = string(decoded)
		}
		var answer string
		switch {
		case mechanism == Login && (challenge == "User Name" || challenge == "Username:" || challenge == "Username"):
			answer = user
		case mechanism == Login && (challenge == "Password" || challenge == "Password:"):
			answer = password
		case mechanism == Login:
			return &Error{Kind: KindClient, Message: "Unrecognized challenge"}
		default:
			return &Error{Kind: KindClient, Message: "This mechanism does not expect a challenge"}
		}
		reply, err = c.Command(base64.StdEncoding.EncodeToString([]byte(answer)))
	}
	if err != nil {
		return err
	}
	if reply.Code == 334 {
		return &Error{Kind: KindClient, Message: "Unexpected number of challenges"}
	}
	return nil
}

// Mail sends MAIL FROM:<from> with the given parameters ("SMTPUTF8", "BODY=8BITMIME").
func (c *Client) Mail(from string, parameters ...string) error {
	line := "MAIL FROM:<" + from + ">"
	for _, parameter := range parameters {
		line += " " + parameter
	}
	_, err := c.Command(line)
	return err
}

// Rcpt sends RCPT TO:<to>.
func (c *Client) Rcpt(to string) error {
	_, err := c.Command("RCPT TO:<" + to + ">")
	return err
}

// Data sends DATA, then text with leading dots doubled and the closing "\r\n.\r\n" (lettre's message()).
func (c *Client) Data(text []byte, timeout time.Duration) error {
	reply, err := c.Command("DATA")
	if err != nil {
		return err
	}
	if reply.Code != 354 {
		return &Error{Kind: KindResponse, Message: "Unexpected response code"}
	}
	_ = c.conn.SetDeadline(time.Now().Add(timeout))
	if _, err := c.conn.Write(dotStuff(text)); err != nil {
		return ioError(err, false)
	}
	_, err = c.read()
	return err
}

// Quit sends QUIT and closes the connection.
func (c *Client) Quit(timeout time.Duration) {
	c.timeout = timeout
	_, _ = c.Command("QUIT")
	c.conn.Close()
}

// Close closes the connection without QUIT.
func (c *Client) Close() { c.conn.Close() }

// Command sends one line and reads the reply. A 4xx or 5xx reply is an *Error.
func (c *Client) Command(line string) (Reply, error) {
	_ = c.conn.SetDeadline(time.Now().Add(c.timeout))
	if _, err := io.WriteString(c.conn, line+"\r\n"); err != nil {
		return Reply{}, ioError(err, false)
	}
	return c.read()
}

func (c *Client) read() (Reply, error) {
	_ = c.conn.SetReadDeadline(time.Now().Add(c.timeout))
	var reply Reply
	for {
		line, err := c.reader.ReadString('\n')
		if err != nil {
			return Reply{}, ioError(err, false)
		}
		line = strings.TrimRight(line, "\r\n")
		if len(line) < 3 {
			return Reply{}, &Error{Kind: KindResponse, Message: "incomplete response"}
		}
		code, convErr := strconv.Atoi(line[:3])
		if convErr != nil || code < 200 || code > 599 {
			return Reply{}, &Error{Kind: KindResponse, Message: "Could not parse response"}
		}
		reply.Code = code
		text := ""
		if len(line) > 4 {
			text = line[4:]
		}
		reply.Lines = append(reply.Lines, text)
		if len(line) == 3 || line[3] == ' ' {
			break
		}
	}
	switch reply.Code / 100 {
	case 4:
		return reply, &Error{Kind: KindTransient, Code: reply.Code, Message: joined(reply)}
	case 5:
		return reply, &Error{Kind: KindPermanent, Code: reply.Code, Message: joined(reply)}
	}
	return reply, nil
}

// joined is lettre's Response::message_joined: the lines joined with spaces, a repeated enhanced status code
// kept only on the first line.
func joined(reply Reply) string {
	if len(reply.Lines) == 0 {
		return ""
	}
	repeated := enhancedCode(reply)
	out := reply.Lines[0]
	for _, line := range reply.Lines[1:] {
		out += " "
		if repeated != "" && strings.HasPrefix(line, repeated+" ") {
			out += strings.TrimLeft(line[len(repeated):], " \t")
		} else {
			out += line
		}
	}
	return out
}

func enhancedCode(reply Reply) string {
	class := strconv.Itoa(reply.Code / 100)
	if class != "2" && class != "4" && class != "5" {
		return ""
	}
	fields := strings.Fields(reply.Lines[0])
	if len(fields) == 0 {
		return ""
	}
	parts := strings.Split(fields[0], ".")
	if len(parts) < 3 || parts[0] != class {
		return ""
	}
	subject, detail := parts[1], strings.Join(parts[2:], ".")
	for _, part := range []string{subject, detail} {
		if len(part) < 1 || len(part) > 3 || strings.Trim(part, "0123456789") != "" {
			return ""
		}
	}
	return fields[0]
}

// dotStuff is lettre's ClientCodec plus the end of data: a dot that starts a line is doubled.
func dotStuff(text []byte) []byte {
	out := make([]byte, 0, len(text)+8)
	start := true
	for _, b := range text {
		if start && b == '.' {
			out = append(out, '.')
		}
		out = append(out, b)
		start = b == '\n'
	}
	return append(out, "\r\n.\r\n"...)
}

func ioError(err error, connecting bool) error {
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return &Error{Kind: KindTimeout}
	}
	kind := KindNetwork
	if connecting {
		kind = KindConnection
	}
	return &Error{Kind: kind, Message: osText(err)}
}

func tlsError(err error) error {
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return &Error{Kind: KindTimeout}
	}
	return &Error{Kind: KindTLS, Message: err.Error()}
}

// osText writes a system error as Go's syscall text does on Linux ("Connection refused (os error 111)").
func osText(err error) string {
	var errno syscall.Errno
	if errors.As(err, &errno) {
		text := errno.Error()
		if text != "" {
			text = strings.ToUpper(text[:1]) + text[1:]
		}
		return fmt.Sprintf("%s (os error %d)", text, int(errno))
	}
	if errors.Is(err, io.EOF) {
		return "incomplete response"
	}
	return err.Error()
}
