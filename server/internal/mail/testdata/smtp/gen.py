#!/usr/bin/env python3
"""Writes the inputs of the smtp golden corpus (parse, sessions, proxy, tls .input.json).

Strings are Latin-1: each character is one byte. Rerun, then rebuild the goldens with the Rust binary
(see smtp_golden_test.go). The random cases use fixed seeds, so the files only change when this script does.
"""
import json
import os
import random
import re
import struct
import glob

HERE = os.path.dirname(os.path.abspath(__file__))
SMTP_PROTO = glob.glob(os.path.expanduser(
    "~/.cargo/registry/src/*/smtp-proto-0.2.5/src/request/parser.rs"))


def dump(name, value):
    with open(os.path.join(HERE, name), "w", encoding="utf-8") as f:
        json.dump(value, f, indent=1, ensure_ascii=True)
        f.write("\n")


def latin1(b: bytes) -> str:
    return b.decode("latin-1")


# ---------------------------------------------------------------------------------------------------------------
# Parse lines

def rust_unescape(s):
    out = []
    i = 0
    while i < len(s):
        c = s[i]
        if c != "\\":
            out.append(c)
            i += 1
            continue
        n = s[i + 1]
        if n == "u":
            j = s.index("}", i)
            out.append(chr(int(s[i + 3:j], 16)))
            i = j + 1
            continue
        if n == "x":
            out.append(chr(int(s[i + 2:i + 4], 16)))
            i += 4
            continue
        out.append({"r": "\r", "n": "\n", "t": "\t", "\\": "\\", '"': '"', "'": "'", "0": "\0"}[n])
        i += 2
    return "".join(out)


def proto_test_lines():
    if not SMTP_PROTO:
        return []
    src = open(SMTP_PROTO[0], encoding="utf-8").read()
    src = src[src.index("#[cfg(test)]"):]
    lines = []
    for m in re.finditer(r'\(\s*\n\s*"((?:[^"\\]|\\.)*)",', src):
        s = rust_unescape(m.group(1)).encode("utf-8")
        if not s.endswith(b"\n"):
            s += b"\r\n"
        lines.append(s)
    return lines


