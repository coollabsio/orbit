package smtp

// The session loop. Lines are read by readCapped, which never buffers more than its cap and refuses bare CR and
// bare LF (the SMTP smuggling forms). parseRequest only parses a complete, checked command line; message text is
// read here, so only CRLF.CRLF can end it.

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"strconv"
	"time"
)

// closeGrace is the time allowed for the last reply and the close after the session has ended (a timeout may
// already be past).
const closeGrace = 10 * time.Second

// readBufferSize matches the buffered reader of Orbit 0.5.1, so pipelined bytes land in the buffer the same way.
const readBufferSize = 8 * 1024

// RunSession serves one SMTP connection until QUIT, a refusal that closes it, a timeout or the cancellation of ctx
// (then `421 4.3.2`). It closes conn.
//
// STARTTLS is advertised only when tls is non-nil (pass an untyped nil for a plain listener). After the handshake
// the session starts over and the client must send EHLO again.
func RunSession(ctx context.Context, conn net.Conn, sc SessionContext, handler SessionHandler, limits *SessionLimits,
	hostname string, tls StartTls) error {
	current := conn
	defer func() { _ = current.Close() }()

	deadline := time.Now().Add(limits.SessionTimeout)
	c := newConn(ctx, conn, deadline, limits)
	greeted, err := c.greet(hostname)
	result := flowClose
	if err == nil && greeted {
		result, err = serve(c, &sc, handler, hostname, tls != nil)
	}
	if err != nil || result != flowStartTls {
		return c.finish(err)
	}

	// serve checked that the read buffer is empty, so no plaintext byte crosses into the TLS session.
	_ = conn.SetDeadline(connDeadline(deadline, limits.CommandTimeout))
	upgraded, info, err := tls.Accept(conn)
	if err != nil {
		if errors.Is(err, os.ErrDeadlineExceeded) {
			return nil
		}
		return &SessionError{Tls: true, Err: err}
	}
	_ = upgraded.SetDeadline(time.Time{})
	current = upgraded
	sc.Helo = nil
	sc.Tls = &info
	c = newConn(ctx, upgraded, deadline, limits)
	_, err = serve(c, &sc, handler, hostname, false)
	return c.finish(err)
}

// flow is how serve ended normally.
type flow uint8

const (
	// flowClose: flush the queued replies and close.
	flowClose flow = iota
	// flowStartTls: `220` was sent; run the TLS handshake.
	flowStartTls
)

// The reasons a session must end at once (Stop); any other error is a connection error.
var (
	errEOF      = errors.New("end of stream")
	errTimeout  = errors.New("timeout")
	errShutdown = errors.New("shutdown")
)

// line is one line read by readCapped.
type line uint8

const (
	// lineDone: the bytes (CRLF included) are in the caller's buffer.
	lineDone line = iota
	// lineTooLong: longer than the cap; the rest of the line was read and dropped.
	lineTooLong
	// lineBare: a CR not followed by LF, or an LF not preceded by CR.
	lineBare
)

// data is how the message text ended.
type data uint8

const (
	dataComplete data = iota
	dataTooBig
	dataLineTooLong
	dataBare
)

func connDeadline(sessionDeadline time.Time, perOp time.Duration) time.Time {
	if d := time.Now().Add(perOp); d.Before(sessionDeadline) {
		return d
	}
	return sessionDeadline
}

type conn struct {
	ctx context.Context
	nc  net.Conn
	r   *bufio.Reader
	// out holds the replies not yet written. They go out when no complete command is waiting (RFC 2920 batching).
	out      []byte
	deadline time.Time
	limits   *SessionLimits
}

func newConn(ctx context.Context, nc net.Conn, deadline time.Time, limits *SessionLimits) *conn {
	return &conn{ctx: ctx, nc: nc, r: bufio.NewReaderSize(nc, readBufferSize), deadline: deadline, limits: limits}
}

func (c *conn) reply(r Reply) { c.out = r.WriteTo(c.out) }

func (c *conn) line(text string) { c.out = append(append(c.out, text...), '\r', '\n') }