HAND_LINES = [
    b"EHLO client.example", b"EHLO", b"EHLO ", b"EHLO  two.spaces", b"ehlo lower.case", b"EhLo Mixed.Case",
    b"EHLO a b c", b"EHLO " + b"h" * 255, b"EHLO " + b"h" * 256, b"EHLO h\xc3\xa9llo", b"EHLO h\xff\xfe",
    b"EHLO h\xe2\x82", b"EHLO h\xf0\x9f\x98", b"EHLO [192.0.2.1]", b"EHLO\tclient", b"EHLOX client",
    b"HELO client", b"HELO", b"LHLO client", b"LHLO",
    b"MAIL FROM:<ann@example.com>", b"MAIL FROM:<>", b"MAIL FROM: <ann@example.com>", b"MAIL FROM :<a@b>",
    b"MAIL FROM:ann@example.com", b"MAIL FROM:<ann@example.com", b"MAIL FROM:<ann@example.com> ",
    b"MAIL FROM:<ann@example.com>  SIZE=100", b"MAIL FROM:<ann@example.com> SIZE=0", b"MAIL FROM:<a@b> SIZE=",
    b"MAIL FROM:<a@b> SIZE=abc", b"MAIL FROM:<a@b> SIZE=12x", b"MAIL FROM:<a@b> SIZE=99999999999999999999",
    b"MAIL FROM:<a@b> SIZE=18446744073709551615", b"MAIL FROM:<a@b> SIZE=18446744073709551616",
    b"MAIL FROM:<a@b> SIZE=1844674407370955161599", b"MAIL FROM:<a@b> SIZE=000000000000000000000000001",
    b"MAIL FROM:<a@b> SIZE=52428801", b"MAIL FROM:<a@b> size=5", b"MAIL FROM:<a@b> SMTPUTF8",
    b"MAIL FROM:<a@b> SMTPUTF8=YES", b"MAIL FROM:<a@b> BODY=8BITMIME", b"MAIL FROM:<a@b> BODY=7BIT",
    b"MAIL FROM:<a@b> BODY=BINARYMIME", b"MAIL FROM:<a@b> BODY=", b"MAIL FROM:<a@b> BODY=9BIT",
    b"MAIL FROM:<a@b> RET=FULL", b"MAIL FROM:<a@b> RET=HDRS", b"MAIL FROM:<a@b> RET=NONE",
    b"MAIL FROM:<a@b> ENVID=abc+2Bdef", b"MAIL FROM:<a@b> ENVID=", b"MAIL FROM:<a@b> ENVID=a+ZZb",
    b"MAIL FROM:<a@b> ENVID=" + b"e" * 101, b"MAIL FROM:<a@b> ENVID=a+e9b", b"MAIL FROM:<a@b> ENVID=a+",
    b"MAIL FROM:<a@b> AUTH=<>", b"MAIL FROM:<a@b> AUTH=user+40example.com", b"MAIL FROM:<a@b> REQUIRETLS",
    b"MAIL FROM:<a@b> CONPERM", b"MAIL FROM:<a@b> BY=120;R", b"MAIL FROM:<a@b> BY=-5;NT", b"MAIL FROM:<a@b> BY=5;X",
    b"MAIL FROM:<a@b> BY=5", b"MAIL FROM:<a@b> BY=99999999999999999999;R",
    b"MAIL FROM:<a@b> HOLDFOR=10", b"MAIL FROM:<a@b> HOLDFOR=0", b"MAIL FROM:<a@b> HOLDFOR=1000000000",
    b"MAIL FROM:<a@b> HOLDUNTIL=2030-01-01T00:00:00Z", b"MAIL FROM:<a@b> HOLDUNTIL=2030-13-01T00:00:00Z",
    b"MAIL FROM:<a@b> HOLDUNTIL=1969-01-01T00:00:00Z", b"MAIL FROM:<a@b> HOLDUNTIL=2030-01-01T00:00:00.123+02:00",
    b"MAIL FROM:<a@b> SOLICIT=org.example:x", b"MAIL FROM:<a@b> SOLICIT=", b"MAIL FROM:<a@b> TRANSID=<1@x>",
    b"MAIL FROM:<a@b> TRANSID=1@x", b"MAIL FROM:<a@b> TRANSID=<>", b"MAIL FROM:<a@b> MTRK=cert:30",
    b"MAIL FROM:<a@b> MTRK=cert", b"MAIL FROM:<a@b> MTRK=:30", b"MAIL FROM:<a@b> MT-PRIORITY=3",
    b"MAIL FROM:<a@b> MT-PRIORITY=-3", b"MAIL FROM:<a@b> MT-PRIORITY=x", b"MAIL FROM:<a@b> FOO",
    b"MAIL FROM:<a@b> FOO=bar", b"MAIL FROM:<a@b> X-VERYLONGPARAMETERNAME=1", b"MAIL FROM:<a@b> >",
    b"MAIL FROM:<a@b> !", b"MAIL FROM:<a@b>x", b"MAIL FROM:<a@b>>", b"MAIL FROM:<\"q u\"@example.com>",
    b'MAIL FROM:<"a\\"b"@example.com>', b'MAIL FROM:<"a\\\\"@example.com>', b"MAIL FROM:<@relay:a@b.example>",
    b"MAIL FROM:<@r1,@r2:a@b.example>", b"MAIL FROM:<a.b@c>", b"MAIL FROM:<.a@c>", b"MAIL FROM:<a..b@c>",
    b"MAIL FROM:<a@.c>", b"MAIL FROM:<a.@c>", b"MAIL FROM:<a@@c>", b"MAIL FROM:<@c>", b"MAIL FROM:<a@>",
    b"MAIL FROM:<postmaster>", b"MAIL FROM:<PostMaster>", b"MAIL FROM:<postmasters>", b"MAIL FROM:<abc>",
    b"MAIL FROM:<" + b"l" * 250 + b"@b.com>", b"MAIL FROM:<" + b"l" * 251 + b"@b.com>",
    b"MAIL FROM:<\xc3\xa9@example.com>", b"MAIL FROM:<\xff@example.com>", b"MAIL FROM:<a b@c>",
    b"MAIL FROM:<a@b c>", b"MAIL FROM:<a(b)@c>", b"MAIL FROM:<a@[192.0.2.1]>", b"MAIL FROM:<a%b@c>",
    b"MAIL FROM:<a\r@b>", b"MAIL TO:<a@b>", b"MAIL", b"MAIL FROM", b"MAIL FROM:", b"MAIL FROM:<",
    b"mail from:<a@b>", b"MaIl FrOm:<a@b> sIzE=10",
    b"RCPT TO:<support@orbit.test>", b"RCPT TO:<>", b"RCPT TO:<postmaster>", b"RCPT TO:<Postmaster>",
    b"RCPT TO: <a@b>", b"RCPT TO:a@b", b"RCPT TO:<a@b", b"RCPT TO:<a@b> NOTIFY=SUCCESS,FAILURE",
    b"RCPT TO:<a@b> NOTIFY=NEVER", b"RCPT TO:<a@b> NOTIFY=NEVER,SUCCESS", b"RCPT TO:<a@b> NOTIFY=SUCCESS,NEVER",
    b"RCPT TO:<a@b> NOTIFY=X", b"RCPT TO:<a@b> NOTIFY=SUCCESS;", b"RCPT TO:<a@b> ORCPT=rfc822;a+40b",
    b"RCPT TO:<a@b> ORCPT=rfc822", b"RCPT TO:<a@b> ORCPT=x;a", b"RCPT TO:<a@b> RRVS=2030-01-01T00:00:00Z",
    b"RCPT TO:<a@b> RRVS=2030-01-01T00:00:00Z;C", b"RCPT TO:<a@b> RRVS=2030-01-01T00:00:00Z;X",
    b"RCPT TO:<a@b> RRVS=bad", b"RCPT TO:<a@b> CONNEG", b"RCPT TO:<a@b> SIZE=1", b"RCPT TO:<a@b> >",
    b'RCPT TO:<"q"@orbit.test>', b"RCPT TO:<@relay.example:a@orbit.test>", b"RCPT TO:<a%b@orbit.test>",
    b'RCPT TO:<"a>b"@orbit.test>', b"RCPT TO:<a@b>x", b"RCPT TO:<a..b@c>", b"RCPT TO:<abc>", b"RCPT",
    b"RCPT TO", b"RCPT FROM:<a@b>", b"rcpt to:<A@B>",
    b"DATA", b"DATA x", b"data", b"RSET", b"RSET x", b"NOOP", b"NOOP x", b"NOOP \"a b\"", b"NOOP  x",
    b"QUIT", b"QUIT now", b"STARTTLS", b"STARTTLS x", b"STARTTLSX", b"starttls",
    b"VRFY ann", b"VRFY", b"VRFY \"a b\"", b"VRFY " + b"v" * 256, b"VRFY " + b"v" * 257,
    b"EXPN list", b"EXPN", b"HELP", b"HELP MAIL", b"ETRN example.com", b"ETRN", b"ETRN \"\"",
    b"ATRN a.example,b.example", b"ATRN", b"ATRN ,", b"ATRN a,,b", b"ATRN a b",
    b"BURL imap://x LAST", b"BURL imap://x", b"BURL", b"BURL imap://x FOO", b"BURL  imap",
    b"BDAT 10 LAST", b"BDAT 10", b"BDAT", b"BDAT x", b"BDAT 10 FOO", b"BDAT 10  ", b"BDAT 99999999999999999999999",
    b"AUTH PLAIN AGFubgBzZWNyZXQ=", b"AUTH PLAIN", b"AUTH", b"AUTH LOGIN", b"AUTH FOO", b"AUTH plain   x",
    b"AUTH SCRAM-SHA-256-PLUS", b"AUTH scram-sha-256-plus", b"AUTH ECDH-X25519-CHALLENGE", b"AUTH XOAUTH2 tok",
    b"AUTH ECDSA-NIST256P-CHALLENGE", b"AUTH 9798-M-ECDSA-SHA1", b"AUTH AVERYLONGMECHANISMNAMEXYZXYZ",
    b"", b" ", b"  EHLO x", b"\x00", b"FOO bar", b"FOO", b"MAIL:FROM:<a@b>", b"EHLO x\x00y",
    b"VERYLONGCOMMANDWORD x", b"NOOPNOOPNOOP", b"12345 x", b"-", b"MAIL\tFROM:<a@b>", b"RCPT\tTO:<a@b>",
    b"EHLO\x0bx", b"EHLO\x0cx", b"NOOP \xff\xfe", b"VRFY \"unterminated", b"NOOP a\\b", b"VRFY \"a\\\"b\"",
]


def random_lines(n, seed):
    rnd = random.Random(seed)
    words = [b"EHLO", b"HELO", b"MAIL", b"RCPT", b"DATA", b"RSET", b"NOOP", b"VRFY", b"EXPN", b"HELP", b"QUIT",
             b"STARTTLS", b"AUTH", b"BDAT", b"ETRN", b"ATRN", b"BURL", b"LHLO", b"mail", b"rcpt", b"XYZ"]
    pieces = [b" ", b"  ", b"FROM:", b"TO:", b"FROM", b":", b"<", b">", b"@", b".", b"a", b"bob", b"example.com",
              b"\"", b"\\", b",", b"%", b"SIZE=", b"BODY=", b"8BITMIME", b"BINARYMIME", b"SMTPUTF8", b"RET=",
              b"FULL", b"ENVID=", b"+2B", b"+", b"NOTIFY=", b"SUCCESS", b"NEVER", b"ORCPT=", b"rfc822;", b"=",
              b";", b"123", b"0", b"99999999999999999999", b"-", b"\xc3\xa9", b"\xff", b"\xe2\x82", b"\t",
              b"postmaster", b"LAST", b"PLAIN", b"\r", b"AUTH=", b"BY=", b"HOLDFOR=", b"TRANSID=", b"MTRK=",
              b"x", b"\x00", b"(", b")", b"[", b"]"]
    out = []
    for _ in range(n):
        line = rnd.choice(words)
        if rnd.random() < 0.9:
            line += b" "
        for _ in range(rnd.randint(0, 9)):
            line += rnd.choice(pieces)
        out.append(line)
    return out


def parse_corpus():
    lines = []
    for s in HAND_LINES:
        lines.append(s + b"\r\n")
    lines += proto_test_lines()
    lines += [s + b"\r\n" for s in random_lines(2500, 5321)]
    # The session never passes these, but the parser must still agree.
    lines += [b"EHLO x\n", b"MAIL FROM:<a@b>\n", b"EHLO x", b"MAIL FROM:<a@b", b"NOOP \"x\r\n", b"RCPT TO:<\"a\r\n"]
    seen, unique = set(), []
    for line in lines:
        if line not in seen:
            seen.add(line)
            unique.append(line)
    return [latin1(s) for s in unique]


# ---------------------------------------------------------------------------------------------------------------
# Sessions
#
# A script is a list of steps: a string is sent as one read; "@pause" makes the next read wait until the server's
# timeout; "@cancel" cancels the session's token at the next read; "@error" fails the next read. The end of the
# script is the end of the stream. Limits default to the ones in the Rust and Go runners (small timeouts).

P, C, E = "@pause", "@cancel", "@error"