func (c *conn) flush(deadline time.Time) error {
	if len(c.out) == 0 {
		return nil
	}
	out := c.out
	c.out = nil
	_ = c.nc.SetWriteDeadline(deadline)
	if _, err := c.nc.Write(out); err != nil {
		if errors.Is(err, os.ErrDeadlineExceeded) {
			return errTimeout
		}
		return err
	}
	return nil
}

// guarded runs read with deadline as the read deadline; a cancelled ctx wins over everything (errShutdown).
func (c *conn) guarded(deadline time.Time, read func() error) error {
	if c.ctx.Err() != nil {
		return errShutdown
	}
	_ = c.nc.SetReadDeadline(deadline)
	stop := context.AfterFunc(c.ctx, func() { _ = c.nc.SetReadDeadline(time.Unix(1, 0)) })
	err := read()
	stop()
	switch {
	case err == nil:
		return nil
	case c.ctx.Err() != nil:
		return errShutdown
	case errors.Is(err, os.ErrDeadlineExceeded):
		return errTimeout
	case errors.Is(err, io.EOF):
		return errEOF
	}
	return err
}

// greet waits GreetingDelay and queues the greeting. false: the client talked first (`554` is queued).
func (c *conn) greet(hostname string) (bool, error) {
	err := c.guarded(time.Now().Add(c.limits.GreetingDelay), func() error {
		_, err := c.r.Peek(1)
		return err
	})
	switch err {
	case errTimeout:
		c.line("220 " + hostname + " ESMTP")
		return true, nil
	case nil:
		c.reply(ReplyEarlyTalker)
		return false, nil
	}
	return false, err
}

// readLine reads one line of at most limit bytes (CRLF included) into buf, waiting at most perOp.
func (c *conn) readLine(limit int, perOp time.Duration, buf *[]byte) (line, error) {
	deadline := connDeadline(c.deadline, perOp)
	if buffered, _ := c.r.Peek(c.r.Buffered()); bytes.IndexByte(buffered, '\n') < 0 {
		if err := c.flush(deadline); err != nil {
			return 0, err
		}
	}
	var got line
	err := c.guarded(deadline, func() (err error) {
		got, err = readCapped(c.r, limit, buf)
		return err
	})
	return got, err
}

// pause sleeps d unless the server shuts down first.
func (c *conn) pause(d time.Duration) error {
	if c.ctx.Err() != nil {
		return errShutdown
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-c.ctx.Done():
		return errShutdown
	case <-t.C:
		return nil
	}
}

// finish sends the last replies (with `421` for a timeout or shutdown) and shuts down the write side.
func (c *conn) finish(stop error) error {
	switch stop {
	case nil, errEOF:
	case errTimeout:
		c.reply(ReplyTimeout)
	case errShutdown:
		c.reply(ReplyShuttingDown)
	default:
		return &SessionError{Err: stop}
	}
	grace := time.Now().Add(closeGrace)
	if err := c.flush(grace); err != nil && err != errTimeout {
		return &SessionError{Err: err}
	}
	if cw, ok := c.nc.(interface{ CloseWrite() error }); ok {
		_ = c.nc.SetWriteDeadline(grace)
		_ = cw.CloseWrite()
	}
	return nil
}

// readData reads message text up to `.` alone on a line, dot-unstuffing it. Over a limit it keeps reading to the
// end without keeping the text, so the session stays in step with the client.
func (c *conn) readData() (data, []byte, error) {
	max := c.limits.MaxMessageBytes
	var raw []byte
	var size uint64
	tooBig, tooLong := false, false
	buf := make([]byte, 0, MaxTextLine)
	for {
		kind, err := c.readLine(MaxTextLine, c.limits.DataTimeout, &buf)
		if err != nil {
			return 0, nil, err
		}
		switch kind {
		case lineBare:
			return dataBare, nil, nil
		case lineTooLong:
			tooLong = true
			raw = nil
			continue
		}
		if string(buf) == ".\r\n" {
			break
		}
		text := bytes.TrimPrefix(buf, []byte("."))
		size += uint64(len(text))
		if size > max && !tooBig {
			tooBig = true
			raw = nil
		}
		if !tooBig && !tooLong {
			raw = append(raw, text...)
		}
	}
	switch {
	case tooLong:
		return dataLineTooLong, nil, nil
	case tooBig:
		return dataTooBig, nil, nil
	}
	if raw == nil {
		raw = []byte{}
	}
	return dataComplete, raw, nil
}