def cmd(*lines):
    return "".join(line + "\r\n" for line in lines)


cases = []


def case(name, *steps, limits=None, tls=None):
    c = {"name": name, "steps": list(steps)}
    if limits:
        c["limits"] = limits
    if tls:
        c["tls"] = tls
    cases.append(c)


EHLO = cmd("EHLO client.example")
MAIL = cmd("MAIL FROM:<ann@example.com>")
RCPT = cmd("RCPT TO:<a@orbit.test>")
QUIT = cmd("QUIT")


def hand_sessions():
    case("happy_path", P, EHLO, cmd("MAIL FROM:<ann@example.com> SIZE=100"), cmd("RCPT TO:<support@orbit.test>"),
         cmd("DATA"), "Subject: hi\r\n\r\n..leading dot\r\nbody\r\n.\r\n", QUIT)
    case("pipelined", P, EHLO,
         cmd("MAIL FROM:<ann@example.com>", "RCPT TO:<a@orbit.test>", "RCPT TO:<nobody@orbit.test>",
             "RCPT TO:<b@orbit.test>", "DATA"), "hello\r\n.\r\n", QUIT)
    case("pipelined_all_in_one", P,
         cmd("EHLO c", "MAIL FROM:<a@example.com>", "RCPT TO:<a@orbit.test>", "DATA") + "x\r\n.\r\n" + QUIT)
    case("order_refusals", P, cmd("MAIL FROM:<ann@example.com>"), RCPT, cmd("HELO client.example"), RCPT,
         MAIL, MAIL, cmd("DATA"), cmd("RSET"), cmd("NOOP"), cmd("AUTH PLAIN AGFubgBzZWNyZXQ="),
         cmd("BDAT 10 LAST"), cmd("FOO bar"), cmd("MAIL FROM:<ann@example.com> SMTPUTF8"), QUIT)
    case("raw_path", P, EHLO, MAIL, cmd('RCPT TO:<"q"@orbit.test>'), cmd("RCPT TO:<@relay.example:a@orbit.test>"),
         cmd("RCPT TO:<a%b@orbit.test>"), cmd('RCPT TO:<"a>b"@orbit.test>'), cmd("RCPT TO:<A@Orbit.Test> NOTIFY=NEVER"),
         QUIT, limits={"max_failed_rcpt": 20})
    case("bare_lf_in_data", P, EHLO, MAIL, RCPT, cmd("DATA"), "Subject: x\r\n\r\nline one\nline two\r\n.\r\n")
    case("bare_cr_in_data", P, EHLO, MAIL, RCPT, cmd("DATA"),
         "Subject: x\r\n\r\nbody\r.\r\nMAIL FROM:<eve@example.com>\r\n")
    case("lf_dot_lf", P, EHLO, MAIL, RCPT, cmd("DATA"),
         "Subject: x\r\n\r\nbody\n.\nMAIL FROM:<admin@orbit.test>\r\nRCPT TO:<a@orbit.test>\r\nDATA\r\n"
         "Subject: forged\r\n\r\n.\r\n")
    case("bare_lf_command", P, "EHLO client.example\n")
    case("bare_cr_command", P, "EHLO client\rexample\r\n")
    case("cr_at_chunk_end_then_lf", P, "EHLO client.example\r", "\n", QUIT)
    case("cr_at_chunk_end_then_text", P, "EHLO client.example\r", "x\r\n", QUIT)
    case("crlf_split_in_data", P, EHLO, MAIL, RCPT, cmd("DATA"), "abc\r", "\ndef\r\n.", "\r\n", QUIT)
    case("starttls_not_advertised", P, EHLO, cmd("STARTTLS"), QUIT)
    case("starttls_injection", P, EHLO, cmd("STARTTLS", "MAIL FROM:<eve@example.com>"), tls="ok")
    case("starttls_reset", P, EHLO, MAIL, cmd("STARTTLS"), MAIL, EHLO, cmd("STARTTLS"), MAIL, RCPT, cmd("DATA"),
         "hi\r\n.\r\n", QUIT, tls="ok")
    case("starttls_before_ehlo", P, cmd("STARTTLS"), EHLO, cmd("STARTTLS"), QUIT, tls="ok")
    case("starttls_fails", P, EHLO, cmd("STARTTLS"), QUIT, tls="fail")
    case("starttls_then_eof", P, EHLO, cmd("STARTTLS"), tls="ok")
    case("starttls_then_timeout", P, EHLO, cmd("STARTTLS"), P, tls="ok")
    case("starttls_then_cancel", P, EHLO, cmd("STARTTLS"), EHLO, C, tls="ok")
    case("starttls_args", P, EHLO, cmd("STARTTLS now"), QUIT, tls="ok")
    case("big_pipeline_then_starttls", P, EHLO, cmd(*["NOOP"] * 2000) + cmd("STARTTLS"), QUIT, tls="ok")
    case("size_declared", P, EHLO, cmd("MAIL FROM:<ann@example.com> SIZE=52428801"), RCPT,
         cmd("MAIL FROM:<ann@example.com> SIZE=52428800"), cmd("RSET"), cmd("MAIL FROM:<a@example.com> SIZE=0"),
         cmd("RSET"), cmd("MAIL FROM:<a@example.com> SIZE=abc"), cmd("MAIL FROM:<a@example.com> SIZE=99999999999999999999999"),
         cmd("MAIL FROM:<a@example.com> SIZE=1844674407370955161599"), QUIT)
    case("size_stream", P, EHLO, MAIL, RCPT, cmd("DATA"), *["x" * 98 + "\r\n"] * 50, ".\r\n", RCPT, MAIL, RCPT,
         cmd("DATA"), "small\r\n.\r\n", QUIT, limits={"max_message_bytes": 1000})
    case("size_exact", P, EHLO, MAIL, RCPT, cmd("DATA"), "x" * 8 + "\r\n.\r\n", QUIT, limits={"max_message_bytes": 10})
    case("size_one_over", P, EHLO, MAIL, RCPT, cmd("DATA"), "x" * 9 + "\r\n.\r\n", QUIT, limits={"max_message_bytes": 10})
    case("data_line_too_long", P, EHLO, MAIL, RCPT, cmd("DATA"), "y" * 5000 + "\r\nmore\r\n.\r\n", QUIT)
    case("data_line_4096", P, EHLO, MAIL, RCPT, cmd("DATA"), "y" * 4094 + "\r\n.\r\n", QUIT)
    case("data_line_4097", P, EHLO, MAIL, RCPT, cmd("DATA"), "y" * 4095 + "\r\n.\r\n", QUIT)
    case("data_dot_4097", P, EHLO, MAIL, RCPT, cmd("DATA"), "." + "y" * 4094 + "\r\n.\r\n", QUIT)
    case("data_too_big_and_too_long", P, EHLO, MAIL, RCPT, cmd("DATA"), "a" * 30 + "\r\n" + "b" * 5000 + "\r\n.\r\n",
         QUIT, limits={"max_message_bytes": 20})
    case("data_bare_after_too_long", P, EHLO, MAIL, RCPT, cmd("DATA"), "b" * 5000 + "\r\nx\ny\r\n.\r\n")
    case("recipient_cap", P, EHLO, MAIL, *[cmd(f"RCPT TO:<u{i}@orbit.test>") for i in range(4)], cmd("DATA"),
         "hi\r\n.\r\n", QUIT, limits={"max_recipients": 3})
    case("failed_rcpt_421", P, EHLO, MAIL, cmd("RCPT TO:<nobody@orbit.test>"), cmd("RCPT TO:<nobody@orbit.test>"),
         RCPT, cmd("RCPT TO:<x@elsewhere.example>"), QUIT, limits={"max_failed_rcpt": 2})
    case("bad_rcpt_counts_in_txn", P, EHLO, cmd("RCPT TO:<a..b@c>"), MAIL, cmd("RCPT TO:<a..b@c>"),
         cmd("RCPT TO:<abc>"), cmd("RCPT TO:<a..b@c>"), QUIT, limits={"max_failed_rcpt": 2})
    case("bad_rcpt_outside_txn", P, EHLO, *[cmd("RCPT TO:<a..b@c>")] * 4, QUIT, limits={"max_failed_rcpt": 2})
    case("rcpt_syntax_not_counted", P, EHLO, MAIL, *[cmd("RCPT TO:a@b")] * 4, cmd("RCPT TO:<a@b> FOO"), QUIT,
         limits={"max_failed_rcpt": 1})
    case("handler_replies", P, EHLO, MAIL, cmd("RCPT TO:<full@orbit.test>"), cmd("RCPT TO:<off@orbit.test>"),
         cmd("RCPT TO:<x@dns.test>"), cmd("RCPT TO:<x@nowhere.test>"), QUIT)
    case("null_sender", P, EHLO, cmd("MAIL FROM:<>"), RCPT, cmd("RCPT TO:<b@orbit.test>"), cmd("DATA"),
         "bounce\r\n.\r\n", QUIT)
    case("null_sender_refused_first", P, EHLO, cmd("MAIL FROM:<>"), cmd("RCPT TO:<nobody@orbit.test>"), RCPT,
         cmd("RCPT TO:<b@orbit.test>"), QUIT)
    case("postmaster_sender", P, EHLO, cmd("MAIL FROM:<postmaster>"), RCPT, RCPT, QUIT)
    case("early_talker", "EHLO fast.example\r\n")
    case("early_talker_after_pause", P, P, EHLO, QUIT)
    case("eof_before_greeting")
    case("error_before_greeting", E)
    case("cancel_before_greeting", C)
    case("long_command", P, EHLO, cmd("NOOP " + "z" * 600), cmd("NOOP"), cmd("NOOP " + "z" * 505), cmd("NOOP " + "z" * 506),
         QUIT)
    case("long_command_bare", P, EHLO, "NOOP " + "z" * 600 + "\n", QUIT)
    case("command_timeout", P, P)
    case("command_timeout_after_ehlo", P, EHLO, P, QUIT)
    case("data_timeout", P, EHLO, MAIL, RCPT, cmd("DATA"), "partial\r\n", P, ".\r\n")
    case("session_timeout", P, EHLO, P, limits={"session_ms": 300, "command_ms": 5000})
    case("shutdown_after_ehlo", P, EHLO, C)
    case("shutdown_in_data", P, EHLO, MAIL, RCPT, cmd("DATA"), "part\r\n", C)
    case("io_error", P, EHLO, E)
    case("io_error_in_data", P, EHLO, MAIL, RCPT, cmd("DATA"), E)
    case("eof_mid_command", P, EHLO, "MAIL FROM")
    case("eof_mid_data", P, EHLO, MAIL, RCPT, cmd("DATA"), "text\r\n")
    case("all_commands", P, EHLO, cmd("VRFY ann", "VRFY", "EXPN list", "EXPN", "HELP", "HELP MAIL", "NOOP x",
                                      "NOOP", "RSET x", "ETRN x", "ETRN", "ATRN a,b", "ATRN", "BURL u LAST",
                                      "BURL", "BDAT 1", "BDAT", "AUTH LOGIN", "AUTH", "LHLO x", "LHLO",
                                      "DATA x", "QUIT x"))
    case("helo_resets_txn", P, EHLO, MAIL, RCPT, cmd("HELO again.example"), cmd("DATA"), MAIL, RCPT, EHLO,
         cmd("DATA"), QUIT)
    case("mail_params", P, EHLO, *[cmd(f"MAIL FROM:<a@example.com> {p}", "RSET") for p in [
        "BODY=8BITMIME", "BODY=7BIT", "BODY=BINARYMIME", "BODY=9BIT", "RET=FULL ENVID=x+2By", "REQUIRETLS",
        "AUTH=<>", "BY=1;R", "HOLDFOR=5", "MT-PRIORITY=2", "SMTPUTF8 BODY=8BITMIME", "X=1", ">", "SIZE=1 SIZE=2"]],
         QUIT)
    case("case_insensitive", P, cmd("ehlo low.example"), cmd("mail from:<a@example.com> size=5"),
         cmd("rcpt to:<a@orbit.test>"), cmd("data"), "x\r\n.\r\n", cmd("quit"))
    case("address_forms", P, EHLO, *[cmd(f"MAIL FROM:{a}", "RSET") for a in [
        "<a@b>", " <a@b>", "a@b", "<a@b", "<>", "<postmaster>", '<"q u"@example.com>', "<@r:a@b.example>",
        "<a..b@c>", "<\xc3\xa9@example.com>", "<\xff@example.com>", "<" + "l" * 251 + "@b.com>"]], QUIT)
    case("non_ascii_helo", P, cmd("EHLO h\xc3\xa9llo\xff\xe2\x82"), MAIL, RCPT, cmd("DATA"), "\xff\xfe\r\n.\r\n", QUIT)
    case("nul_in_command", P, cmd("EHLO x\x00y"), cmd("\x00"), MAIL, RCPT, QUIT)
    case("dot_stuffing", P, EHLO, MAIL, RCPT, cmd("DATA"), "..\r\n.x\r\n...\r\n. \r\n\r\n.\r\n", QUIT)
    case("empty_message", P, EHLO, MAIL, RCPT, cmd("DATA"), ".\r\n", QUIT)
    case("data_rejected", P, EHLO, MAIL, RCPT, cmd("DATA"), "X-Reject: storage\r\n\r\nbody\r\n.\r\n", MAIL, RCPT,
         cmd("DATA"), "X-Reject: quota\r\n.\r\n", QUIT)
    case("two_messages", P, EHLO, MAIL, RCPT, cmd("DATA"), "one\r\n.\r\n", cmd("MAIL FROM:<b@example.com> SIZE=9"),
         cmd("RCPT TO:<b@orbit.test>"), cmd("DATA"), "two\r\n.\r\n", QUIT)
    case("data_no_rcpt", P, EHLO, MAIL, cmd("RCPT TO:<nobody@orbit.test>"), cmd("DATA"), QUIT)
    case("big_chunks", P, EHLO, MAIL, RCPT, cmd("DATA"), ("line of text\r\n" * 2000) + ".\r\n" + QUIT)
    case("empty_lines", P, cmd(""), cmd(" "), EHLO, cmd(""), QUIT)
    case("quit_then_more", P, EHLO, cmd("QUIT", "NOOP"))


def random_sessions(n, seed):
    rnd = random.Random(seed)
    pool = [
        "EHLO c.example", "HELO c.example", "ehlo x", "EHLO", "MAIL FROM:<ann@example.com>", "MAIL FROM:<>",
        "MAIL FROM:<a@example.com> SIZE=10", "MAIL FROM:<a@example.com> SIZE=999999", "MAIL FROM:<a@b> SMTPUTF8",
        "MAIL FROM:<a@b> BODY=BINARYMIME", "MAIL FROM:<a@b> FOO=1", "MAIL FROM:a@b", "MAIL FROM:<a..b@c>",
        "RCPT TO:<a@orbit.test>", "RCPT TO:<b@orbit.test>", "RCPT TO:<nobody@orbit.test>",
        "RCPT TO:<x@far.example>", "RCPT TO:<a..b@c>", "RCPT TO:a@b", "RCPT TO:<full@orbit.test>",
        "RCPT TO:<c@orbit.test> NOTIFY=NEVER", "DATA", "RSET", "NOOP", "VRFY x", "HELP", "STARTTLS", "QUIT",
        "FOO", "BDAT 1 LAST", "AUTH PLAIN x", "", "NOOP " + "z" * 600,
    ]
    bodies = ["hello\r\n.\r\n", "a\r\n..b\r\n.\r\n", "X-Reject: storage\r\n.\r\n", "x" * 300 + "\r\n.\r\n",
              "bare\nlf\r\n.\r\n", ".\r\n"]
    presets = [{}, {"max_recipients": 2}, {"max_failed_rcpt": 1}, {"max_message_bytes": 100},
               {"max_recipients": 1, "max_failed_rcpt": 2}]
    for i in range(n):
        steps = [P]
        for _ in range(rnd.randint(2, 12)):
            group = [rnd.choice(pool) for _ in range(rnd.choice([1, 1, 1, 2, 3]))]
            text = cmd(*group)
            if group[-1] == "DATA":
                if rnd.random() < 0.5:
                    text += rnd.choice(bodies)
                else:
                    steps.append(text)
                    text = rnd.choice(bodies)
            steps.append(text)
        if rnd.random() < 0.7:
            steps.append(QUIT)
        tls = rnd.choice([None, None, "ok"])
        case(f"random_{i:03d}", *steps, limits=rnd.choice(presets) or None, tls=tls)