// readCapped reads one line ending in LF. It keeps at most limit bytes; a longer line is read to its end and
// dropped. It returns io.EOF at the end of the stream and stops at the first bare CR or bare LF.
func readCapped(r *bufio.Reader, limit int, buf *[]byte) (line, error) {
	*buf = (*buf)[:0]
	n := 0
	var prev byte
	for {
		if r.Buffered() == 0 {
			if _, err := r.Peek(1); err != nil {
				return 0, err
			}
		}
		chunk, _ := r.Peek(r.Buffered())
		bare := false
		end := -1
		for i, b := range chunk {
			if prev == '\r' && b != '\n' || b == '\n' && prev != '\r' {
				bare = true
				end = i + 1
				break
			}
			prev = b
			if b == '\n' {
				end = i + 1
				break
			}
		}
		take := len(chunk)
		if end >= 0 {
			take = end
		}
		if n+take <= limit {
			*buf = append(*buf, chunk[:take]...)
		}
		n += take
		_, _ = r.Discard(take)
		if bare {
			return lineBare, nil
		}
		if end >= 0 {
			if n > limit {
				return lineTooLong, nil
			}
			return lineDone, nil
		}
	}
}

// rawPath is the raw forward-path of a RCPT TO line that parseRequest accepted: the text between the first `<` and
// the next `>`. A quoted `>` cuts it short, which still leaves a `"` for the address rules to refuse.
func rawPath(line []byte) string {
	start := 0
	if i := bytes.IndexByte(line, '<'); i >= 0 {
		start = i + 1
	}
	rest := line[start:]
	if i := bytes.IndexByte(rest, '>'); i >= 0 {
		rest = rest[:i]
	}
	return lossyUTF8(rest)
}

func ehlo(c *conn, hostname string, starttls bool) {
	c.line("250-" + hostname)
	c.line("250-PIPELINING")
	c.line("250-8BITMIME")
	c.line("250-SIZE " + strconv.FormatUint(c.limits.MaxMessageBytes, 10))
	if starttls {
		c.line("250-STARTTLS")
	}
	c.line("250 ENHANCEDSTATUSCODES")
}

// protoReply maps a parse error to its reply.
func protoReply(err error) Reply {
	var pe *protoError
	if !errors.As(err, &pe) {
		return ReplySyntaxError
	}
	switch pe.kind {
	case errUnknownCommand:
		return ReplyUnknownCommand
	case errInvalidSenderAddress:
		return ReplyBadSender
	case errInvalidRecipientAddress:
		return ReplyBadRecipient
	case errUnsupportedParameter:
		return ReplyUnsupportedParameter
	}
	return ReplySyntaxError
}