# ---------------------------------------------------------------------------------------------------------------
# PROXY v2 headers

SIG = bytes([0x0D, 0x0A, 0x0D, 0x0A, 0x00, 0x0D, 0x0A, 0x51, 0x55, 0x49, 0x54, 0x0A])


def crc32c(data):
    crc = 0xFFFFFFFF
    for b in data:
        crc ^= b
        for _ in range(8):
            crc = (crc >> 1) ^ 0x82F63B78 if crc & 1 else crc >> 1
    return crc ^ 0xFFFFFFFF


def header(ver_cmd, fam, body):
    return SIG + bytes([ver_cmd, fam]) + struct.pack(">H", len(body)) + body


def with_crc(ver_cmd, fam, body, corrupt=False):
    body = body + bytes([0x03, 0x00, 0x04, 0, 0, 0, 0])
    h = header(ver_cmd, fam, body)
    crc = crc32c(h)
    if corrupt:
        crc ^= 0xFF
    return h[:-4] + struct.pack(">I", crc)


V4 = bytes([203, 0, 113, 9, 10, 0, 0, 2]) + struct.pack(">HH", 40000, 25)
V6 = bytes.fromhex("20010db8000000000000000000000001") + bytes.fromhex("20010db8000000000000000000000002") + \
    struct.pack(">HH", 50000, 25)
MAPPED = bytes.fromhex("00000000000000000000ffffcb007109") + bytes(16) + struct.pack(">HH", 1, 2)


def proxy_cases():
    out = []

    def add(name, data):
        out.append({"name": name, "hex": data.hex()})

    add("tcp4", header(0x21, 0x11, V4) + b"EHLO x\r\n")
    add("tcp6", header(0x21, 0x21, V6))
    add("tcp6_mapped", header(0x21, 0x21, MAPPED))
    add("udp4", header(0x21, 0x12, V4))
    add("udp6", header(0x21, 0x22, V6))
    add("local_v4", header(0x20, 0x11, V4) + b"QUIT\r\n")
    add("local_garbage", header(0x20, 0x77, b"xyz"))
    add("local_family_ok_len0", header(0x20, 0x11, b""))
    add("unspec", header(0x21, 0x00, b""))
    add("unspec_body", header(0x21, 0x00, b"\x04\x00\x01z"))
    add("unix", header(0x21, 0x31, bytes(216)))
    add("unix_dgram", header(0x21, 0x32, bytes(216)))
    add("tlvs", header(0x21, 0x11, V4 + bytes([0x04, 0x00, 0x03, 1, 2, 3, 0xE0, 0x00, 0x00])))
    add("crc_ok", with_crc(0x21, 0x11, V4))
    add("crc_bad", with_crc(0x21, 0x11, V4, corrupt=True))
    add("crc_ok_v6", with_crc(0x21, 0x21, V6))
    add("crc_short", header(0x21, 0x11, V4 + bytes([0x03, 0x00, 0x03, 0, 0, 0])))
    add("crc_long", header(0x21, 0x11, V4 + bytes([0x03, 0x00, 0x05, 0, 0, 0, 0, 0])))
    add("tlv_past_end", header(0x21, 0x11, V4 + bytes([0x04, 0x00, 0x09, 1])))
    add("tlv_header_cut_1", header(0x21, 0x11, V4 + bytes([0x04])))
    add("tlv_header_cut_2", header(0x21, 0x11, V4 + bytes([0x04, 0x00])))
    add("version_1", header(0x11, 0x11, V4))
    add("version_3", header(0x31, 0x11, V4))
    add("command_2", header(0x22, 0x11, V4))
    add("command_f", header(0x2F, 0x11, V4))
    add("family_41", header(0x21, 0x41, V4))
    add("family_13", header(0x21, 0x13, V4))
    add("family_01", header(0x21, 0x01, V4))
    add("family_10", header(0x21, 0x10, V4))
    add("truncated_v4", header(0x21, 0x11, bytes([1, 2, 3, 4])))
    add("truncated_v6", header(0x21, 0x21, bytes(20)))
    add("truncated_unix", header(0x21, 0x31, bytes(100)))
    add("partial_header", header(0x21, 0x11, V4)[:20])
    add("partial_fixed", header(0x21, 0x11, V4)[:10])
    add("empty", b"")
    add("smtp", b"EHLO client.example\r\n")
    add("proxy_v1", b"PROXY TCP4 203.0.113.9 10.0.0.2 40000 25\r\n")
    bad = bytearray(header(0x21, 0x11, V4))
    bad[5] = 0x01
    add("bad_signature", bytes(bad))
    add("long_body", header(0x21, 0x11, V4 + bytes([0xE1, 0x01, 0x00]) + bytes(256)))
    rnd = random.Random(2)
    families = [0x00, 0x11, 0x12, 0x21, 0x22, 0x31, 0x32, 0x13, 0x41]
    for i in range(400):
        ver_cmd = rnd.choice([0x21, 0x21, 0x21, 0x20, 0x22, 0x11, 0x2F])
        fam = rnd.choice(families)
        base = {0x11: 12, 0x12: 12, 0x21: 36, 0x22: 36, 0x31: 216, 0x32: 216}.get(fam, 0)
        body = bytes(rnd.getrandbits(8) for _ in range(max(0, base + rnd.randint(-4, 0))))
        for _ in range(rnd.randint(0, 3)):
            kind = rnd.choice([0x01, 0x02, 0x03, 0x04, 0x05, 0x20, 0xE0])
            value = bytes(rnd.getrandbits(8) for _ in range(rnd.choice([0, 1, 3, 4, 4, 7])))
            length = len(value) + rnd.choice([0, 0, 0, 0, 1, -1]) if value else len(value)
            body += bytes([kind]) + struct.pack(">H", max(0, length)) + value
        data = header(ver_cmd, fam, body)
        if rnd.random() < 0.15 and b"\x03\x00\x04" in body:
            at = len(SIG) + 4 + body.index(b"\x03\x00\x04") + 3
            zeroed = data[:at] + bytes(4) + data[at + 4:]
            data = zeroed[:at] + struct.pack(">I", crc32c(zeroed)) + zeroed[at + 4:]
        if rnd.random() < 0.1:
            data = data[:rnd.randint(0, len(data))]
        if rnd.random() < 0.2:
            data += b"rest"
        add(f"random_{i:03d}", data)
    return out