func serve(c *conn, sc *SessionContext, handler SessionHandler, hostname string, starttls bool) (flow, error) {
	limits := c.limits
	// Handlers finish their work on shutdown, as the handlers of Orbit 0.5.1 do.
	hctx := context.WithoutCancel(c.ctx)
	var txn *Envelope
	failedRcpt := 0
	buf := make([]byte, 0, MaxCommandLine)
	// refuseRcpt counts a refused recipient: true when the session must close, else after the tarpit.
	refuseRcpt := func() (bool, error) {
		failedRcpt++
		if failedRcpt > limits.MaxFailedRcpt {
			c.reply(ReplyTooManyFailures)
			return true, nil
		}
		return false, c.pause(tarpitDelay)
	}
	for {
		kind, err := c.readLine(MaxCommandLine, limits.CommandTimeout, &buf)
		if err != nil {
			return 0, err
		}
		switch kind {
		case lineBare:
			c.reply(ReplyBareNewline)
			return flowClose, nil
		case lineTooLong:
			c.reply(ReplyCommandTooLong)
			continue
		}

		req, err := parseRequest(buf)
		if err != nil {
			reply := protoReply(err)
			if reply == ReplyBadRecipient && txn != nil {
				closeNow, err := refuseRcpt()
				if err != nil {
					return 0, err
				}
				if closeNow {
					return flowClose, nil
				}
			}
			c.reply(reply)
			continue
		}

		switch req.kind {
		case reqEhlo, reqHelo:
			host := req.value
			sc.Helo = &host
			txn = nil
			if req.kind == reqEhlo {
				ehlo(c, hostname, starttls)
			} else {
				c.line("250 " + hostname)
			}
		case reqMail:
			from := req.mail
			switch {
			case sc.Helo == nil:
				c.reply(ReplyEhloFirst)
			case txn != nil:
				c.reply(ReplyNestedMail)
			case from.flags&(mailSmtputf8|mailBodyBinarymime) != 0:
				// Extensions that change the message format and are not advertised.
				c.reply(ReplyUnsupportedParameter)
			case from.size > limits.MaxMessageBytes:
				c.reply(ReplyMessageTooBig)
			default:
				txn = &Envelope{Recipients: []AcceptedRecipient{}}
				if from.address != "" {
					address := from.address
					txn.MailFrom = &address
				}
				if from.size > 0 {
					size := from.size
					txn.DeclaredSize = &size
				}
				c.reply(ReplySenderOK)
			}
		case reqRcpt:
			switch {
			case txn == nil && sc.Helo == nil:
				c.reply(ReplyEhloFirst)
			case txn == nil:
				c.reply(ReplyMailFirst)
			case txn.MailFrom == nil && len(txn.Recipients) > 0:
				c.reply(ReplyNullSenderOneRecipient)
			case len(txn.Recipients) >= limits.MaxRecipients:
				c.reply(ReplyTooManyRecipients)
			default:
				decision := handler.Rcpt(hctx, sc, rawPath(buf))
				if decision.Recipient != nil {
					txn.Recipients = append(txn.Recipients, *decision.Recipient)
					c.reply(ReplyRecipientOK)
					continue
				}
				closeNow, err := refuseRcpt()
				if err != nil {
					return 0, err
				}
				if closeNow {
					return flowClose, nil
				}
				c.reply(decision.Reply)
			}
		case reqData:
			if txn == nil || len(txn.Recipients) == 0 {
				switch {
				case sc.Helo == nil:
					c.reply(ReplyEhloFirst)
				case txn == nil:
					c.reply(ReplyMailFirst)
				default:
					c.reply(ReplyNoRecipients)
				}
				continue
			}
			envelope := txn
			txn = nil
			c.reply(ReplyStartData)
			got, raw, err := c.readData()
			if err != nil {
				return 0, err
			}
			switch got {
			case dataComplete:
				if decision := handler.Data(hctx, sc, envelope, raw); decision.Rejected {
					c.reply(decision.Reply)
				} else {
					c.reply(ReplyMessageAccepted)
				}
			case dataTooBig:
				c.reply(ReplyMessageTooBig)
			case dataLineTooLong:
				c.reply(ReplyLineTooLong)
			case dataBare:
				c.reply(ReplyBareNewline)
				return flowClose, nil
			}
		case reqStartTls:
			switch {
			case !starttls:
				c.reply(ReplyNotImplemented)
			case sc.Helo == nil:
				c.reply(ReplyEhloFirst)
			case c.r.Buffered() > 0:
				// Commands pipelined after STARTTLS would run as if they came over TLS (CVE-2011-0411).
				c.reply(ReplyStartTlsPipelined)
				return flowClose, nil
			default:
				c.reply(ReplyReadyForTls)
				if err := c.flush(connDeadline(c.deadline, limits.CommandTimeout)); err != nil {
					return 0, err
				}
				return flowStartTls, nil
			}
		case reqRset:
			txn = nil
			c.reply(ReplyOK)
		case reqNoop:
			c.reply(ReplyOK)
		case reqVrfy:
			c.reply(ReplyCannotVrfy)
		case reqQuit:
			c.reply(ReplyBye)
			return flowClose, nil
		default: // LHLO, BDAT, AUTH, EXPN, HELP, ETRN, ATRN, BURL
			c.reply(ReplyNotImplemented)
		}
	}
}