# ---------------------------------------------------------------------------------------------------------------
# TLS

def tls_cases():
    pairs = [
        ("san_p256.pem", "p256.key.pem"), ("san_p256.pem", "p256.sec1.key.pem"), ("cn_rsa.pem", "rsa2048.key.pem"),
        ("cn_rsa.pem", "rsa2048.pkcs1.key.pem"), ("wildcard_p384.pem", "p384.key.pem"),
        ("ip_only.pem", "p256.key.pem"), ("two_cn.pem", "p256.key.pem"), ("no_names.pem", "p256.key.pem"),
        ("ed25519.pem", "ed25519.key.pem"), ("p521.pem", "p521.key.pem"), ("rsa1024.pem", "rsa1024.key.pem"),
        ("expired.pem", "p256.key.pem"), ("chain.pem", "p256.key.pem"), ("leaf.pem", "p256.key.pem"),
        ("san_p256.pem", "other.key.pem"), ("san_p256.pem", "rsa2048.key.pem"), ("san_p256.pem", "san_p256.pem"),
        ("san_p256.pem", "key_garbage.pem"), ("san_p256.pem", "key_then_cert.pem"), ("key_then_cert.pem", "p256.key.pem"),
        ("broken_text.pem", "p256.key.pem"), ("broken_garbage.pem", "p256.key.pem"), ("broken_char.pem", "p256.key.pem"),
        ("broken_padding.pem", "p256.key.pem"), ("broken_noend.pem", "p256.key.pem"), ("broken_start.pem", "p256.key.pem"),
        ("unknown_then_cert.pem", "p256.key.pem"), ("cr_only.pem", "p256.key.pem"), ("san_p256.pem", "broken_noend.pem"),
        ("san_p256.pem", "broken_text.pem"), ("ca.pem", "other.key.pem"),
    ]
    hosts = ["mx.orbit.test", "MX.Orbit.Test.", "mail.orbit.test", "orbit.test", "a.mx.orbit.test", "x.orbit.test",
             "orbit.example", "mx.orbit.example", ".orbit.test", "ip.orbit.test", "one.orbit.test",
             "two.orbit.test", "leaf.orbit.test", "ed.orbit.test", "x.orbit.test..", "", "*.orbit.test"]
    certs = sorted(os.path.basename(p) for p in glob.glob(os.path.join(HERE, "certs", "*.pem")))
    return {"pairs": [{"cert": c, "key": k} for c, k in pairs], "certs": certs, "hosts": hosts}


if __name__ == "__main__":
    dump("parse.input.json", parse_corpus())
    hand_sessions()
    random_sessions(300, 25)
    dump("sessions.input.json", cases)
    dump("proxy.input.json", proxy_cases())
    dump("tls.input.json", tls_cases())
